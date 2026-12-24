package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/state"
)

// muster #588: a send a session cannot take now is held by the service and
// delivered, in order and once, when it can.

// holdSession is a session whose composer can hold unsent text: while it
// does, a send is refused for a cause that clears by itself, as the real driver
// refuses it. Once it is clear the text is delivered.
type holdSession struct {
	stub.Driver
	mu     sync.Mutex
	unsent bool
	gone   bool
	// hardRefusal makes Send refuse once unsent is false, WITHOUT
	// ClearsByItself: a cause the release cannot fix, so the hold ends
	// refused rather than staying open (muster #683's non-accepted endings).
	hardRefusal bool
	delivered   []string
	// deliveredOpts is the SendOptions of each delivery, in the same order as
	// delivered. Unlike opts it excludes the refusals the composer returned
	// while the hold waited, so a test can read the options a release actually
	// used (#604: the person line of each released turn).
	deliveredOpts []driver.SendOptions
	attempts      int
	opts          []driver.SendOptions
}

func (d *holdSession) Send(_ context.Context, _ fleet.Request, _ fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.attempts++
	d.opts = append(d.opts, opts)
	if d.unsent {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "composer holds unsent input"}.Clearing(), nil
	}
	if d.hardRefusal {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "the composer will not take it"}, nil
	}
	d.delivered = append(d.delivered, text)
	d.deliveredOpts = append(d.deliveredOpts, opts)
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

// gotOpts is the SendOptions of each delivery, in delivery order (#604).
func (d *holdSession) gotOpts() []driver.SendOptions {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]driver.SendOptions(nil), d.deliveredOpts...)
}

// lastOpts is the SendOptions of the driver's most recent Send (#604, for the
// released hold).
func (d *holdSession) lastOpts() driver.SendOptions {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.opts) == 0 {
		return driver.SendOptions{}
	}
	return d.opts[len(d.opts)-1]
}

func (d *holdSession) State(context.Context, fleet.Request, fleet.SessionRef) (fleet.SessionState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gone {
		return fleet.SessionState{}, fleet.ErrNoSuchSession
	}
	return fleet.SessionState{}, driver.ErrUnsupported
}

func (d *holdSession) setUnsent(v bool) {
	d.mu.Lock()
	d.unsent = v
	d.mu.Unlock()
}

func (d *holdSession) setHardRefusal(v bool) {
	d.mu.Lock()
	d.hardRefusal = v
	d.mu.Unlock()
}

func (d *holdSession) setGone() {
	d.mu.Lock()
	d.gone = true
	d.mu.Unlock()
}

func (d *holdSession) got() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.delivered...)
}

func holdsRig(t *testing.T, st *state.Store, d *holdSession) (*Service, *httptest.Server) {
	t.Helper()
	svc, err := NewWithState("owner", st)
	if err != nil {
		t.Fatal(err)
	}
	svc.setHoldPoll(20 * time.Millisecond)
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	svc.StartHolds()
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "agent", Token: "agent-token", Grants: []Grant{GrantSend, GrantRead}},
		{Name: "other", Token: "other-token", Grants: []Grant{GrantSend, GrantRead}},
		{Name: "reader", Token: "reader-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(func() { srv.Close(); _ = svc.Close() })
	return svc, srv
}

func receiptOf(t *testing.T, resp *http.Response) fleet.DeliveryReceipt {
	t.Helper()
	mustOK(t, resp)
	var r fleet.DeliveryReceipt
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatal(err)
	}
	return r
}

func holdWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func holdEvents(svc *Service, kind fleet.EventKind) []fleet.DeliveryHoldPayload {
	svc.events.mu.Lock()
	defer svc.events.mu.Unlock()
	var out []fleet.DeliveryHoldPayload
	for _, ev := range svc.events.ring {
		if ev.Kind == kind {
			out = append(out, ev.Payload.(fleet.DeliveryHoldPayload))
		}
	}
	return out
}

func TestDeferred_FiveSendsAreHeldAndDeliveredInOrderOnce(t *testing.T) {
	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	svc, srv := holdsRig(t, nil, d)

	ids := map[string]bool{}
	for i := 0; i < 5; i++ {
		text := "report " + string(rune('A'+i))
		r := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": text}))
		if r.Outcome != fleet.OutcomeDeferred || r.HoldID == "" {
			t.Fatalf("send %d: %+v, want deferred with a holdId", i, r)
		}
		if !strings.Contains(r.Reason, "unsent input") && i == 0 {
			t.Errorf("reason = %q, want the cause", r.Reason)
		}
		ids[r.HoldID] = true
	}
	if len(ids) != 5 {
		t.Fatalf("hold ids = %d distinct, want 5", len(ids))
	}
	if got := d.got(); len(got) != 0 {
		t.Fatalf("delivered %v while the composer held text", got)
	}

	d.setUnsent(false)
	holdWait(t, "all five delivered", func() bool { return len(d.got()) == 5 })
	time.Sleep(100 * time.Millisecond) // a second pass must not deliver anything twice
	want := []string{"report A", "report B", "report C", "report D", "report E"}
	if got := d.got(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("delivered %v, want %v in order, once each", got, want)
	}

	// The events show deferred then released for each hold.
	deferred := holdEvents(svc, fleet.EventDeliveryDeferred)
	released := holdEvents(svc, fleet.EventDeliveryReleased)
	if len(deferred) != 5 || len(released) != 5 {
		t.Fatalf("events: %d deferred, %d released, want 5 and 5", len(deferred), len(released))
	}
	for i := range deferred {
		if deferred[i].HoldID != released[i].HoldID || released[i].Outcome != fleet.OutcomeQueued {
			t.Errorf("event %d: deferred %+v, released %+v", i, deferred[i], released[i])
		}
	}

	// The audit shows deferred then queued for each hold, with the sender facts.
	byHold := map[string][]string{}
	svc.inputAudit.mu.Lock()
	for _, r := range svc.inputAudit.recs {
		if r.HoldID != "" {
			byHold[r.HoldID] = append(byHold[r.HoldID], r.Direction+":"+r.Outcome)
			if r.Principal != "agent" || r.HumanRelay {
				t.Errorf("audit record %+v lost who sent it", r)
			}
		}
	}
	svc.inputAudit.mu.Unlock()
	for id := range ids {
		if got := strings.Join(byHold[id], " "); got != "local:deferred released:queued" {
			t.Errorf("audit for %s = %q, want deferred then queued", id, got)
		}
	}
}

func TestDeferred_ARepeatWhileTheHoldIsOpenIsTheSameHold(t *testing.T) {
	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	_, srv := holdsRig(t, nil, d)
	first := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "same"}))
	again := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "same"}))
	keyed1 := receiptOf(t, postInput(t, srv, "agent-token", map[string]string{"Idempotency-Key": "k1"}, map[string]any{"text": "one"}))
	keyed2 := receiptOf(t, postInput(t, srv, "agent-token", map[string]string{"Idempotency-Key": "k1"}, map[string]any{"text": "reworded"}))
	// Another principal sending the same text is another sender's message.
	other := receiptOf(t, postInput(t, srv, "other-token", nil, map[string]any{"text": "same"}))
	if again.HoldID != first.HoldID || keyed2.HoldID != keyed1.HoldID {
		t.Errorf("a repeat made a second hold: %+v / %+v, %+v / %+v", first, again, keyed1, keyed2)
	}
	if other.HoldID == first.HoldID {
		t.Error("two principals' sends were folded into one hold")
	}
	d.setUnsent(false)
	holdWait(t, "delivery", func() bool { return len(d.got()) == 3 })
	time.Sleep(100 * time.Millisecond)
	if got := d.got(); len(got) != 3 {
		t.Fatalf("delivered %v, want three distinct sends once each", got)
	}
}

func TestDeferred_ARestartKeepsTheQueue(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	svc, srv := holdsRig(t, st, d)
	for _, text := range []string{"one", "two", "three"} {
		if r := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": text})); r.Outcome != fleet.OutcomeDeferred {
			t.Fatalf("%q: %+v", text, r)
		}
	}
	srv.Close()
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}

	// A new process, with a composer that has cleared.
	st2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d2 := &holdSession{Driver: stub.Driver{DeadlineMs: 500}}
	holdsRig(t, st2, d2)
	holdWait(t, "the queue to be delivered after the restart", func() bool { return len(d2.got()) == 3 })
	if got := strings.Join(d2.got(), ","); got != "one,two,three" {
		t.Fatalf("delivered %q, want one,two,three", got)
	}
}

func TestDeferred_AReleaseInterruptedByARestartIsUnknownAndNotSentAgain(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	doc := holdDoc{Seq: 2, Holds: []holdRecord{
		{ID: "hold_a", Seq: 1, Session: "s1", Text: "may have landed", SHA256: "x", Attempting: true, ExpiresAt: time.Now().Add(time.Hour)},
		{ID: "hold_b", Seq: 2, Session: "s1", Text: "still waiting", SHA256: "y", ExpiresAt: time.Now().Add(time.Hour)},
	}}
	if err := st.Save(holdStateName, doc); err != nil {
		t.Fatal(err)
	}
	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}}
	svc, _ := holdsRig(t, st, d)
	holdWait(t, "the second hold", func() bool { return len(d.got()) == 1 })
	if got := d.got(); got[0] != "still waiting" {
		t.Fatalf("delivered %v: the interrupted text must never be sent again", got)
	}
	rel := holdEvents(svc, fleet.EventDeliveryReleased)
	if len(rel) == 0 || rel[0].HoldID != "hold_a" || rel[0].Outcome != fleet.OutcomeUnknown {
		t.Fatalf("released events = %+v, want hold_a unknown first", rel)
	}
}

func TestDeferred_ARefusalTimeWillNotFixStaysRefused(t *testing.T) {
	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	_, srv := holdsRig(t, nil, d)

	// The request's own shape.
	if resp := postInput(t, srv, "agent-token", nil, map[string]any{"text": ""}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty text: status %d, want 400", resp.StatusCode)
	}
	// A missing grant.
	if resp := postInput(t, srv, "reader-token", nil, map[string]any{"text": "x"}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no send grant: status %d, want 401", resp.StatusCode)
	}
	// A send whose meaning is bound to the composer as it is now.
	for name, body := range map[string]map[string]any{
		"resumeIfStranded":  {"text": "x", "resumeIfStranded": true},
		"replaceIfStranded": {"text": "x", "replaceIfStranded": true},
		"submit false":      {"text": "x", "submit": false},
		"expect":            {"text": "x", "expect": "abc"},
	} {
		r := receiptOf(t, postInput(t, srv, "agent-token", nil, body))
		if r.Outcome != fleet.OutcomeRefused || r.HoldID != "" {
			t.Errorf("%s: %+v, want refused and no hold", name, r)
		}
	}
	// #600: a request naming the removed inbox route is an unknown route: 400
	// invalid, never a receipt.
	if resp := postInput(t, srv, "agent-token", nil, map[string]any{"text": "x", "route": "inbox"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("the removed inbox route: status %d, want 400", resp.StatusCode)
	}
}

func TestDeferred_ASendBehindAnOpenHoldWaitsEvenOnAnIdleSession(t *testing.T) {
	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	svc, srv := holdsRig(t, nil, d)
	svc.setHoldPoll(time.Hour) // the loop sleeps; only a send or a kick wakes it

	first := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "first"}))
	// Three attempts, all refused: the POST's own send, then the two passes a
	// starting release loop makes (on start, and on the wake queued before it
	// started). After fewer, a pass may still be coming that finds the composer
	// clear and delivers the first hold before the second send arrives (#765).
	holdWait(t, "the loop's start-up passes", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.attempts >= 3 })
	d.setUnsent(false)
	second := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "second"}))
	if second.Outcome != fleet.OutcomeDeferred || second.HoldID == first.HoldID {
		t.Fatalf("second = %+v, want its own hold behind the first", second)
	}
	holdWait(t, "both delivered", func() bool { return len(d.got()) == 2 })
	if got := strings.Join(d.got(), ","); got != "first,second" {
		t.Fatalf("delivered %q, want first,second", got)
	}
}

func TestDeferred_HoldsAreListedAndCancelledByTheirOwner(t *testing.T) {
	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	svc, srv := holdsRig(t, nil, d)
	mine := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "mine"}))
	theirs := receiptOf(t, postInput(t, srv, "other-token", nil, map[string]any{"text": "theirs"}))

	list := func(token string) fleet.HoldList {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/machines/owner/sessions/s1/holds", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		mustOK(t, resp)
		var out fleet.HoldList
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	del := func(token, id string) *http.Response {
		req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/machines/owner/sessions/s1/holds/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}

	if got := list("agent-token").Holds; len(got) != 1 || got[0].HoldID != mine.HoldID || got[0].Position != 1 || got[0].State != fleet.HoldOpen {
		t.Fatalf("agent's holds = %+v, want only its own", got)
	}
	if got := list("other-token").Holds; len(got) != 1 || got[0].HoldID != theirs.HoldID || got[0].Position != 2 {
		t.Fatalf("other's holds = %+v, want only its own, second in the queue", got)
	}
	if resp := del("agent-token", theirs.HoldID); resp.StatusCode != http.StatusNotFound {
		t.Errorf("cancelling another sender's hold: %d, want 404", resp.StatusCode)
	}
	if resp := del("reader-token", mine.HoldID); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("cancelling without the send grant: %d, want 401", resp.StatusCode)
	}
	resp := del("agent-token", mine.HoldID)
	mustOK(t, resp)
	var h fleet.Hold
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil || h.State != fleet.HoldCancelled {
		t.Fatalf("cancel answered %+v (%v), want cancelled", h, err)
	}
	if ended := holdEvents(svc, fleet.EventDeliveryEnded); len(ended) != 1 || ended[0].State != fleet.HoldCancelled {
		t.Fatalf("ended events = %+v, want one cancelled", ended)
	}
	d.setUnsent(false)
	holdWait(t, "the other hold", func() bool { return len(d.got()) == 1 })
	if got := d.got(); got[0] != "theirs" {
		t.Fatalf("delivered %v: a cancelled hold must never be delivered", got)
	}
}

func TestDeferred_AHoldExpiresAndEndsWithTheSession(t *testing.T) {
	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	svc, srv := holdsRig(t, nil, d)
	svc.SetHoldExpiry(50 * time.Millisecond)
	a := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "stale"}))
	holdWait(t, "expiry", func() bool {
		for _, e := range holdEvents(svc, fleet.EventDeliveryEnded) {
			if e.HoldID == a.HoldID && e.State == fleet.HoldExpired {
				return true
			}
		}
		return false
	})
	svc.SetHoldExpiry(time.Hour)
	b := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "orphan"}))
	d.setGone()
	holdWait(t, "the session to end the hold", func() bool {
		for _, e := range holdEvents(svc, fleet.EventDeliveryEnded) {
			if e.HoldID == b.HoldID && e.State == fleet.HoldEnded {
				return true
			}
		}
		return false
	})
	if got := d.got(); len(got) != 0 {
		t.Fatalf("delivered %v for holds that ended", got)
	}
}

// Acceptance (muster #683, Done-when): `done` set while a hold is open is
// cleared when the hold is LATER released with an accepted outcome, and exactly
// one session.labels event announces it — carrying the record's own start time,
// not the nil the input handler passes in.
func TestDone_AReleasedHoldClearsIt(t *testing.T) {
	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	svc, srv := holdsRig(t, nil, d)
	started := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

	if r := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "held work"})); r.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("send = %+v, want deferred", r)
	}
	// `done` arrives while the hold waits — the #609 gap: the release, not the
	// arrival, is the accepted input.
	svc.labels.setIfAbsent("stub", "s1", &started, map[string]string{fleet.LabelDone: "wrap@2026-12-18T03:00:00Z"}, time.Time{})
	before := eventCount(svc, fleet.EventSessionLabels)

	d.setUnsent(false)
	// Wait on the EVENT, not the label store (muster #683 rework): the release
	// goroutine clears the store, then relabels history, then publishes, so a
	// wait on the store can return before the publish and count zero events.
	holdWait(t, "the release's clear event", func() bool {
		return eventCount(svc, fleet.EventSessionLabels) > before
	})

	if _, ok := svc.labels.get("stub", "s1", &started)[fleet.LabelDone]; ok {
		t.Errorf("releasing a held send left done in place")
	}
	if after := eventCount(svc, fleet.EventSessionLabels); after != before+1 {
		t.Errorf("session.labels events = %d, want %d (one clear)", after, before+1)
	}
	if got := d.got(); len(got) != 1 {
		t.Errorf("delivered %v, want the held text exactly once", got)
	}

	var clear *fleet.SessionLabelsPayload
	svc.events.mu.Lock()
	for _, ev := range svc.events.ring {
		if ev.Kind != fleet.EventSessionLabels {
			continue
		}
		p := ev.Payload.(fleet.SessionLabelsPayload)
		if p.Ref.ID == "s1" {
			q := p
			clear = &q
		}
	}
	svc.events.mu.Unlock()
	if clear == nil || clear.StartedAt == nil || !clear.StartedAt.Equal(started) {
		t.Errorf("the release's clear event startedAt = %v, want %v (#683)", clear, started)
	}
}

// Acceptance (muster #683, Done-when): a hold that ends WITHOUT accepting the
// text leaves `done` in place — refused, expired or cancelled. Only an accepted
// release is new work; an unknown or non-accepted ending accepted nothing.
func TestDone_AHoldThatEndsWithoutAcceptingLeavesIt(t *testing.T) {
	started := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

	held := func(t *testing.T, before func(*Service)) (*Service, *httptest.Server, *holdSession, fleet.DeliveryReceipt) {
		t.Helper()
		d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
		svc, srv := holdsRig(t, nil, d)
		if before != nil {
			before(svc)
		}
		r := receiptOf(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "held work"}))
		if r.Outcome != fleet.OutcomeDeferred {
			t.Fatalf("send = %+v, want deferred", r)
		}
		svc.labels.setIfAbsent("stub", "s1", &started, map[string]string{fleet.LabelDone: "wrap@2026-12-18T03:00:00Z"}, time.Time{})
		return svc, srv, d, r
	}
	doneLeft := func(t *testing.T, svc *Service) {
		t.Helper()
		if _, ok := svc.labels.get("stub", "s1", &started)[fleet.LabelDone]; !ok {
			t.Errorf("a hold that accepted nothing cleared done")
		}
	}
	ended := func(svc *Service, id, state string) func() bool {
		return func() bool {
			for _, e := range holdEvents(svc, fleet.EventDeliveryEnded) {
				if e.HoldID == id && e.State == state {
					return true
				}
			}
			return false
		}
	}

	t.Run("refused", func(t *testing.T) {
		svc, _, d, r := held(t, nil)
		// Set the cause first so the loop cannot deliver in the gap, then let
		// the composer take input again: the send refuses for the release's
		// own reason, which the hold cannot clear.
		d.setHardRefusal(true)
		d.setUnsent(false)
		holdWait(t, "the hold to end refused", ended(svc, r.HoldID, fleet.HoldRefused))
		doneLeft(t, svc)
		if got := d.got(); len(got) != 0 {
			t.Errorf("a refused hold delivered %v", got)
		}
	})

	t.Run("expired", func(t *testing.T) {
		// The expiry is fixed at the send, so it has to be short before the
		// hold is created.
		svc, _, _, r := held(t, func(svc *Service) { svc.SetHoldExpiry(50 * time.Millisecond) })
		holdWait(t, "the hold to expire", ended(svc, r.HoldID, fleet.HoldExpired))
		doneLeft(t, svc)
	})

	t.Run("cancelled", func(t *testing.T) {
		svc, srv, d, r := held(t, nil)
		req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/machines/owner/sessions/s1/holds/"+r.HoldID, nil)
		req.Header.Set("Authorization", "Bearer agent-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		mustOK(t, resp)
		holdWait(t, "the hold to end cancelled", ended(svc, r.HoldID, fleet.HoldCancelled))
		doneLeft(t, svc)
		d.setUnsent(false) // even a later clear must not deliver a cancelled hold
		time.Sleep(50 * time.Millisecond)
		if got := d.got(); len(got) != 0 {
			t.Errorf("a cancelled hold delivered %v", got)
		}
	})
}

// peerHolder is a peer whose service holds the send: it answers `deferred`, and
// answers the holds routes for the sessions it owns.
type peerHolder struct {
	stub.Driver
	mu        sync.Mutex
	cancelled []string
}

func (p *peerHolder) Send(context.Context, fleet.Request, fleet.SessionRef, string, driver.SendOptions) (fleet.DeliveryReceipt, error) {
	// A refusal that "clears by itself" on the peer is the peer's to hold: the
	// mark never crosses, so a refusal the relaying machine sees is a refusal.
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeDeferred, Reason: "on the peer", HoldID: "hold_peer"}, nil
}

func (p *peerHolder) Holds(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.HoldList, error) {
	return fleet.HoldList{Holds: []fleet.Hold{{HoldID: "hold_peer", Ref: ref, State: fleet.HoldOpen, Position: 1}}}, nil
}

func (p *peerHolder) CancelHold(_ context.Context, _ fleet.Request, ref fleet.SessionRef, id string) (fleet.Hold, error) {
	p.mu.Lock()
	p.cancelled = append(p.cancelled, id)
	p.mu.Unlock()
	return fleet.Hold{HoldID: id, Ref: ref, State: fleet.HoldCancelled}, nil
}

func TestDeferred_AcrossAPeerTheOwningMachineHolds(t *testing.T) {
	svc := New("entry")
	peer := &peerHolder{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterPeerDriver("peerbox", peer); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, AllowPeerRelay: true, Principals: []Principal{
		{Name: "agent", Token: "agent-token", Grants: []Grant{GrantSend, GrantRead, GrantRelay}},
	}}))
	t.Cleanup(srv.Close)

	r := receiptOf(t, postInputTo(t, srv, "peerbox", "agent-token", nil, map[string]any{"text": "over there"}))
	if r.Outcome != fleet.OutcomeDeferred || r.HoldID != "hold_peer" {
		t.Fatalf("receipt = %+v, want the peer's deferred receipt unchanged", r)
	}
	if svc.holds.openFor("s1") {
		t.Error("the relaying machine kept a hold of its own for a session it does not own")
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/machines/peerbox/sessions/s1/holds", nil)
	req.Header.Set("Authorization", "Bearer agent-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	mustOK(t, resp)
	var list fleet.HoldList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil || len(list.Holds) != 1 || list.Holds[0].HoldID != "hold_peer" {
		t.Fatalf("list = %+v (%v), want the peer's hold", list, err)
	}

	del, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v1/machines/peerbox/sessions/s1/holds/hold_peer", nil)
	del.Header.Set("Authorization", "Bearer agent-token")
	resp2, err := http.DefaultClient.Do(del)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	mustOK(t, resp2)
	if len(peer.cancelled) != 1 || peer.cancelled[0] != "hold_peer" {
		t.Fatalf("the cancel did not reach the peer: %v", peer.cancelled)
	}
}
