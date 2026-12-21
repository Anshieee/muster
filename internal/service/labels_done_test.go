package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #609: `done` is the one label the service gives a meaning to. It is
// cleared when the service accepts new input for a session — new input means
// new work — and left alone when the send accepted nothing.

// doneDriver is a labelDriver whose Send answers a fixed outcome, so the same
// fixture can drive both an accepted and a refused send.
type doneDriver struct {
	*labelDriver
	outcome        fleet.Outcome
	clearsByItself bool
}

func (d *doneDriver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	if d.outcome == "" {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
	}
	return fleet.DeliveryReceipt{Outcome: d.outcome, Reason: "fixture", ClearsByItself: d.clearsByItself}, nil
}

func doneServer(t *testing.T, d driver.Driver) (*Service, *httptest.Server) {
	t.Helper()
	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)
	return svc, srv
}

// sendInput posts one /input and returns the status and the decoded receipt.
func sendInput(t *testing.T, srv *httptest.Server, token, id string) (int, fleet.DeliveryReceipt, []byte) {
	t.Helper()
	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/test-machine/sessions/"+id+"/input", token,
		map[string]any{"text": "more work"}, nil)
	var r fleet.DeliveryReceipt
	if code == http.StatusOK {
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatalf("decoding receipt %s: %v", raw, err)
		}
	}
	return code, r, raw
}

func getLabels(t *testing.T, srv *httptest.Server, id string) map[string]string {
	t.Helper()
	code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/machines/test-machine/sessions/"+id, testToken, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get %s = %d %s", id, code, raw)
	}
	return decodeSession(t, raw).Labels
}

// Acceptance (Done-when): accepted input clears `done`, and no other label is
// touched.
func TestDone_AcceptedInputClearsIt(t *testing.T) {
	d := &doneDriver{labelDriver: newLabelDriver()} // Send answers `queued`
	srv := mustDoneServer(t, d)
	_, raw := create(t, srv, testToken, map[string]string{fleet.LabelDone: "wrap@2026-12-18T03:00:00Z", "issue": "609"})
	sess := decodeSession(t, raw)

	code, receipt, raw := sendInput(t, srv, testToken, sess.ID)
	if code != http.StatusOK {
		t.Fatalf("send = %d %s", code, raw)
	}
	if !receipt.Outcome.Accepted() {
		t.Fatalf("fixture receipt = %q, want an accepted outcome", receipt.Outcome)
	}

	got := getLabels(t, srv, sess.ID)
	if _, ok := got[fleet.LabelDone]; ok {
		t.Errorf("accepted input left done in place: %v", got)
	}
	if got["issue"] != "609" {
		t.Errorf("clearing done disturbed another label: %v", got)
	}
}

// Acceptance (Done-when): a refused send clears nothing.
func TestDone_RefusedSendLeavesIt(t *testing.T) {
	d := &doneDriver{labelDriver: newLabelDriver(), outcome: fleet.OutcomeRefused}
	srv := mustDoneServer(t, d)
	_, raw := create(t, srv, testToken, map[string]string{fleet.LabelDone: "wrap@2026-12-18T03:00:00Z"})
	sess := decodeSession(t, raw)

	code, receipt, raw := sendInput(t, srv, testToken, sess.ID)
	if code != http.StatusOK || receipt.Outcome != fleet.OutcomeRefused {
		t.Fatalf("refused send = %d %q %s", code, receipt.Outcome, raw)
	}
	if _, ok := getLabels(t, srv, sess.ID)[fleet.LabelDone]; !ok {
		t.Errorf("a refused send cleared done")
	}
}

// A held send is accepted input too (`deferred`): the label goes when the
// service takes the text, not only when it reaches the composer.
func TestDone_HeldInputClearsIt(t *testing.T) {
	d := &doneDriver{labelDriver: newLabelDriver(), outcome: fleet.OutcomeRefused, clearsByItself: true}
	srv := mustDoneServer(t, d)
	_, raw := create(t, srv, testToken, map[string]string{fleet.LabelDone: "wrap@2026-12-18T03:00:00Z"})
	sess := decodeSession(t, raw)

	code, receipt, raw := sendInput(t, srv, testToken, sess.ID)
	if code != http.StatusOK || receipt.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("held send = %d %q %s, want deferred", code, receipt.Outcome, raw)
	}
	if _, ok := getLabels(t, srv, sess.ID)[fleet.LabelDone]; ok {
		t.Errorf("a held send cleared done")
	}
}

// A send relayed to a peer is cleared by the machine that OWNS the session,
// never by the relay. The relaying service must leave its own store alone.
func TestDone_RelayedSendDoesNotClearHere(t *testing.T) {
	svc := New("test-machine")
	if err := svc.RegisterPeerDriver("peerbox", &queuedSendDriver{}); err != nil {
		t.Fatal(err)
	}
	// The owning machine's session, as the relay would have mirrored it.
	svc.labels.setIfAbsent("", "ps1", nil, map[string]string{fleet.LabelDone: "hub@2026-12-18T03:00:00Z"})
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true, AllowPeerRelay: true}))
	t.Cleanup(srv.Close)

	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/peerbox/sessions/ps1/input", testToken,
		map[string]any{"text": "more work"}, nil)
	if code != http.StatusOK {
		t.Fatalf("relayed send = %d %s", code, raw)
	}
	if _, ok := svc.labels.get("", "ps1", nil)[fleet.LabelDone]; !ok {
		t.Errorf("the relaying machine cleared a peer session's done label")
	}
}

// The clear is an event on the session's stream, like any other label change.
func TestDone_ClearIsAnnounced(t *testing.T) {
	d := &doneDriver{labelDriver: newLabelDriver()}
	svc, srv := doneServer(t, d)
	_, raw := create(t, srv, testToken, map[string]string{fleet.LabelDone: "verdict@2026-12-18T03:00:00Z"})
	sess := decodeSession(t, raw)
	sendInput(t, srv, testToken, sess.ID)

	svc.events.mu.Lock()
	var got []fleet.SessionLabelsPayload
	for _, ev := range svc.events.ring {
		if ev.Kind == fleet.EventSessionLabels && ev.Payload.(fleet.SessionLabelsPayload).Ref.ID == sess.ID {
			got = append(got, ev.Payload.(fleet.SessionLabelsPayload))
		}
	}
	svc.events.mu.Unlock()

	if len(got) != 2 {
		t.Fatalf("session.labels events = %d, want 2 (create + clear)", len(got))
	}
	if _, ok := got[1].Labels[fleet.LabelDone]; ok {
		t.Errorf("the clear event still carries done: %v", got[1].Labels)
	}
}

// A session with no `done` is left untouched: no write, no event.
func TestDone_NoLabelNoEvent(t *testing.T) {
	d := &doneDriver{labelDriver: newLabelDriver()}
	svc, srv := doneServer(t, d)
	_, raw := create(t, srv, testToken, map[string]string{"issue": "609"})
	sess := decodeSession(t, raw)

	before := eventCount(svc, fleet.EventSessionLabels)
	if code, _, raw := sendInput(t, srv, testToken, sess.ID); code != http.StatusOK {
		t.Fatalf("send = %d %s", code, raw)
	}
	if after := eventCount(svc, fleet.EventSessionLabels); after != before {
		t.Errorf("a session without done published %d extra session.labels event(s)", after-before)
	}
	if got := getLabels(t, srv, sess.ID); got["issue"] != "609" {
		t.Errorf("labels changed: %v", got)
	}
}

// The store's own clear: it deletes only the named key, reports whether it
// changed anything, and never invents a record.
func TestLabelStore_Clear(t *testing.T) {
	ls := newLabelStore()
	started := labelTestStart
	ls.setIfAbsent("tmux", "s1", &started, map[string]string{"issue": "1"})

	if labels, changed := ls.clear("tmux", "s1", &started, fleet.LabelDone); changed {
		t.Errorf("clearing an absent key reported a change: %v", labels)
	}
	if len(ls.recs) != 1 {
		t.Errorf("clearing an absent key changed the store: %d records", len(ls.recs))
	}

	if _, changed := ls.clear("tmux", "s1", &started, "issue"); !changed {
		t.Errorf("clearing the last key reported no change")
	}
	if len(ls.recs) != 0 {
		t.Errorf("a record emptied by clear was left behind: %d records", len(ls.recs))
	}
	if _, changed := ls.clear("tmux", "never", nil, fleet.LabelDone); changed {
		t.Errorf("clearing an unknown session reported a change")
	}
}

func mustDoneServer(t *testing.T, d driver.Driver) *httptest.Server {
	t.Helper()
	_, srv := doneServer(t, d)
	return srv
}

func eventCount(svc *Service, kind fleet.EventKind) int {
	svc.events.mu.Lock()
	defer svc.events.mu.Unlock()
	n := 0
	for _, ev := range svc.events.ring {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}
