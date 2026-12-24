package service

import (
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/state"
)

// muster #738: the proven person is part of what makes two sends the same, and a
// proof is spent by its first use. A retry of one request must stay one message.
func TestHolds_ARetryWithALapsedProofIsOneSend(t *testing.T) {
	const text = "please continue"
	long := time.Now().Add(-time.Minute)
	for _, c := range []struct {
		name string
		// onePerson leaves the machine with no person line to print.
		onePerson     bool
		first, second proofFor
		turns         int
	}{
		{"the same header again", true, proofFor{id: "p1"}, proofFor{id: "p1"}, 1},
		{"the same header, on a machine that prints a person line", false, proofFor{id: "p1"}, proofFor{id: "p1"}, 1},
		{"an expired proof both times", true,
			proofFor{id: "p1", iat: long, exp: long.Add(30 * time.Second)},
			proofFor{id: "p1", iat: long, exp: long.Add(30 * time.Second)}, 1},
		{"a retry whose proof has expired", false, proofFor{id: "p1"},
			proofFor{id: "p2", iat: long, exp: long.Add(30 * time.Second)}, 1},
		{"a fresh proof of the same person", true, proofFor{id: "p1"}, proofFor{id: "p2"}, 1},
		// Bad for any other reason: it says nothing of who sent it.
		{"a proof for other words", true, proofFor{id: "p1"}, proofFor{id: "p2", text: "other words"}, 2},
		{"a proof for another session", true, proofFor{id: "p1"}, proofFor{id: "p2", target: "s2"}, 2},
		{"an expired proof for other words", true, proofFor{id: "p1"},
			proofFor{id: "p2", text: "other words", iat: long, exp: long.Add(30 * time.Second)}, 2},
		{"another person's spent id", true, proofFor{id: "p1"}, proofFor{id: "p1", person: "grace"}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			iss := newProofIssuer(t)
			keys := filepath.Join(t.TempDir(), "keys.json")
			iss.keyList(t, keys)
			st, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			people := filepath.Join(t.TempDir(), "absent.json")
			if !c.onePerson {
				people = writePeopleFile(t, 2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})
			}
			session := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
			_, srv := provenHoldRigOn(t, st, session, keys, people)
			send := func(p proofFor) fleet.DeliveryReceipt {
				p.aud = "owner"
				if p.target == "" {
					p.target = "s1"
				}
				if p.text == "" {
					p.text = text
				}
				return receiptOf(t, postInput(t, srv, "viewer-token", proofHeader(iss.mint(t, p)),
					map[string]any{"text": text, "submit": true}))
			}
			a, b := send(c.first), send(c.second)
			if a.Outcome != fleet.OutcomeDeferred || b.Outcome != fleet.OutcomeDeferred {
				t.Fatalf("a=%+v b=%+v", a, b)
			}
			if same := a.HoldID == b.HoldID; same != (c.turns == 1) {
				t.Errorf("same hold = %v, want %v", same, c.turns == 1)
			}
			session.setUnsent(false)
			holdWait(t, "the turns", func() bool { return len(session.got()) >= c.turns })
			time.Sleep(200 * time.Millisecond)
			if n := len(session.got()); n != c.turns {
				t.Errorf("turns delivered = %d, want %d", n, c.turns)
			}
		})
	}
}

// The other order. A call whose proof had lapsed goes out as nobody's, so the
// person's own later send with a valid one is a second message, sent as theirs;
// the lapsed call repeated afterwards is still a repeat.
func TestHolds_ALapsedSendDoesNotStandForThePersons(t *testing.T) {
	const text = "please continue"
	long := time.Now().Add(-time.Minute)
	for _, onePerson := range []bool{true, false} {
		iss := newProofIssuer(t)
		keys := filepath.Join(t.TempDir(), "keys.json")
		iss.keyList(t, keys)
		st, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		people := filepath.Join(t.TempDir(), "absent.json")
		if !onePerson {
			people = writePeopleFile(t, 2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})
		}
		session := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
		_, srv := provenHoldRigOn(t, st, session, keys, people)
		send := func(p proofFor) fleet.DeliveryReceipt {
			p.aud, p.target, p.text = "owner", "s1", text
			return receiptOf(t, postInput(t, srv, "viewer-token", proofHeader(iss.mint(t, p)),
				map[string]any{"text": text, "submit": true}))
		}
		expired := proofFor{id: "old", iat: long, exp: long.Add(30 * time.Second)}
		first, own, again := send(expired), send(proofFor{id: "new"}), send(expired)
		if first.HoldID == own.HoldID || again.HoldID != first.HoldID {
			t.Errorf("onePerson=%v: holds %s, %s, %s; want the valid one apart and the repeat on the first",
				onePerson, first.HoldID, own.HoldID, again.HoldID)
		}
		session.setUnsent(false)
		holdWait(t, "the turns", func() bool { return len(session.got()) >= 2 })
		time.Sleep(200 * time.Millisecond)
		sent := session.gotOpts()
		if len(sent) != 2 {
			t.Fatalf("onePerson=%v: turns delivered = %d, want 2", onePerson, len(sent))
		}
		if sent[0].HumanRelay || sent[0].Person != "" || !sent[0].PersonLapsed {
			t.Errorf("onePerson=%v: the lapsed send went out as %+v", onePerson, sent[0])
		}
		if !sent[1].HumanRelay && sent[1].Person == "" || sent[1].PersonLapsed {
			t.Errorf("onePerson=%v: the valid send went out as nobody's: %+v", onePerson, sent[1])
		}
	}
}

// A lapsed proof recognises a repeat and does nothing else: the send is not the
// person's, its entry does not name them and its text gets no person line.
func TestLapsedProof_MakesNothingThePersons(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	svc := New("owner")
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	svc.SetPeople(humanproof.NewPeople(writePeopleFile(t, 2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})))
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: senderPrincipals()}))
	t.Cleanup(srv.Close)
	h := proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: "go", id: "p1"}))
	for range 2 {
		mustOK(t, postInput(t, srv, "plain-token", h, map[string]any{"text": "go"}))
	}
	d.mu.Lock()
	opts := d.opts[len(d.opts)-1]
	d.mu.Unlock()
	if opts.PersonID != "boss" {
		t.Errorf("PersonID = %q, want the lapsed proof's person", opts.PersonID)
	}
	if opts.Person != "" || opts.HumanRelay || opts.From == nil {
		t.Errorf("a lapsed proof changed the send: person=%q relay=%v from=%v", opts.Person, opts.HumanRelay, opts.From)
	}
	if opts.Sender == nil || opts.Sender.Kind != fleet.OpenerUnknown {
		t.Errorf("sender = %+v, want unknown", opts.Sender)
	}
}
