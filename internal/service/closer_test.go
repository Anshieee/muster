package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #694: the closer closes a session that is `done`, or past its
// `idle-close` lease, unless a veto holds at close time.

// closerDriver is a labelDriver whose State is scripted per session and whose
// reads are counted, so a test can say what the closer asked and what it did not.
type closerDriver struct {
	*labelDriver
	cm     sync.Mutex
	states map[string]fleet.SessionState
	closed []string

	lists      atomic.Int64
	stateReads atomic.Int64

	// stateReason is the pass reason the latest state read arrived with (#730).
	stateReason driver.PassReason
}

func newCloserDriver() *closerDriver {
	return &closerDriver{labelDriver: newLabelDriver(), states: map[string]fleet.SessionState{}}
}

func (d *closerDriver) List(ctx context.Context, req fleet.Request, f driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.lists.Add(1)
	return d.labelDriver.List(ctx, req, f)
}

func (d *closerDriver) State(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	d.stateReads.Add(1)
	d.cm.Lock()
	d.stateReason = driver.PassReasonOf(ctx, driver.PassState)
	st, ok := d.states[ref.ID]
	d.cm.Unlock()
	if ok {
		return st, nil
	}
	return d.labelDriver.State(ctx, req, ref)
}

func (d *closerDriver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (d *closerDriver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	d.cm.Lock()
	d.closed = append(d.closed, ref.ID)
	d.cm.Unlock()
	return d.labelDriver.Close(ctx, req, ref)
}

func (d *closerDriver) set(id string, st fleet.SessionState) {
	d.cm.Lock()
	d.states[id] = st
	d.cm.Unlock()
}

func (d *closerDriver) closedIDs() []string {
	d.cm.Lock()
	defer d.cm.Unlock()
	return append([]string(nil), d.closed...)
}

// idleAt is a quiet, ordinary session whose last turn ended at t.
func idleAt(t time.Time) fleet.SessionState {
	st := fleet.ObservedState(fleet.StatusIdle, "fixture", nil)
	st.Usage = &fleet.Usage{LastTurn: &fleet.TurnUsage{At: t}}
	return st
}

type closerRig struct {
	t   *testing.T
	svc *Service
	drv *closerDriver
	srv *httptest.Server
	mu  sync.Mutex
	now time.Time
}

func newCloserRig(t *testing.T, mode CloserMode) *closerRig {
	t.Helper()
	return newCloserRigLoop(t, mode, true)
}

// newCloserRigLoop makes a rig; manual means the test runs every pass itself.
func newCloserRigLoop(t *testing.T, mode CloserMode, manual bool) *closerRig {
	t.Helper()
	drv := newCloserDriver()
	svc, srv := doneServer(t, drv)
	r := &closerRig{t: t, svc: svc, drv: drv, srv: srv, now: time.Now()}
	svc.closer.mu.Lock()
	svc.closer.manual = manual
	svc.closer.mu.Unlock()
	svc.SetCloser(CloserConfig{Mode: mode, DoneIdle: 5 * time.Minute, Tick: 10 * time.Millisecond})
	svc.closer.mu.Lock()
	svc.closer.now = func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.now }
	svc.closer.mu.Unlock()
	t.Cleanup(func() { svc.stopCloser() })
	return r
}

func (r *closerRig) at(t time.Time) {
	r.mu.Lock()
	r.now = t
	r.mu.Unlock()
}

// session creates one labelled session and returns its id.
func (r *closerRig) session(labels map[string]string) string {
	r.t.Helper()
	code, raw := create(r.t, r.srv, testToken, labels)
	if code != http.StatusCreated {
		r.t.Fatalf("create = %d %s", code, raw)
	}
	return decodeSession(r.t, raw).ID
}

// pass runs one pass the way the loop does, without waiting on its timer.
func (r *closerRig) pass() int { return r.svc.closerPass(context.Background()) }

func doneLabel(at time.Time) string { return "wrap@" + at.UTC().Format(time.RFC3339) }

func TestCloser_DoneAndQuietIsClosedWithReason(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
	r.drv.set(id, idleAt(t0))

	r.at(t0.Add(4*time.Minute + 59*time.Second))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed before doneIdle: %v", got)
	}

	r.at(t0.Add(5 * time.Minute))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 1 || got[0] != id {
		t.Fatalf("closed = %v, want [%s]", got, id)
	}
	r.drv.cm.Lock()
	reason := r.drv.stateReason
	r.drv.cm.Unlock()
	if reason != driver.PassCloser { // #730
		t.Errorf("the closer's state read arrived as %q, want closer", reason)
	}

	// The frame the driver publishes for it carries why, and who.
	ev := r.svc.annotateClosed(fleet.Event{Machine: "test-machine", Kind: fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{Machine: "test-machine", ID: id}}})
	p := ev.Payload.(fleet.SessionStatePayload)
	if p.Reason != CloseReasonDone || p.Principal != "muster" {
		t.Errorf("session.closed carries reason=%q principal=%q, want done / muster", p.Reason, p.Principal)
	}
	// And a close nobody wrote a reason for carries none.
	ev = r.svc.annotateClosed(fleet.Event{Machine: "test-machine", Kind: fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: "other"}}})
	if p := ev.Payload.(fleet.SessionStatePayload); p.Reason != "" || p.Principal != "" {
		t.Errorf("an unrelated close got reason=%q principal=%q", p.Reason, p.Principal)
	}
	if rep := r.svc.closerReport(); rep == nil || rep.Closed != 1 {
		t.Errorf("health closer block = %+v, want closed=1", rep)
	}
}

func TestCloser_IdleLeaseIsClosedWithReason(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelIdleClose: "60"})
	r.drv.set(id, idleAt(t0))

	r.at(t0.Add(59 * time.Minute))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed before the lease ran out: %v", got)
	}
	r.at(t0.Add(60 * time.Minute))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 1 {
		t.Fatalf("closed = %v, want the leased session", got)
	}
	ev := r.svc.annotateClosed(fleet.Event{Kind: fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: id}}})
	if p := ev.Payload.(fleet.SessionStatePayload); p.Reason != CloseReasonIdleLease {
		t.Errorf("reason = %q, want idle-lease", p.Reason)
	}
}

// A lease given later, through the labels route, is the same lease.
func TestCloser_LeaseGivenThroughLabelsRoute(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(nil)
	r.drv.set(id, idleAt(t0))
	code, raw := labelCall(t, http.MethodPost, r.srv.URL+"/v1/machines/test-machine/sessions/"+id+"/labels", testToken,
		map[string]any{"labels": map[string]any{fleet.LabelIdleClose: "10"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("labels = %d %s", code, raw)
	}
	r.at(t0.Add(10 * time.Minute))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 1 {
		t.Fatalf("closed = %v, want the session leased through the labels route", got)
	}
}

func TestCloser_Vetoes(t *testing.T) {
	cases := []struct {
		name  string
		setup func(r *closerRig, id string, t0 time.Time) fleet.SessionState
	}{
		{"keep label", func(r *closerRig, id string, t0 time.Time) fleet.SessionState {
			r.svc.labels.merge("", id, nil, map[string]*string{fleet.LabelKeep: strp("1")})
			return idleAt(t0)
		}},
		{"deferred input held by the service", func(r *closerRig, id string, t0 time.Time) fleet.SessionState {
			r.svc.holds.add(holdRecord{ID: "hold_1", Session: id, Text: "later", CreatedAt: t0, ExpiresAt: t0.Add(time.Hour)}, t0)
			return idleAt(t0)
		}},
		{"pending prompt", func(r *closerRig, id string, t0 time.Time) fleet.SessionState {
			st := idleAt(t0)
			st.Status = fleet.StatusWaitingInput
			st.WaitingOn = fleet.WaitingPrompt
			st.Prompt = &fleet.SessionPrompt{}
			return st
		}},
		{"unsent text in the composer", func(r *closerRig, id string, t0 time.Time) fleet.SessionState {
			st := idleAt(t0)
			st.Status = fleet.StatusWaitingInput
			st.WaitingOn = fleet.WaitingUnsentInput
			return st
		}},
		{"a turn is running", func(r *closerRig, id string, t0 time.Time) fleet.SessionState {
			st := idleAt(t0)
			st.Status = fleet.StatusWorking
			return st
		}},
		{"a person typing directly after done", func(r *closerRig, id string, t0 time.Time) fleet.SessionState {
			return idleAt(t0.Add(16 * time.Minute))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newCloserRig(t, CloserOn)
			t0 := r.now
			id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
			r.drv.set(id, c.setup(r, id, t0))
			r.at(t0.Add(16*time.Minute + 5*time.Minute))
			r.pass()
			if got := r.drv.closedIDs(); len(got) != 0 {
				t.Fatalf("closed despite the veto: %v", got)
			}
		})
	}

	// Control: the same fixture without a veto closes, so the cases above prove
	// the veto and not a fixture that never could close.
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
	r.drv.set(id, idleAt(t0.Add(16*time.Minute)))
	r.at(t0.Add(16*time.Minute + 5*time.Minute))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("control closed a direct-typing session")
	}
	r2 := newCloserRig(t, CloserOn)
	t1 := r2.now
	id2 := r2.session(map[string]string{fleet.LabelDone: doneLabel(t1)})
	r2.drv.set(id2, idleAt(t1))
	r2.at(t1.Add(5 * time.Minute))
	r2.pass()
	if got := r2.drv.closedIDs(); len(got) != 1 {
		t.Fatalf("control did not close: %v", got)
	}
}

func strp(s string) *string { return &s }

// A veto is checked at close time: a `keep` that arrives after the session was
// already due still stops it.
func TestCloser_KeepArrivingAtCloseTimeWins(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
	r.drv.set(id, idleAt(t0))
	r.at(t0.Add(time.Hour))
	cands := r.svc.closerCandidates(5 * time.Minute)
	if len(cands) != 1 {
		t.Fatalf("candidates = %d", len(cands))
	}
	r.svc.labels.merge("", id, nil, map[string]*string{fleet.LabelKeep: strp("1")})
	r.svc.closerClose(context.Background(), cands[0])
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed a session kept after the pass began: %v", got)
	}
}

// New input clears `done` and restarts the quiet clock.
func TestCloser_InputClearsDoneAndResetsTheClock(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
	r.drv.set(id, idleAt(t0))
	code, receipt, raw := sendInput(t, r.srv, testToken, id)
	if code != http.StatusOK || !receipt.Outcome.Accepted() {
		t.Fatalf("send = %d %s", code, raw)
	}
	if _, ok := getLabels(t, r.srv, id)[fleet.LabelDone]; ok {
		t.Fatalf("input left done in place")
	}
	r.at(t0.Add(time.Hour))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed after new input cleared done: %v", got)
	}

	// A lease is not a label input clears, but input restarts its clock.
	r2 := newCloserRig(t, CloserOn)
	u0 := r2.now
	lid := r2.session(map[string]string{fleet.LabelIdleClose: "30"})
	r2.drv.set(lid, idleAt(u0))
	r2.at(u0.Add(25 * time.Minute))
	if code, _, raw := sendInput(t, r2.srv, testToken, lid); code != http.StatusOK {
		t.Fatalf("send = %d %s", code, raw)
	}
	// The input starts a turn that ends at once and is reported (rule 2 of
	// quietStart: a known turn end not earlier than the input starts the clock).
	r2.drv.set(lid, idleAt(u0.Add(25*time.Minute)))
	r2.at(u0.Add(30 * time.Minute)) // the lease would have run out, without the input
	r2.pass()
	if got := r2.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("the input did not restart the lease clock: %v", got)
	}
	r2.at(u0.Add(55 * time.Minute))
	r2.pass()
	if got := r2.drv.closedIDs(); len(got) != 1 {
		t.Fatalf("closed = %v, want the lease to run out 30m after the input", got)
	}
}

func TestCloser_DryRunReportsAndClosesNothing(t *testing.T) {
	r := newCloserRig(t, CloserDryRun)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
	r.drv.set(id, idleAt(t0))
	r.at(t0.Add(time.Hour))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("dry run closed %v", got)
	}
	rep := r.svc.closerReport()
	if rep == nil || rep.Mode != CloserDryRun || len(rep.WouldClose) != 1 ||
		rep.WouldClose[0].Session != id || rep.WouldClose[0].Reason != CloseReasonDone {
		t.Fatalf("report = %+v, want the one candidate", rep)
	}
	code, raw := labelCall(t, http.MethodGet, r.srv.URL+"/v1/health", testToken, nil, nil)
	if code != http.StatusOK || !containsAll(string(raw), `"closer"`, `"dry-run"`, id) {
		t.Errorf("health = %d %s, want the closer block with the candidate", code, raw)
	}
}

func TestCloser_OffNeverCloses(t *testing.T) {
	r := newCloserRig(t, CloserOff)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0), fleet.LabelIdleClose: "1"})
	r.drv.set(id, idleAt(t0))
	r.at(t0.Add(24 * time.Hour))
	r.svc.kickCloser()
	time.Sleep(50 * time.Millisecond)
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closer off, closed %v", got)
	}
	r.svc.closer.mu.Lock()
	running := r.svc.closer.running
	r.svc.closer.mu.Unlock()
	if running {
		t.Error("the loop runs with the closer off")
	}
	if rep := r.svc.closerReport(); rep != nil {
		t.Errorf("health reports a closer that is off: %+v", rep)
	}
}

// Without either label nothing changes, however long a session is quiet.
func TestCloser_UnlabelledSessionIsNeverTouched(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{"issue": "694"})
	r.drv.set(id, idleAt(t0))
	r.at(t0.Add(72 * time.Hour))
	if n := r.pass(); n != 0 {
		t.Errorf("followed %d sessions with no closer label", n)
	}
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed an unlabelled session: %v", got)
	}
}

// The cost does not grow with the fleet: 200 sessions, one of them due, cost one
// single-session read and no listing at all.
func TestCloser_CostIsFlatAcrossTwoHundredSessions(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	var due string
	for i := 0; i < 200; i++ {
		labels := map[string]string{"n": fmt.Sprint(i)}
		if i == 123 {
			labels[fleet.LabelDone] = doneLabel(t0)
		}
		id := r.session(labels)
		if i == 123 {
			due = id
			r.drv.set(id, idleAt(t0))
		}
	}
	r.at(t0.Add(10 * time.Minute))
	lists, reads := r.drv.lists.Load(), r.drv.stateReads.Load()
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 1 || got[0] != due {
		t.Fatalf("closed = %v, want [%s]", got, due)
	}
	if d := r.drv.lists.Load() - lists; d != 0 {
		t.Errorf("the closer listed the fleet %d time(s)", d)
	}
	if d := r.drv.stateReads.Load() - reads; d > 2 {
		t.Errorf("the closer read %d session states for one due session", d)
	}
}

// The loop runs only while a session carries a label it reads, and ends after.
func TestCloser_LoopStartsOnLabelAndEndsWhenNothingIsLeft(t *testing.T) {
	r := newCloserRigLoop(t, CloserOn, false)
	t0 := r.now
	// Every default state is already old, so the first pass the label starts
	// finds the session due.
	r.at(t0.Add(10 * time.Minute))
	old := idleAt(t0.Add(-time.Hour))
	for i := 1; i <= 3; i++ {
		r.drv.set(fmt.Sprintf("s%d", i), old)
	}
	r.session(map[string]string{fleet.LabelDone: doneLabel(t0.Add(-time.Hour))})

	deadline := time.Now().Add(5 * time.Second)
	for len(r.drv.closedIDs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the loop never closed the due session")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for {
		r.svc.closer.mu.Lock()
		running := r.svc.closer.running
		r.svc.closer.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the loop kept running with nothing to follow")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A state frame on the event plane moves the quiet clock without a read.
func TestCloser_ObservedTurnEndMovesTheClock(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelIdleClose: "10"})
	r.drv.set(id, idleAt(t0))
	r.at(t0.Add(9 * time.Minute))
	r.pass() // reads the session once and learns the turn end; not yet due
	r.svc.closerObserve(fleet.Event{Machine: "test-machine", Kind: fleet.EventSessionState,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: id}, State: idleAt(t0.Add(9 * time.Minute))}})
	r.at(t0.Add(10 * time.Minute))
	reads := r.drv.stateReads.Load()
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed although a turn ended a minute ago: %v", got)
	}
	if d := r.drv.stateReads.Load() - reads; d != 0 {
		t.Errorf("read the driver %d time(s) for a session the feed said is not due", d)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Missing turn data is not quiet (grade round 1, finding 1). After a restart the
// activity memory is empty and a runtime may not have read a large record yet, so
// a state with no usage block says nothing about when the last turn ended.
func TestCloser_MissingTurnDataIsNotQuiet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels func(t0 time.Time) map[string]string
		idle   time.Duration
		reason string
	}{
		{"done", func(t0 time.Time) map[string]string { return map[string]string{fleet.LabelDone: doneLabel(t0)} },
			5 * time.Minute, CloseReasonDone},
		{"lease", func(t0 time.Time) map[string]string { return map[string]string{fleet.LabelIdleClose: "60"} },
			60 * time.Minute, CloseReasonIdleLease},
	} {
		t.Run(tc.name+"/first pass closes nothing, a full quiet period later it closes", func(t *testing.T) {
			r := newCloserRig(t, CloserOn)
			t0 := r.now
			r.session(tc.labels(t0)) // the driver's state carries no usage at all
			restart := t0.Add(5 * time.Hour)
			r.at(restart) // "the service just restarted": nothing followed yet, label hours old
			r.pass()
			if got := r.drv.closedIDs(); len(got) != 0 {
				t.Fatalf("closed on the first pass with no turn data: %v", got)
			}
			r.at(restart.Add(tc.idle - time.Second))
			r.pass()
			if got := r.drv.closedIDs(); len(got) != 0 {
				t.Fatalf("closed before a full quiet period since first followed: %v", got)
			}
			// (c) the figures never arrive: still closed after the full period.
			r.at(restart.Add(tc.idle))
			r.pass()
			if got := r.drv.closedIDs(); len(got) != 1 {
				t.Fatalf("closed = %v, want the session closed after a full quiet period", got)
			}
			ev := r.svc.annotateClosed(fleet.Event{Kind: fleet.EventSessionClosed,
				Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: "s1"}}})
			if p := ev.Payload.(fleet.SessionStatePayload); p.Reason != tc.reason {
				t.Errorf("reason = %q, want %q", p.Reason, tc.reason)
			}
		})
	}

	// (b) the figures arrive after the first pass with a recent turn: that turn's
	// end sets the clock, not the moment the session was first followed.
	t.Run("lease: a turn that arrives later sets the clock", func(t *testing.T) {
		r := newCloserRig(t, CloserOn)
		t0 := r.now
		id := r.session(map[string]string{fleet.LabelIdleClose: "60"})
		restart := t0.Add(5 * time.Hour)
		r.at(restart)
		r.pass() // first followed here; no usage yet
		r.drv.set(id, idleAt(restart.Add(30*time.Minute)))
		r.at(restart.Add(60 * time.Minute)) // a clock from first-seen alone would close here
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 0 {
			t.Fatalf("closed %v although a turn ended 30 minutes before", got)
		}
		r.at(restart.Add(90 * time.Minute))
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 1 {
			t.Fatalf("closed = %v, want the lease to run out 60m after that turn", got)
		}
	})

	t.Run("done: a turn that arrives later brings the direct-typing veto", func(t *testing.T) {
		r := newCloserRig(t, CloserOn)
		t0 := r.now
		id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
		restart := t0.Add(5 * time.Hour)
		r.at(restart)
		r.pass()
		r.drv.set(id, idleAt(restart.Add(-time.Minute))) // a turn long after done+15m
		r.at(restart.Add(30 * time.Minute))
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 0 {
			t.Fatalf("closed %v although someone typed after the done time", got)
		}
	})
}

// `done` does not hide the lease (grade round 1, finding 2): the direct-typing
// veto is about `done`, so a session it stops is judged by its lease.
func TestCloser_DoneVetoedByTypingFallsBackToTheLease(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0), fleet.LabelIdleClose: "60"})
	typed := t0.Add(16 * time.Minute) // after done + 15m: someone typing into it
	r.drv.set(id, idleAt(typed))

	r.at(typed.Add(10 * time.Minute)) // done is vetoed, and the lease is not up
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed %v before the lease ran out", got)
	}
	r.at(typed.Add(10 * time.Hour)) // long past the lease; `done` alone would hold for ever
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 1 {
		t.Fatalf("closed = %v, want the lease to close it", got)
	}
	ev := r.svc.annotateClosed(fleet.Event{Kind: fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: id}}})
	if p := ev.Payload.(fleet.SessionStatePayload); p.Reason != CloseReasonIdleLease {
		t.Errorf("reason = %q, want idle-lease", p.Reason)
	}
}

// The lease inherits every other veto: `done` being stopped by typing does not
// make the session closable while it is held or asking.
func TestCloser_LeaseFallbackKeepsTheOtherVetoes(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0), fleet.LabelIdleClose: "60"})
	typed := t0.Add(16 * time.Minute)
	r.drv.set(id, idleAt(typed))
	r.svc.holds.add(holdRecord{ID: "hold_1", Session: id, Text: "later", CreatedAt: t0, ExpiresAt: t0.Add(24 * time.Hour)}, t0)
	r.at(typed.Add(10 * time.Hour))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed %v despite held input", got)
	}
}

func workingState() fleet.SessionState {
	return fleet.ObservedState(fleet.StatusWorking, "fixture", nil)
}

func quietState() fleet.SessionState { return fleet.ObservedState(fleet.StatusIdle, "fixture", nil) }

func (r *closerRig) saw(id string, st fleet.SessionState) {
	r.svc.closerObserve(fleet.Event{Machine: "test-machine", Kind: fleet.EventSessionState,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: id}, State: st}})
}

// grade round 2: input at 0:00, a 59-minute turn, a pass at 1:00, and no turn end
// readable. The turn's length is not quiet.
func TestCloser_InputThenLongTurnWithUnreadableTurnEnd(t *testing.T) {
	t.Run("lease", func(t *testing.T) {
		r := newCloserRig(t, CloserOn)
		t0 := r.now
		id := r.session(map[string]string{fleet.LabelIdleClose: "60"})
		if code, _, raw := sendInput(t, r.srv, testToken, id); code != http.StatusOK {
			t.Fatalf("send = %d %s", code, raw)
		}
		// The state carries no usage block at all: no turn end is readable.
		r.at(t0.Add(60 * time.Minute))
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 0 {
			t.Fatalf("closed %v a minute after a 59-minute turn ended", got)
		}
		r.at(t0.Add(119 * time.Minute))
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 0 {
			t.Fatalf("closed %v before a full quiet period", got)
		}
		r.at(t0.Add(120 * time.Minute))
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 1 {
			t.Fatalf("closed = %v, want closed one full quiet period after the session was seen quiet", got)
		}
		ev := r.svc.annotateClosed(fleet.Event{Kind: fleet.EventSessionClosed,
			Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: id}}})
		if p := ev.Payload.(fleet.SessionStatePayload); p.Reason != CloseReasonIdleLease {
			t.Errorf("reason = %q, want idle-lease", p.Reason)
		}
	})
	t.Run("done", func(t *testing.T) {
		r := newCloserRig(t, CloserOn)
		t0 := r.now
		id := r.session(nil)
		if code, _, raw := sendInput(t, r.srv, testToken, id); code != http.StatusOK {
			t.Fatalf("send = %d %s", code, raw)
		}
		code, raw := labelCall(t, http.MethodPost, r.srv.URL+"/v1/machines/test-machine/sessions/"+id+"/labels", testToken,
			map[string]any{"labels": map[string]any{fleet.LabelDone: doneLabel(t0.Add(59 * time.Minute))}}, nil)
		if code != http.StatusOK {
			t.Fatalf("labels = %d %s", code, raw)
		}
		r.at(t0.Add(60 * time.Minute))
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 0 {
			t.Fatalf("closed %v a minute after done was set", got)
		}
		r.at(t0.Add(65 * time.Minute))
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 1 {
			t.Fatalf("closed = %v, want closed after one full doneIdle", got)
		}
		ev := r.svc.annotateClosed(fleet.Event{Kind: fleet.EventSessionClosed,
			Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: id}}})
		if p := ev.Payload.(fleet.SessionStatePayload); p.Reason != CloseReasonDone {
			t.Errorf("reason = %q, want done", p.Reason)
		}
	})
}

// An old known turn end, then work the service saw that came from no accepted
// input, and no newer turn end.
func TestCloser_WorkSeenAfterAnOldTurnEnd(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelIdleClose: "60"})
	r.drv.set(id, idleAt(t0)) // the only turn end ever readable
	r.at(t0.Add(10 * time.Minute))
	r.pass() // followed, read once
	r.at(t0.Add(20 * time.Minute))
	r.saw(id, workingState()) // typed into directly: no accepted input
	r.at(t0.Add(40 * time.Minute))
	r.saw(id, quietState())
	r.at(t0.Add(61 * time.Minute)) // 60m after the old turn end
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed %v by the old turn end although work was seen since", got)
	}
	r.at(t0.Add(99 * time.Minute))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed %v before a full quiet period after the work", got)
	}
	r.at(t0.Add(100 * time.Minute))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 1 {
		t.Fatalf("closed = %v, want closed 60m after the session was seen quiet", got)
	}
}

// done, then work seen 20 minutes later with no readable turn end: someone is
// typing. `done` holds; a lease still closes.
func TestCloser_WorkSeenAfterDoneIsDirectTyping(t *testing.T) {
	for _, withLease := range []bool{false, true} {
		name := "done only"
		labels := func(t0 time.Time) map[string]string { return map[string]string{fleet.LabelDone: doneLabel(t0)} }
		if withLease {
			name = "done and lease"
			labels = func(t0 time.Time) map[string]string {
				return map[string]string{fleet.LabelDone: doneLabel(t0), fleet.LabelIdleClose: "60"}
			}
		}
		t.Run(name, func(t *testing.T) {
			r := newCloserRig(t, CloserOn)
			t0 := r.now
			id := r.session(labels(t0))
			r.pass() // followed; no usage readable
			r.at(t0.Add(20 * time.Minute))
			r.saw(id, workingState())
			r.at(t0.Add(25 * time.Minute))
			r.saw(id, quietState())
			if !withLease {
				r.at(t0.Add(10 * time.Hour))
				r.pass()
				if got := r.drv.closedIDs(); len(got) != 0 {
					t.Fatalf("done alone closed %v although work was seen after done + 15m", got)
				}
				return
			}
			r.at(t0.Add(84 * time.Minute)) // done is vetoed; the lease runs 60m from the first quiet reading
			r.pass()
			if got := r.drv.closedIDs(); len(got) != 0 {
				t.Fatalf("closed %v before the lease ran out", got)
			}
			r.at(t0.Add(85 * time.Minute))
			r.pass()
			if got := r.drv.closedIDs(); len(got) != 1 {
				t.Fatalf("closed = %v, want the lease to close it", got)
			}
			ev := r.svc.annotateClosed(fleet.Event{Kind: fleet.EventSessionClosed,
				Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: id}}})
			if p := ev.Payload.(fleet.SessionStatePayload); p.Reason != CloseReasonIdleLease {
				t.Errorf("reason = %q, want idle-lease", p.Reason)
			}
		})
	}
}

// A session that reports its turn end closes when it always did: at the turn end
// plus the quiet period, with or without a restart (fresh memory) in between.
func TestCloser_ReportedTurnEndKeepsItsTimingAcrossARestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "no restart"
		if restart {
			name = "restart"
		}
		t.Run(name, func(t *testing.T) {
			r := newCloserRig(t, CloserOn)
			t0 := r.now
			id := r.session(map[string]string{fleet.LabelIdleClose: "60"})
			r.drv.set(id, idleAt(t0))
			if !restart {
				r.at(t0.Add(time.Minute))
				r.pass()
			}
			r.at(t0.Add(59*time.Minute + 59*time.Second))
			if restart {
				r.svc.closer.mu.Lock()
				r.svc.closer.act = map[string]*activity{}
				r.svc.closer.mu.Unlock()
			}
			r.pass()
			if got := r.drv.closedIDs(); len(got) != 0 {
				t.Fatalf("closed %v early", got)
			}
			r.at(t0.Add(60 * time.Minute))
			r.pass()
			if got := r.drv.closedIDs(); len(got) != 1 {
				t.Fatalf("closed = %v, want closed at the turn end + 60m", got)
			}
		})
	}
}

// `unknown` is neither working nor quiet: the clock starts when the session is
// first read as not working, however long it read unknown.
func TestCloser_UnknownNeverStartsTheClock(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelIdleClose: "10"})
	r.drv.set(id, fleet.ObservedState(fleet.StatusUnknown, "fixture", nil))
	r.pass()
	r.at(t0.Add(30 * time.Minute))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed %v while the session read unknown", got)
	}
	r.drv.set(id, quietState())
	r.at(t0.Add(31 * time.Minute))
	r.pass() // first reading as not working: the clock starts here
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed %v on the reading that first showed it quiet", got)
	}
	r.at(t0.Add(40 * time.Minute))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed %v before a full quiet period since idle", got)
	}
	r.at(t0.Add(41 * time.Minute))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 1 {
		t.Fatalf("closed = %v, want closed 10m after the first quiet reading", got)
	}
}

// muster #705: with no client on the event lane a turn typed straight into the
// terminal is invisible to the feed. The closer takes its own reading of a
// session whose turn end it cannot read on every pass, so the turn is caught and
// the session stays open a full quiet period after it was last seen working.
// The old code read only when due, missed the whole turn, and closed at +61m.
func TestCloser_DirectTypedTurnSeenWithoutAListener(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelIdleClose: "60"})
	// The driver's default state carries no usage: no turn end is readable, and
	// nothing is published to the event plane.

	// One pass a minute. A turn runs from +10m to +58m, typed straight into the
	// terminal; the service accepts no input for it and sees no event.
	for m := 0; m <= 118; m++ {
		r.at(t0.Add(time.Duration(m) * time.Minute))
		if m >= 10 && m <= 58 {
			r.drv.set(id, workingState())
		} else if m >= 59 {
			r.drv.set(id, quietState())
		}
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 0 {
			t.Fatalf("closed at +%dm: %v", m, got)
		}
	}
	// The turn was last seen working at +58m, so one full quiet period later is
	// +118m and the pass at +119m closes.
	r.at(t0.Add(119 * time.Minute))
	r.drv.set(id, quietState())
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 1 {
		t.Fatalf("closed = %v, want closed one full quiet period after the turn", got)
	}
	ev := r.svc.annotateClosed(fleet.Event{Kind: fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: id}}})
	if p := ev.Payload.(fleet.SessionStatePayload); p.Reason != CloseReasonIdleLease {
		t.Errorf("reason = %q, want idle-lease", p.Reason)
	}
}

// muster #705, `done`: a turn typed straight into the terminal with nobody on
// the event lane is still seen. The done window is a full hour here, so the old
// code's single reading a minute apart never saw the turn: it closed at +61m
// with the work unseen. With the closer's own reading every pass the work is
// seen more than 15 minutes after `done`, and the direct-typing veto holds.
func TestCloser_DirectTypingVetoWithoutAListener(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	// The done window is an hour, and the closer's coarse timer a real minute,
	// so a pass a minute is what the loop would do.
	r.svc.SetCloser(CloserConfig{Mode: CloserOn, DoneIdle: 60 * time.Minute, Tick: time.Minute})
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
	// No usage readable: the turn end cannot be read, and no client is listening.

	// One pass a minute. A turn runs from +10m to +58m, typed straight into the
	// terminal. Its work is seen more than 15 minutes after `done`, so `done`
	// must not close it.
	for m := 0; m <= 120; m++ {
		r.at(t0.Add(time.Duration(m) * time.Minute))
		if m >= 10 && m <= 58 {
			r.drv.set(id, workingState())
		} else if m >= 59 {
			r.drv.set(id, quietState())
		}
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 0 {
			t.Fatalf("closed at +%dm although work was seen after done + 15m: %v", m, got)
		}
	}
	r.at(t0.Add(10 * time.Hour))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed %v although someone typed after the done time", got)
	}
}

// muster #705 rework, table row 1: no turn end is ever readable and nobody is
// listening, and the person types straight into the terminal — unsent text from
// +50m, submitted at +90m. The old code backed the session off after the first
// veto, so it never saw the work; it closed at +96m. The closer now reads an
// unreadable session on every pass and does not back it off, so it sees the turn
// and stays open a full quiet period after the first quiet reading that follows it.
func TestCloser_UnsentThenSubmittedTurnWithoutAListener(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelIdleClose: "60"})
	// The driver's state never carries usage, and no event is ever published.
	for d := time.Duration(0); d < 155*time.Minute; d += 30 * time.Second {
		r.at(t0.Add(d))
		st := quietState()
		if d >= 50*time.Minute && d < 90*time.Minute {
			st.WaitingOn = fleet.WaitingUnsentInput
		}
		if d >= 90*time.Minute && d <= 95*time.Minute {
			st = workingState()
		}
		r.drv.set(id, st)
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 0 {
			t.Fatalf("closed at +%v: %v", d, got)
		}
	}
	// The turn was last seen working at +95m, so the first quiet reading after it
	// is +95m30s and one full quiet period later is +155m30s.
	r.at(t0.Add(155*time.Minute + 29*time.Second))
	r.drv.set(id, quietState())
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed before a full quiet period after the turn: %v", got)
	}
	r.at(t0.Add(155*time.Minute + 30*time.Second))
	r.drv.set(id, quietState())
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 1 {
		t.Fatalf("closed = %v, want closed one full quiet period after the turn", got)
	}
	ev := r.svc.annotateClosed(fleet.Event{Kind: fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: id}}})
	if p := ev.Payload.(fleet.SessionStatePayload); p.Reason != CloseReasonIdleLease {
		t.Errorf("reason = %q, want idle-lease", p.Reason)
	}
}

// muster #705 rework, table row 1 for `done`: the same unsent-then-submitted turn,
// but the label is `done` with a one-hour window. The old code backed the session
// off after the unsent-input veto, missed the turn and closed it soon after +95m.
// The closer now keeps reading, sees the work more than 15 minutes after the done
// time, and the direct-typing veto holds.
func TestCloser_UnsentThenSubmittedDoneHoldsTheTypingVeto(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	r.svc.SetCloser(CloserConfig{Mode: CloserOn, DoneIdle: 60 * time.Minute, Tick: time.Minute})
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
	for d := time.Duration(0); d <= 155*time.Minute; d += 30 * time.Second {
		r.at(t0.Add(d))
		st := quietState()
		if d >= 50*time.Minute && d < 90*time.Minute {
			st.WaitingOn = fleet.WaitingUnsentInput
		}
		if d >= 90*time.Minute && d <= 95*time.Minute {
			st = workingState()
		}
		r.drv.set(id, st)
		r.pass()
		if got := r.drv.closedIDs(); len(got) != 0 {
			t.Fatalf("closed at +%v although the work was seen after done + 15m: %v", d, got)
		}
	}
	r.at(t0.Add(10 * time.Hour))
	r.pass()
	if got := r.drv.closedIDs(); len(got) != 0 {
		t.Fatalf("closed %v although someone typed after the done time", got)
	}
}

// muster #705 rework, table row 2: the turn end is readable until +5m and not
// after. The old code kept the old turn end in `lastTurn`, still called the
// session readable, skipped it until due and then closed on the stale turn end at
// +60m. The closer now decides from its own latest reading: the first reading
// without a turn end is where the clock starts, and it reads on every pass from
// then, so it closes a full quiet period after that reading, not on the old one.
func TestCloser_TurnEndStopsBeingReadable(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelIdleClose: "60"})
	for d := time.Duration(0); d <= 120*time.Minute; d += 30 * time.Second {
		r.at(t0.Add(d))
		var st fleet.SessionState
		if d <= 5*time.Minute {
			st = idleAt(t0) // a turn end is readable
		} else {
			st = quietState() // and then it is not
		}
		if d >= 10*time.Minute && d <= 58*time.Minute {
			st = workingState()
		}
		r.drv.set(id, st)
		r.pass()
		if d < 120*time.Minute {
			if got := r.drv.closedIDs(); len(got) != 0 {
				t.Fatalf("closed at +%v: %v", d, got)
			}
		}
	}
	// The first reading without a turn end is at +60m, so one full quiet period
	// later is +120m.
	if got := r.drv.closedIDs(); len(got) != 1 {
		t.Fatalf("closed = %v, want closed one full quiet period after the turn end stopped being readable", got)
	}
	ev := r.svc.annotateClosed(fleet.Event{Kind: fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{ID: id}}})
	if p := ev.Payload.(fleet.SessionStatePayload); p.Reason != CloseReasonIdleLease {
		t.Errorf("reason = %q, want idle-lease", p.Reason)
	}
}
