package service

// muster #611 at the routes: what a create asked for is what every read says,
// until a confirmed switch replaces it.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// switchingDriver is labelDriver with switches: confirmed when confirm is set.
type switchingDriver struct {
	*labelDriver
	confirm bool
}

func (d *switchingDriver) Capabilities() fleet.DriverCapabilities {
	caps := d.labelDriver.Capabilities()
	caps.Switch = &fleet.SwitchSupport{
		Model:  &fleet.SwitchValues{Values: []string{"m2"}},
		Effort: &fleet.SwitchValues{Values: []string{"low"}},
	}
	return caps
}

func (d *switchingDriver) answer(id string) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	receipt := fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued, Reason: "fixture"}
	if d.confirm {
		receipt.SwitchedRun = d.sessions[id].StartedAt
	}
	return receipt, nil
}

func (d *switchingDriver) SwitchModel(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ string) (fleet.DeliveryReceipt, error) {
	return d.answer(ref.ID)
}

func (d *switchingDriver) SwitchEffort(_ context.Context, _ fleet.Request, ref fleet.SessionRef, _ string) (fleet.DeliveryReceipt, error) {
	return d.answer(ref.ID)
}

type modelRig struct {
	t   *testing.T
	dir string
	d   *switchingDriver
	svc *Service
	srv *httptest.Server
	id  string
}

// boot starts the service over the rig's state directory, again after the first
// time.
func (r *modelRig) boot() {
	r.t.Helper()
	r.bootWith(r.d)
}

// bootWith is boot with another driver in the rig's place.
func (r *modelRig) bootWith(d driver.Driver) {
	r.t.Helper()
	st, err := state.Open(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	r.svc, err = NewWithState("test-machine", st)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.svc.RegisterLocalDriver("fake", d); err != nil {
		r.t.Fatal(err)
	}
	r.srv = httptest.NewServer(NewMux(r.svc, tokenCfg()))
	r.t.Cleanup(r.srv.Close)
}

func newModelRig(t *testing.T) *modelRig {
	t.Helper()
	r := &modelRig{t: t, dir: t.TempDir(), d: &switchingDriver{labelDriver: newLabelDriver()}}
	r.boot()
	createSeq++
	code, raw := labelCall(t, http.MethodPost, r.srv.URL+"/v1/machines/test-machine/sessions", testToken,
		map[string]any{"cwd": "/work", "model": "m1", "effort": "high"},
		map[string]string{"Idempotency-Key": fmt.Sprintf("model-%d", createSeq)})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	made := decodeSession(t, raw)
	if made.Model != "m1" || made.Effort != "high" {
		t.Fatalf("create answered model %q effort %q", made.Model, made.Effort)
	}
	r.id = made.ID
	return r
}

// reads asserts the listing and the read by id of the session agree.
func (r *modelRig) reads(model, effort string) {
	r.t.Helper()
	_, items, raw := listLocal(r.t, r.srv, "")
	if len(items) != 1 || items[0].Model != model || items[0].Effort != effort {
		r.t.Fatalf("listing: %s, want model %q effort %q", raw, model, effort)
	}
	code, raw := labelCall(r.t, http.MethodGet, r.srv.URL+"/v1/machines/test-machine/sessions/"+r.id, testToken, nil, nil)
	var one fleet.Session
	if code != http.StatusOK || json.Unmarshal(raw, &one) != nil || one.Model != model || one.Effort != effort {
		r.t.Fatalf("read by id: %d %s, want model %q effort %q", code, raw, model, effort)
	}
}

func (r *modelRig) post(verb string, body map[string]any) {
	r.t.Helper()
	code, raw := labelCall(r.t, http.MethodPost, r.srv.URL+"/v1/machines/test-machine/sessions/"+r.id+"/"+verb, testToken, body, nil)
	if code >= 300 {
		r.t.Fatalf("%s: %d %s", verb, code, raw)
	}
}

func TestSessionModel_ASwitchReplacesIt(t *testing.T) {
	r := newModelRig(t)
	r.d.confirm = true
	r.reads("m1", "high")
	r.post("model", map[string]any{"model": "m2"})
	r.reads("m2", "high")
	r.post("effort", map[string]any{"effort": "low"})
	r.boot() // and over a restart
	r.reads("m2", "low")

	closeSession(t, r.srv, r.id)
	r.closedWith("m2", "low")

	// Closed with no listing between the switch and the close.
	r = newModelRig(t)
	r.d.confirm = true
	r.post("model", map[string]any{"model": "m2"})
	closeSession(t, r.srv, r.id)
	r.closedWith("m2", "high")
}

func (r *modelRig) closedWith(model, effort string) {
	r.t.Helper()
	col, raw := listClosed(r.t, r.srv, "")
	if items := col.Items(); len(items) != 1 || items[0].Model != model || items[0].Effort != effort {
		r.t.Fatalf("closed: %s, want model %q effort %q", raw, model, effort)
	}
}

func TestSessionModel_UnconfirmedSwitchIsNotStored(t *testing.T) {
	r := newModelRig(t)
	r.post("model", map[string]any{"model": "m2"})
	r.post("effort", map[string]any{"effort": "low"})
	r.reads("m1", "high")
}

func TestSessionModel_FollowsARename(t *testing.T) {
	r := newModelRig(t)
	r.reads("m1", "high")
	r.post("rename", map[string]any{"name": "renamed"})
	r.id = "renamed"
	r.reads("m1", "high")
}

// The observed model is what the runtime named, kept for a listing that named
// none, over a restart too. It is never what the create asked.
func TestSessionModel_ObservedIsNeverTheRequest(t *testing.T) {
	r := newModelRig(t)
	observed := func() string {
		t.Helper()
		_, items, raw := listLocal(t, r.srv, "")
		if len(items) != 1 || items[0].Model != "m1" {
			t.Fatalf("listing: %s", raw)
		}
		return items[0].ModelObserved
	}
	if got := observed(); got != "" {
		t.Fatalf("observed %q before any answer", got)
	}
	r.d.observe(r.id, "vendor/ran")
	if got := observed(); got != "vendor/ran" {
		t.Fatalf("observed %q, want what the runtime named", got)
	}
	r.d.observe(r.id, "")
	r.boot()
	if got := observed(); got != "vendor/ran" {
		t.Fatalf("observed %q after a restart, want the last one seen", got)
	}
	closeSession(t, r.srv, r.id)
	col, raw := listClosed(t, r.srv, "")
	if items := col.Items(); len(items) != 1 || items[0].ModelObserved != "vendor/ran" || items[0].Model != "m1" {
		t.Fatalf("closed: %s", raw)
	}
}

// observe makes the runtime name a model for a session, or none.
func (d *switchingDriver) observe(id, model string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.sessions[id]
	s.ModelObserved = model
	d.sessions[id] = s
}

// A revive answers before any listing has seen the session again.
func TestSessionModel_SurvivesARevive(t *testing.T) {
	svc := New("testbox")
	d := newReviveDriver()
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true}))
	t.Cleanup(srv.Close)

	started := time.Date(2026, 11, 21, 1, 2, 3, 0, time.UTC)
	at := svc.history.now()
	row := fleet.Session{SessionRef: fleet.SessionRef{ID: "s1", Name: "s1"}, StartedAt: &started}
	svc.history.created("fake", row, createdFacts{launch: asked("m1", "high"), at: at})
	svc.history.observe("fake", nil, true, svc.history.now().Add(time.Millisecond), nil)
	if len(svc.history.closed) != 1 {
		t.Fatalf("closed = %+v, want the session recorded as gone", svc.history.closed)
	}
	time.Sleep(2 * time.Millisecond)

	code, body := reviveRequest(t, srv, testToken, "testbox", `{"env":{"MODEL_KEY":"v1"}}`)
	var got fleet.Session
	if code != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil || got.Model != "m1" || got.Effort != "high" {
		t.Fatalf("revive → %d %s, want model m1 and effort high", code, body)
	}
}
