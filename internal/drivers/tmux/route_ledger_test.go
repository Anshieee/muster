package tmux

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/state"
)

// #184's cross-path ledger. The property under test: once a lane write could
// not be confirmed, a follow-up of the same text is held rather than put in
// front of the receiver again. The module lane's own holds are in
// modulelane_*_test.go; what is pinned here is the ledger itself — its key, its
// bound, its persistence and its corroboration against the session.

// ledgerEntry is an unconfirmed write to a delivery module's lane for text.
func ledgerEntry(text string) unconfirmedEntry {
	return unconfirmedEntry{
		Key: deliveryKey(text, nil, "", "", ""), Cwd: "/work/alpha",
		Module: "relay-a", LaneKey: "lane-1", SendID: "send-1",
	}
}

// deliveryKey, unit-sized: what is in the key and what is not.
func TestDeliveryKey(t *testing.T) {
	from := func(agent, session string, machine fleet.MachineId, relay bool) *fleet.MessageFrom {
		return &fleet.MessageFrom{Agent: agent, Session: session, Machine: machine, RelayOfHuman: relay}
	}
	base := deliveryKey("hello", from("planner", "s-1", "machine-a", false), "", "", "")

	for _, tc := range []struct {
		name string
		key  string
		same bool
	}{
		{"the same sender entering through another machine", deliveryKey("hello", from("planner", "s-1", "machine-b", false), "", "", ""), true},
		{"the same sender with no machine stamped", deliveryKey("hello", from("planner", "s-1", "", false), "", "", ""), true},
		{"a different agent", deliveryKey("hello", from("reviewer", "s-1", "machine-a", false), "", "", ""), false},
		{"a different session", deliveryKey("hello", from("planner", "s-2", "machine-a", false), "", "", ""), false},
		{"different text", deliveryKey("goodbye", from("planner", "s-1", "machine-a", false), "", "", ""), false},
		{"a human-relay declaration", deliveryKey("hello", from("planner", "s-1", "machine-a", true), "", "", ""), false},
		{"no sender at all", deliveryKey("hello", nil, "", "", ""), false},
	} {
		if got := tc.key == base; got != tc.same {
			t.Errorf("%s: key equal = %v, want %v", tc.name, got, tc.same)
		}
	}

	anon := deliveryKey("hello", from("", "", "machine-a", false), "", "", "")
	if anon != deliveryKey("hello", from("", "", "machine-b", false), "", "", "") {
		t.Error("an anonymous sender through two machines should be one delivery")
	}
	if anon == deliveryKey("hello", nil, "", "", "") {
		t.Error("an anonymous labelled sender must not equal an unlabelled one")
	}
	if deliveryKey("hello", &fleet.MessageFrom{}, "", "", "") != deliveryKey("hello", nil, "", "", "") {
		t.Error("a `from` that renders no label is unlabelled, and should key like nil")
	}
}

// #604, oracle 9: a key with no person is byte-for-byte the digest this driver
// computed before the person field existed, so a ledger entry written by an
// older build still matches. The literal below is the pre-change digest for
// this exact input (`hello`, no sender), pinned so a change to the key's shape
// is a decision rather than an accident.
func TestDeliveryKey_NoPersonIsThePrePersonDigest(t *testing.T) {
	const want = "59da592482395e3cf1ff4a19b4ed6d40179651245d3fd54f2225dead289d57e7"
	if got := deliveryKey("hello", nil, "", "", ""); got != want {
		t.Errorf("deliveryKey with no person = %s, want the pre-change digest %s", got, want)
	}
}

// #604: the proven person is folded in, so two people's identical text is not
// held as one; and the name is normalised the same way a person line would be,
// so two spellings that render the same line share a key.
func TestDeliveryKey_PersonIsInTheKey(t *testing.T) {
	from := &fleet.MessageFrom{Agent: "planner", Session: "s-1"}

	if deliveryKey("hello", from, "", "", "") == deliveryKey("hello", from, "Ada", "", "") {
		t.Error("the same text from two people keys the same; the second would be held as the first")
	}
	if deliveryKey("hello", nil, "Ada", "", "") != deliveryKey("hello", nil, " Ada", "", "") {
		t.Error("a person name is normalised before it reaches the key")
	}
	if deliveryKey("hello", nil, "Ada", "", "") == deliveryKey("hello", nil, "Grace", "", "") {
		t.Error("two different people must not share a key")
	}
}

// The ledger holds unconfirmedPerSession entries for a session (ADR 184, The
// cross-path ledger): one more distinct unconfirmed message evicts the oldest,
// and a retry of the evicted one is no longer held. That is a known limit, pinned
// here so a change to it is a decision rather than an accident.
func TestLedger_BoundEvictsTheOldest(t *testing.T) {
	d, _ := newRoutedDriver(t)

	total := unconfirmedPerSession + 1
	for i := 0; i < total; i++ {
		d.noteUnconfirmed("alpha💬", ledgerEntry(fmt.Sprintf("message %d", i)))
	}
	if _, held := d.unconfirmedFor("alpha💬", deliveryKey("message 0", nil, "", "", "")); held {
		t.Errorf("the oldest of %d unconfirmed messages is still held; the bound is %d", total, unconfirmedPerSession)
	}
	for i := 1; i < total; i++ {
		if _, held := d.unconfirmedFor("alpha💬", deliveryKey(fmt.Sprintf("message %d", i), nil, "", "", "")); !held {
			t.Errorf("message %d fell out of the ledger before the bound of %d was exceeded", i, unconfirmedPerSession)
		}
	}
}

// A second note for the same delivery replaces the first, so the ledger never
// holds two answers about one message.
func TestLedger_SameDeliveryIsReplacedNotDuplicated(t *testing.T) {
	d, _ := newRoutedDriver(t)
	d.noteUnconfirmed("alpha💬", ledgerEntry("hello"))
	d.noteUnconfirmed("alpha💬", ledgerEntry("hello"))
	d.mu.Lock()
	n := len(d.unconfirmed["alpha💬"])
	d.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d entries for one delivery, want 1", n)
	}
}

// The ledger is persisted with the stranded records: a restart must not turn
// "written, unconfirmed" back into "never sent". And it lapses like they do.
func TestLedger_SurvivesARestartAndExpires(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1785760000, 0)
	clock := func() time.Time { return now }

	d, _ := newRoutedDriver(t, WithState(st), withClock(clock))
	d.noteUnconfirmed("alpha💬", ledgerEntry("hello"))

	build := func(at time.Time) *Driver {
		now = at
		restarted, _ := newRoutedDriver(t, WithState(st), withClock(clock))
		return restarted
	}

	if _, held := build(now.Add(time.Minute)).unconfirmedFor("alpha💬", deliveryKey("hello", nil, "", "", "")); !held {
		t.Fatal("after a restart the entry was gone")
	}
	if _, held := build(now.Add(strandedRetention+time.Minute)).unconfirmedFor("alpha💬", deliveryKey("hello", nil, "", "", "")); held {
		t.Fatal("a lapsed entry still held the message")
	}
}

// §5.4: an id is recyclable. An entry made for one session must not gate an
// unrelated one that later took the same name.
func TestLedger_RecycledSessionIsNotBlocked(t *testing.T) {
	d, f := newRoutedDriver(t)
	e := ledgerEntry("hello")
	e.Cwd = "/work/the-session-that-used-to-have-this-name"
	d.noteUnconfirmed("alpha💬", e)
	f.mu.Lock()
	f.sessions[0].cwd = "/work/somewhere-else"
	f.mu.Unlock()

	got, err := d.Send(context.Background(), testCaller, alphaRef, "hello", routeOpts(fleet.RouteAuto))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got.Reason, "NOT been sent again") {
		t.Fatalf("an entry for another session's working directory held this one: %+v", got)
	}
	if _, held := d.unconfirmedFor("alpha💬", deliveryKey("hello", nil, "", "", "")); held {
		t.Error("the entry for a session that no longer exists was kept")
	}
}

// An entry written by a build that still had the removed peer-message route has
// no module to ask. It holds nothing and is forgotten, rather than blocking a
// send for the whole retention window (#600).
func TestLedger_AnEntryNothingCanLookUpHoldsNothing(t *testing.T) {
	d, f := newRoutedDriver(t)
	f.mu.Lock()
	cwd := f.sessions[0].cwd
	f.mu.Unlock()
	d.noteUnconfirmed("alpha💬", unconfirmedEntry{Key: deliveryKey("hello", nil, "", "", ""), Cwd: cwd})

	got, err := d.Send(context.Background(), testCaller, alphaRef, "hello", routeOpts(fleet.RouteAuto))
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeQueued || got.RouteOf() != fleet.RouteTerminal {
		t.Fatalf("got %+v, want the send to go to the terminal", got)
	}
	if _, held := d.unconfirmedFor("alpha💬", deliveryKey("hello", nil, "", "", "")); held {
		t.Error("the entry was kept")
	}
}

// The other direction. A terminal delivery that could not be confirmed leaves the
// text in the composer with a stranded record, and the terminal path's own
// stranded-record rules answer a follow-up of the same text.
func TestSend_TerminalUnknown_FollowUpIsAnsweredByTheTerminalPath(t *testing.T) {
	d, f := newRoutedDriver(t)
	f.swallowSubmit = true // the composer takes the paste and the submit never registers

	first, err := d.Send(context.Background(), testCaller, alphaRef, "hello", routeOpts(fleet.RouteTerminal))
	if err != nil {
		t.Fatal(err)
	}
	if first.Outcome != fleet.OutcomeUnknown || first.RouteOf() != fleet.RouteTerminal {
		t.Fatalf("setup: first send = %+v, want an unconfirmed terminal delivery", first)
	}

	got, err := d.Send(context.Background(), testCaller, alphaRef, "hello", routeOpts(fleet.RouteAuto))
	if err != nil {
		t.Fatal(err)
	}
	if got.RouteOf() != fleet.RouteTerminal {
		t.Errorf("auto follow-up = %+v, want the terminal path to answer", got)
	}
}

// muster #738: the proven id is in the key whether or not a person line is
// printed, so two people's identical text is never held as one.
func TestDeliveryKey_ProvenPersonIDIsInTheKey(t *testing.T) {
	if deliveryKey("hello", nil, "", "", "boss") == deliveryKey("hello", nil, "", "", "other") {
		t.Error("two proven people with no person line share a key")
	}
	if deliveryKey("hello", nil, "", "", "boss") == deliveryKey("hello", nil, "", "", "") {
		t.Error("a proven send keys like an unproven one")
	}
}
