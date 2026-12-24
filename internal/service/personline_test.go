package service

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/state"
)

// muster #604: on a machine whose host says more than one person holds sessions
// here, a proven turn goes to the driver carrying the person's display name. The
// driver turns that into the `[person: …]` first line. These tests drive the new
// service half through the real mux: which name is chosen, and — the part that
// must never change — that a machine with one person, or none, adds nothing.

// writePeopleFile writes a host people file and returns its path (#604).
func writePeopleFile(t *testing.T, count int, people []humanproof.Person) string {
	t.Helper()
	pp := filepath.Join(t.TempDir(), "people.json")
	raw, _ := json.Marshal(map[string]any{"v": 1, "count": count, "people": people})
	if err := os.WriteFile(pp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return pp
}

// peopleServerCfg is proofServer with a host people file, so a proven turn's
// display name can be seen on the SendOptions the driver received. proofOnly
// turns on the proof-only relay mode; a nil principals table uses the default
// viewer/auditor pair.
func peopleServerCfg(t *testing.T, iss *proofIssuer, count int, people []humanproof.Person, proofOnly bool, principals []Principal) (*httptest.Server, *routeDriver) {
	t.Helper()
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	svc := New("owner")
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	svc.SetPeople(humanproof.NewPeople(writePeopleFile(t, count, people)))
	svc.SetHumanRelayProofOnly(proofOnly)
	if principals == nil {
		principals = []Principal{
			{Name: "viewer", Token: "viewer-token", Grants: []Grant{GrantSend}},
			{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
		}
	}
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: principals}))
	t.Cleanup(srv.Close)
	return srv, d
}

// peopleServer is peopleServerCfg with the default principal table and the
// client-vouched relay paths left on.
func peopleServer(t *testing.T, iss *proofIssuer, count int, people []humanproof.Person) (*httptest.Server, *routeDriver) {
	t.Helper()
	return peopleServerCfg(t, iss, count, people, false, nil)
}

func TestPersonLine_MoreThanOnePersonNamesTheProvenTurn(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := peopleServer(t, iss, 2, []humanproof.Person{
		{ID: "boss", Name: "Ada Lovelace"},
		{ID: "other", Name: "Grace Hopper"},
	})
	text := "continue with the next step"
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "p-1"})), map[string]any{"text": text}))

	got := d.last(t)
	if got.Person != "Ada Lovelace" {
		t.Errorf("SendOptions.Person = %q, want the listed name", got.Person)
	}
	// The line is added by the driver, from the name; the driver still receives
	// the person's own text, unlabelled and marked as their turn.
	if !got.HumanRelay {
		t.Error("SendOptions.HumanRelay = false, want the proven turn")
	}
	if got.From != nil {
		t.Errorf("SendOptions.From = %+v, want nil for a proven turn", got.From)
	}
	// The proof's person id stays in the audit and the row's text facts are of the
	// bare text; the display name is only a label.
	if r := recordFor(t, srv, text); r.Person != "boss" || r.SHA256 != textSHA256(text) || r.Bytes != len(text) {
		t.Errorf("audit = %+v, want the proof's person id and the bare text's facts", r)
	}
}

// A proof whose person id the file does not list still says a person acted, on a
// machine that says there is more than one. The line reads "unidentified" rather
// than being dropped, and the id is not written into the line.
func TestPersonLine_UnlistedIdReadsUnidentified(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := peopleServer(t, iss, 2, []humanproof.Person{{ID: "other", Name: "Grace Hopper"}})
	text := "who is this"
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "p-2"})), map[string]any{"text": text}))

	if got := d.last(t).Person; got != "unidentified" {
		t.Errorf("SendOptions.Person = %q, want \"unidentified\"", got)
	}
	if r := recordFor(t, srv, text); r.Person != "boss" {
		t.Errorf("audit Person = %q, want the proof's person id", r.Person)
	}
}

// A name that reduces to nothing is as good as unlisted: it would render an empty
// `[person: ]` line, so the turn reads "unidentified" instead.
func TestPersonLine_NameThatReducesToNothing(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := peopleServer(t, iss, 2, []humanproof.Person{{ID: "boss", Name: ""}})
	text := "silent name"
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "p-3"})), map[string]any{"text": text}))

	if got := d.last(t).Person; got != "unidentified" {
		t.Errorf("SendOptions.Person = %q, want \"unidentified\"", got)
	}
}

// One person is no label at all: a proven turn reads exactly as it did before the
// field existed, even with a name listed.
func TestPersonLine_OnePersonAddsNothing(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := peopleServer(t, iss, 1, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})
	text := "sole operator"
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "p-4"})), map[string]any{"text": text}))

	if got := d.last(t).Person; got != "" {
		t.Errorf("SendOptions.Person = %q, want empty on a one-person machine", got)
	}
}

// No people file at all (the default): no person line, whatever the proof says.
func TestPersonLine_NoFileAddsNothing(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := proofServer(t, iss)
	text := "no file here"
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "p-5"})), map[string]any{"text": text}))

	if got := d.last(t).Person; got != "" {
		t.Errorf("SendOptions.Person = %q, want empty with no people file", got)
	}
}

// An input that is not a person's own turn gets no person line: a wrong proof is
// delivered labelled, and the label is the sender, not a person.
func TestPersonLine_NoProofGetsNoPersonLine(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := peopleServer(t, iss, 2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})
	text := "not my turn"
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader("garbage"), map[string]any{"text": text}))

	got := d.last(t)
	if got.Person != "" {
		t.Errorf("SendOptions.Person = %q, want empty without a valid proof", got.Person)
	}
	if got.From == nil {
		t.Error("the input should have been labelled by the sender")
	}
}

// A proven send the session cannot take yet is held, and the release replays the
// person line the arrival fixed — a hold does not judge a proof again.
func TestHold_ReplaysThePersonLine(t *testing.T) {
	iss := newProofIssuer(t)
	session := &holdSession{}
	session.setUnsent(true)
	_, srv := provenHoldRig(t, iss, session)
	text := "wait for the composer to clear"
	rec := receiptOf(t, postInput(t, srv, "viewer-token",
		proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "h-1"})),
		map[string]any{"text": text, "submit": true}))
	if rec.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("outcome = %q, want deferred", rec.Outcome)
	}
	session.setUnsent(false)
	holdWait(t, "the hold to release", func() bool { return len(session.got()) == 1 })

	opts := session.lastOpts()
	if opts.Person != "Ada Lovelace" {
		t.Errorf("released SendOptions.Person = %q, want the arrival's person line", opts.Person)
	}
	if opts.From != nil {
		t.Errorf("released SendOptions.From = %+v, want nil for a proven turn", opts.From)
	}
}

// Two people who send identical text to the same session are two turns, not one;
// the same text from the same person is a duplicate. The store compares the
// proof's person id, never the display name.
func TestHolds_DuplicateKeepsTwoPeopleApart(t *testing.T) {
	hs := newHoldStore()
	hs.add(holdRecord{Session: "s1", Principal: "p", SHA256: "abc", Person: "Ada", Audit: InputRecord{Via: inputViaProof, Person: "id-ada"}}, time.Time{})

	for _, tc := range []struct {
		name, personID string
		want           bool
	}{
		{"a no-person repeat", "", false},
		{"the same person's repeat", "id-ada", true},
		{"another person's text", "id-grace", false},
	} {
		if _, ok := hs.duplicate("s1", "p", "abc", "", tc.personID, false, "", ""); ok != tc.want {
			t.Errorf("%s: matched = %v, want %v", tc.name, ok, tc.want)
		}
	}
	// A hold made by a lapsed proof goes out as nobody's: only another lapsed
	// call joins it, never the person's own valid one (muster #738).
	hs.add(holdRecord{Session: "s1", Principal: "p", SHA256: "ghi", RepeatPerson: "id-ada"}, time.Time{})
	for lapsed, want := range map[bool]bool{false: false, true: true} {
		if _, ok := hs.duplicate("s1", "p", "ghi", "", "id-ada", lapsed, "", ""); ok != want {
			t.Errorf("a lapsed hold, lapsed call %v: matched = %v, want %v", lapsed, ok, want)
		}
	}
	// The idempotency-key branch is the caller's own contract and is unchanged.
	if _, ok := hs.duplicate("s1", "p", "different", "k1", "", false, "", ""); ok {
		t.Error("a key that was never used matched")
	}
	hs.add(holdRecord{Session: "s1", Principal: "p", SHA256: "def", Key: "k1"}, time.Time{})
	if _, ok := hs.duplicate("s1", "p", "different", "k1", "", false, "", ""); !ok {
		t.Error("the same idempotency key from the same principal no longer matches")
	}
}

// provenHoldRigOn is holdsRig with a trusted proof and a people file, so a
// released proven send carries a person line. The state store, key list and
// people path are the caller's, so a test can restart with the same state dir or
// edit the people file between arrival and release.
func provenHoldRigOn(t *testing.T, st *state.Store, d *holdSession, keys, pp string) (*Service, *httptest.Server) {
	t.Helper()
	svc, err := NewWithState("owner", st)
	if err != nil {
		t.Fatal(err)
	}
	svc.setHoldPoll(20 * time.Millisecond)
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	svc.SetPeople(humanproof.NewPeople(pp))
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	svc.StartHolds()
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "viewer", Token: "viewer-token", Grants: []Grant{GrantSend}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(func() { srv.Close(); _ = svc.Close() })
	return svc, srv
}

// provenHoldRig is provenHoldRigOn with a one-off state dir, key list and people
// file naming one person of two, so a released proven send carries a person line.
func provenHoldRig(t *testing.T, iss *proofIssuer, d *holdSession) (*Service, *httptest.Server) {
	t.Helper()
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	pp := writePeopleFile(t, 2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return provenHoldRigOn(t, st, d, keys, pp)
}

// relayPeopleMachines wires two services as peers so a proven turn entering one
// machine is judged by the machine that owns the session (muster #604), and
// returns the owning machine's driver and both servers. Each machine is given
// its own people file, so a test can see whose file decided the line.
func relayPeopleMachines(t *testing.T, iss *proofIssuer, ownerCount int, ownerPeople []humanproof.Person, entryCount int, entryPeople []humanproof.Person) (*routeDriver, *httptest.Server, *httptest.Server) {
	t.Helper()
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)

	ownerSvc := New("owner")
	ownerSvc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	ownerSvc.SetPeople(humanproof.NewPeople(writePeopleFile(t, ownerCount, ownerPeople)))
	od := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := ownerSvc.RegisterLocalDriver("stub", od); err != nil {
		t.Fatal(err)
	}
	if err := ownerSvc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	owner := httptest.NewServer(NewMux(ownerSvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantSend}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(owner.Close)

	// The entering machine trusts no key list: the proof is the owner's to judge.
	entrySvc := New("entrybox")
	entrySvc.SetPeople(humanproof.NewPeople(writePeopleFile(t, entryCount, entryPeople)))
	if err := entrySvc.RegisterLocalDriver("stub", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	if err := entrySvc.RegisterPeerDriver("owner",
		remote.New("owner", owner.URL, remote.WithIdentity("peer-token"), remote.WithSelf("entrybox"))); err != nil {
		t.Fatal(err)
	}
	entry := httptest.NewServer(NewMux(entrySvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "viewer", Token: "viewer-token", Grants: []Grant{GrantSend, GrantRelay}},
	}}))
	t.Cleanup(entry.Close)
	return od, owner, entry
}

// The person line is decided by the machine that owns the session, from its own
// people file — the entering machine's file names nobody here.
func TestPersonLine_RelayUsesTheOwningMachinesFile(t *testing.T) {
	iss := newProofIssuer(t)

	// The owner names the person; the entering machine names the same id
	// differently. The owner's name is the one delivered.
	od, _, entry := relayPeopleMachines(t, iss,
		2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}},
		2, []humanproof.Person{{ID: "boss", Name: "Grace Hopper"}})
	text := "across the wire"
	mustOK(t, postInputTo(t, entry, "owner", "viewer-token",
		proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "rp-1"})),
		map[string]any{"text": text}))
	if got := od.last(t).Person; got != "Ada Lovelace" {
		t.Errorf("owner's driver Person = %q, want the owning machine's name", got)
	}

	// The owner names one person: no line, whatever the entering machine's file
	// says. The entering machine's file decides nothing.
	od2, _, entry2 := relayPeopleMachines(t, iss,
		1, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}},
		2, []humanproof.Person{{ID: "boss", Name: "Grace Hopper"}})
	text2 := "entering machine names many"
	mustOK(t, postInputTo(t, entry2, "owner", "viewer-token",
		proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text2, id: "rp-2"})),
		map[string]any{"text": text2}))
	if got := od2.last(t).Person; got != "" {
		t.Errorf("owner's driver Person = %q, want empty — the owner names one person", got)
	}
}

// A proven send held while the composer is full is released with the name the
// arrival fixed: editing the people file and restarting the machine in between
// does not re-judge it.
func TestHold_AReleaseReplaysTheArrivalsName(t *testing.T) {
	iss := newProofIssuer(t)
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	pp := writePeopleFile(t, 2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})

	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	svc, srv := provenHoldRigOn(t, st, d, keys, pp)
	text := "hold me through a restart"
	rec := receiptOf(t, postInput(t, srv, "viewer-token",
		proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "hr-1"})),
		map[string]any{"text": text, "submit": true}))
	if rec.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("outcome = %q, want deferred", rec.Outcome)
	}

	// The file is edited while the hold waits, then the machine restarts.
	raw, _ := json.Marshal(map[string]any{"v": 1, "count": 2,
		"people": []humanproof.Person{{ID: "boss", Name: "Ada Byron"}}})
	if err := os.WriteFile(pp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d2 := &holdSession{Driver: stub.Driver{DeadlineMs: 500}}
	provenHoldRigOn(t, st2, d2, keys, pp)
	holdWait(t, "the hold to release after the restart", func() bool { return len(d2.got()) == 1 })
	if got := d2.lastOpts().Person; got != "Ada Lovelace" {
		t.Errorf("released Person = %q, want the arrival's name, not the edited file's", got)
	}
}

// Two people who prove the same text to the same session are two turns; the same
// person's repeat is the same turn. The store compares the proof's person id.
func TestHold_TwoPeopleSameText(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	pp := writePeopleFile(t, 2, []humanproof.Person{
		{ID: "boss", Name: "Ada Lovelace"},
		{ID: "other", Name: "Grace Hopper"},
	})
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	session := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	_, srv := provenHoldRigOn(t, st, session, keys, pp)
	text := "the same words"

	proven := func(id, person string) fleet.DeliveryReceipt {
		return receiptOf(t, postInput(t, srv, "viewer-token",
			proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: id, person: person})),
			map[string]any{"text": text, "submit": true}))
	}
	boss, other := proven("two-1", "boss"), proven("two-2", "other")
	if boss.Outcome != fleet.OutcomeDeferred || other.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("boss=%+v other=%+v, want both deferred", boss, other)
	}
	if boss.HoldID == other.HoldID {
		t.Fatal("two people's identical text folded into one hold")
	}
	if repeat := proven("two-3", "boss"); repeat.HoldID != boss.HoldID {
		t.Errorf("the same person's repeat = %q, want the first hold %q", repeat.HoldID, boss.HoldID)
	}

	session.setUnsent(false)
	holdWait(t, "both turns", func() bool { return len(session.got()) == 2 })
	time.Sleep(100 * time.Millisecond)
	if got := session.got(); len(got) != 2 {
		t.Fatalf("delivered %v, want exactly the two people's turns", got)
	}
	persons := map[string]int{}
	for _, o := range session.gotOpts() {
		persons[o.Person]++
	}
	if persons["Ada Lovelace"] != 1 || persons["Grace Hopper"] != 1 {
		t.Errorf("delivered person lines = %v, want one of each", persons)
	}
}

// An input that is not a person's own proven turn gets no person line: no proof,
// an expired proof, or a proof already spent reads labelled, never with a name.
func TestPersonLine_NoValidProofGetsFromLabelNotPerson(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := peopleServer(t, iss, 2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})
	now := time.Now()

	// No proof at all.
	text := "no proof"
	mustOK(t, postInput(t, srv, "viewer-token", nil, map[string]any{"text": text}))
	if got := d.last(t); got.Person != "" || got.From == nil {
		t.Errorf("no proof: person=%q from=%+v, want labelled with no person line", got.Person, got.From)
	}

	// A proof whose window closed.
	text = "expired"
	mustOK(t, postInput(t, srv, "viewer-token",
		proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "np-1",
			iat: now.Add(-3 * time.Minute), exp: now.Add(-2 * time.Minute)})),
		map[string]any{"text": text}))
	if got := d.last(t); got.Person != "" || got.From == nil {
		t.Errorf("expired: person=%q from=%+v, want labelled with no person line", got.Person, got.From)
	}

	// A valid proof, then the same proof again: the first names the person, the
	// spent one is delivered labelled with no person line.
	text = "once only"
	proof := iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "np-2"})
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(proof), map[string]any{"text": text}))
	if got := d.last(t).Person; got != "Ada Lovelace" {
		t.Errorf("first use: person = %q, want the listed name", got)
	}
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(proof), map[string]any{"text": text}))
	if got := d.last(t); got.Person != "" || got.From == nil {
		t.Errorf("replayed: person=%q from=%+v, want labelled with no person line", got.Person, got.From)
	}
}

// A `from` the body carries is a label, and a label prints: it wins over the
// proven person's line, so the turn is sent under the body's sender alone.
func TestPersonLine_FromBodyWinsOverTheProof(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := peopleServer(t, iss, 2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})
	text := "the body names the sender"
	mustOK(t, postInput(t, srv, "viewer-token",
		proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "fw-1"})),
		map[string]any{"text": text, "from": map[string]any{"agent": "agent-a"}}))
	got := d.last(t)
	if got.Person != "" {
		t.Errorf("person = %q, want empty when the body carries a printable from", got.Person)
	}
	if got.From == nil || got.From.Agent != "agent-a" {
		t.Fatalf("from = %+v, want the body's sender", got.From)
	}
}

// A human-relay grant makes an input a person's own turn without a proof — and
// without a proof there is no person id, so no person line. Under proof-only the
// grant stops making a human relay at all: the input is labelled, still nameless.
func TestPersonLine_HumanRelayGrantNoProof(t *testing.T) {
	iss := newProofIssuer(t)
	principals := []Principal{
		{Name: "relay", Token: "relay-token", Grants: []Grant{GrantSend, GrantHumanRelay}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}
	people := []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}}

	srv, d := peopleServerCfg(t, iss, 2, people, false, principals)
	mustOK(t, postInput(t, srv, "relay-token", nil, map[string]any{"text": "a relayed turn"}))
	if got := d.last(t); !got.HumanRelay || got.From != nil || got.Person != "" {
		t.Errorf("grant: humanRelay=%v from=%+v person=%q, want the turn with no person line",
			got.HumanRelay, got.From, got.Person)
	}

	srv2, d2 := peopleServerCfg(t, iss, 2, people, true, principals)
	mustOK(t, postInput(t, srv2, "relay-token", nil, map[string]any{"text": "a labelled turn"}))
	if got := d2.last(t); got.HumanRelay || got.From == nil || got.Person != "" {
		t.Errorf("proof-only: humanRelay=%v from=%+v person=%q, want labelled with no person line",
			got.HumanRelay, got.From, got.Person)
	}
}
