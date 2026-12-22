package service

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/state"
)

// muster #604: on a machine whose host says more than one person holds sessions
// here, a proven turn goes to the driver carrying the person's display name. The
// driver turns that into the `[person: …]` first line. These tests drive the new
// service half through the real mux: which name is chosen, and — the part that
// must never change — that a machine with one person, or none, adds nothing.

// peopleServer is proofServer with a host people file, so a proven turn's display
// name can be seen on the SendOptions the driver received.
func peopleServer(t *testing.T, iss *proofIssuer, count int, people []humanproof.Person) (*httptest.Server, *routeDriver) {
	t.Helper()
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	pp := filepath.Join(t.TempDir(), "people.json")
	raw, _ := json.Marshal(map[string]any{"v": 1, "count": count, "people": people})
	if err := os.WriteFile(pp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	svc := New("owner")
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	svc.SetPeople(humanproof.NewPeople(pp))
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "viewer", Token: "viewer-token", Grants: []Grant{GrantSend}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)
	return srv, d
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
	hs.add(holdRecord{Session: "s1", Principal: "p", SHA256: "abc", Person: "Ada", Audit: InputRecord{Person: "id-ada"}})

	for _, tc := range []struct {
		name, person, personID string
		want                   bool
	}{
		{"a no-person repeat", "", "", false},
		{"the same person's repeat", "Ada", "id-ada", true},
		{"another person's text", "Grace", "id-grace", false},
		{"a person whose id walked in nameless", "Ada", "", false},
	} {
		if _, ok := hs.duplicate("s1", "p", "abc", "", tc.person, tc.personID); ok != tc.want {
			t.Errorf("%s: matched = %v, want %v", tc.name, ok, tc.want)
		}
	}
	// The idempotency-key branch is the caller's own contract and is unchanged.
	if _, ok := hs.duplicate("s1", "p", "different", "k1", "", ""); ok {
		t.Error("a key that was never used matched")
	}
	hs.add(holdRecord{Session: "s1", Principal: "p", SHA256: "def", Key: "k1"})
	if _, ok := hs.duplicate("s1", "p", "different", "k1", "", ""); !ok {
		t.Error("the same idempotency key from the same principal no longer matches")
	}
}

// provenHoldRig is holdsRig with a trusted proof and a people file naming one
// person of two, so a released proven send carries a person line.
func provenHoldRig(t *testing.T, iss *proofIssuer, d *holdSession) (*Service, *httptest.Server) {
	t.Helper()
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	pp := filepath.Join(t.TempDir(), "people.json")
	raw, _ := json.Marshal(map[string]any{"v": 1, "count": 2, "people": []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}}})
	if err := os.WriteFile(pp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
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
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "viewer", Token: "viewer-token", Grants: []Grant{GrantSend}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(func() { srv.Close(); _ = svc.Close() })
	return svc, srv
}
