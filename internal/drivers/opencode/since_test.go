package opencode

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #733: state.since on the opencode runtime. It is the time the status was
// first observed to hold: it moves when the status changes and never because the
// state was read again.

func sinceOf(t *testing.T, st fleet.SessionState) time.Time {
	t.Helper()
	if st.Since == nil {
		t.Fatalf("state %s (%q) has no since", st.Status, st.Evidence)
	}
	return *st.Since
}

// wantSince fails unless st is status, timed from at.
func wantSince(t *testing.T, what string, st fleet.SessionState, status fleet.Status, at time.Time) {
	t.Helper()
	if st.Status != status {
		t.Fatalf("%s: status = %s (%q), want %s", what, st.Status, st.Evidence, status)
	}
	if got := sinceOf(t, st); !got.Equal(at) {
		t.Fatalf("%s: since = %s, want %s (off by %s)", what, got, at, got.Sub(at))
	}
}

func completedReply(at time.Time) wireMessage {
	m := okReply()
	m.Info.Time.Created = at.UnixMilli()
	m.Info.Time.Completed = at.UnixMilli()
	return m
}

func TestSince_EachStatusHasItsOwnAndLaterReadsDoNotMoveIt(t *testing.T) {
	f := newFakeServer(t)
	d, clk := uncachedDriver(t, f)
	ref := createOne(t, d, "/work/x", "k1")

	f.setBusy(ref.ID)
	clk.advance(time.Minute)
	busyAt := clk.now()
	wantSince(t, "busy", parkState(t, d, ref), fleet.StatusWorking, busyAt)
	clk.advance(time.Minute)
	wantSince(t, "busy, read again", rowOf(t, d, ref), fleet.StatusWorking, busyAt)

	f.clearStatus(ref.ID)
	clk.advance(time.Minute)
	idleAt := clk.now()
	wantSince(t, "idle", parkState(t, d, ref), fleet.StatusIdle, idleAt)
	for i := 0; i < 2; i++ {
		clk.advance(time.Hour)
		wantSince(t, "idle, read by State", parkState(t, d, ref), fleet.StatusIdle, idleAt)
		wantSince(t, "idle, listed", rowOf(t, d, ref), fleet.StatusIdle, idleAt)
	}
}

func TestSince_AFailedStatusReadDoesNotResetIt(t *testing.T) {
	f := newFakeServer(t)
	d, clk := uncachedDriver(t, f)
	idleAt := clk.now() // a new session is first seen idle when it is created
	ref := createOne(t, d, "/work/x", "k1")
	clk.advance(time.Minute)
	wantSince(t, "idle", rowOf(t, d, ref), fleet.StatusIdle, idleAt)

	f.mu.Lock()
	f.statusDown = true
	f.mu.Unlock()
	clk.advance(time.Minute)
	gapAt := clk.now()
	if _, err := d.State(context.Background(), testReq, ref); err == nil {
		t.Fatal("State with the status read failing did not fail")
	}
	wantSince(t, "listed while the read fails", rowOf(t, d, ref), fleet.StatusUnknown, gapAt)
	clk.advance(time.Minute)
	wantSince(t, "listed while it still fails", rowOf(t, d, ref), fleet.StatusUnknown, gapAt)

	f.mu.Lock()
	f.statusDown = false
	f.mu.Unlock()
	clk.advance(time.Minute)
	wantSince(t, "idle after the gap", rowOf(t, d, ref), fleet.StatusIdle, idleAt)
	wantSince(t, "read after the gap", parkState(t, d, ref), fleet.StatusIdle, idleAt)
}

func TestSince_AfterARestartAnIdleSessionIsTimedFromItsFirstRead(t *testing.T) {
	clock, state := newParkClock(), t.TempDir()
	d1 := newStateDriver(t, state, withClock(clock.now))
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "idler"})
	clock.advance(time.Hour)
	before := sinceOf(t, parkState(t, d1, sess.SessionRef))
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	clock.advance(time.Hour)
	d2, _ := restartWith(t, state, 0, withClock(clock.now))
	restarted := clock.now()
	clock.advance(time.Minute)
	first := clock.now()
	st := parkState(t, d2, sess.SessionRef)
	wantSince(t, "first read after the restart", st, fleet.StatusIdle, first)
	if got := sinceOf(t, st); got.Before(restarted) || !got.After(before) {
		t.Errorf("since = %s, which claims more than this service observed (restarted %s)", got, restarted)
	}
	for i := 0; i < 2; i++ {
		clock.advance(time.Minute)
		wantSince(t, "later read", parkState(t, d2, sess.SessionRef), fleet.StatusIdle, first)
		wantSince(t, "later listing", rowOf(t, d2, sess.SessionRef), fleet.StatusIdle, first)
	}
}

func TestSince_ParkingAnIdleSessionDoesNotMoveIt(t *testing.T) {
	d, clock, _, _ := newParkDriver(t)
	idleAt := clock.now()
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "idler"})
	clock.advance(time.Minute)
	wantSince(t, "idle", parkState(t, d, sess.SessionRef), fleet.StatusIdle, idleAt)

	parkSession(t, d, clock, sess.ID)
	clock.advance(time.Minute)
	wantSince(t, "parked", parkState(t, d, sess.SessionRef), fleet.StatusIdle, idleAt)
	wantSince(t, "parked, listed", rowOf(t, d, sess.SessionRef), fleet.StatusIdle, idleAt)
}

func TestSince_AParkRecordTimesAParkedSessionAcrossARestart(t *testing.T) {
	d1, clock, _, state := newParkDriver(t)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "sleeper"})
	parkSession(t, d1, clock, sess.ID)
	stopped := time.UnixMilli(parkedRecordOf(t, state, sess.ID).Parked.AtMs)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	clock.advance(time.Hour)
	d2, _ := restartWith(t, state, parkBound, withClock(clock.now))
	for i := 0; i < 2; i++ {
		clock.advance(time.Minute)
		st := parkState(t, d2, sess.SessionRef)
		wantSince(t, "parked after the restart", st, fleet.StatusIdle, stopped)
		if !strings.Contains(st.Evidence, sinceFromPark) {
			t.Errorf("evidence does not say where since came from: %q", st.Evidence)
		}
	}
}

func TestSince_AWaitOnAnAskIsTimedFromTheAskAndEachAskAnew(t *testing.T) {
	f := newFakeServer(t)
	d, clk := uncachedDriver(t, f)
	ref := createOne(t, d, "/work/x", "k1")
	f.setBusy(ref.ID)
	busyAt := clk.now()
	wantSince(t, "busy", parkState(t, d, ref), fleet.StatusWorking, busyAt)

	f.setAsks(wirePermissionAsk{ID: "per_1", SessionID: ref.ID, Permission: "bash"})
	clk.advance(time.Minute)
	askedAt := clk.now()
	wantSince(t, "waiting", parkState(t, d, ref), fleet.StatusWaitingInput, askedAt)
	clk.advance(time.Minute)
	wantSince(t, "still waiting, listed", rowOf(t, d, ref), fleet.StatusWaitingInput, askedAt)

	// Answered, and no read sees the session working before the next ask.
	clk.advance(time.Minute)
	if _, err := d.Respond(context.Background(), testReq, ref, fleet.Response{Choice: 1}); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	f.setBusy(ref.ID) // the fake ends the turn on a reply; this one goes on
	f.setAsks(wirePermissionAsk{ID: "per_2", SessionID: ref.ID, Permission: "bash"})
	clk.advance(time.Minute)
	wantSince(t, "the next ask", parkState(t, d, ref), fleet.StatusWaitingInput, clk.now())
}

func TestSince_ATurnSentBetweenTwoReadsEndsTheIdleStretch(t *testing.T) {
	f := newFakeServer(t)
	d, clk := uncachedDriver(t, f)
	firstIdle := clk.now()
	ref := createOne(t, d, "/work/x", "k1")
	clk.advance(time.Minute)
	wantSince(t, "idle", rowOf(t, d, ref), fleet.StatusIdle, firstIdle)

	clk.advance(time.Minute)
	sentAt := clk.now()
	sendInput(t, d, ref)
	// The runtime has not reported the turn yet: idle, but not since before it.
	wantSince(t, "idle right after the send", rowOf(t, d, ref), fleet.StatusIdle, sentAt)

	// The whole turn then runs with no read. Its own record says when it ended.
	clk.advance(time.Minute)
	ended := time.UnixMilli(clk.now().UnixMilli())
	f.setLastMessage(ref.ID, completedReply(ended))
	clk.advance(time.Minute)
	for i := 0; i < 2; i++ {
		st := rowOf(t, d, ref)
		wantSince(t, "idle after the unseen turn", st, fleet.StatusIdle, ended)
		if !strings.Contains(st.Evidence, sinceFromTurnEnd) {
			t.Errorf("evidence does not say where since came from: %q", st.Evidence)
		}
		clk.advance(time.Minute)
	}
	wantSince(t, "read by State", parkState(t, d, ref), fleet.StatusIdle, ended)
}

func TestSince_AListingsLastKnownStateKeepsIt(t *testing.T) {
	f := newFakeServer(t)
	d, clk := uncachedDriver(t, f)
	d.listBudget = 50 * time.Millisecond
	idleAt := clk.now()
	ref := createOne(t, d, "/work/x", "k1")
	clk.advance(time.Minute)
	wantSince(t, "idle", rowOf(t, d, ref), fleet.StatusIdle, idleAt)

	hold := make(chan struct{})
	f.mu.Lock()
	f.statusHold = hold
	f.mu.Unlock()
	defer close(hold)
	clk.advance(time.Minute)
	st := rowOf(t, d, ref)
	if st.Confidence != fleet.ConfidenceInferred {
		t.Fatalf("the row is not the last known one: %+v", st)
	}
	wantSince(t, "last known", st, fleet.StatusIdle, idleAt)
}

func TestSince_StreamedStatesCarryItAndATurnOnTheStreamMovesIt(t *testing.T) {
	f := newFakeServer(t)
	d, clk := uncachedDriver(t, f)
	createdAt := clk.now()
	ref := createOne(t, d, "/work/x", "k1")
	s := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })
	wantSince(t, "idle", parkState(t, d, ref), fleet.StatusIdle, createdAt)

	clk.advance(time.Minute)
	busyAt := clk.now()
	f.emit("session.status", status(ref.ID, "busy"))
	wantSince(t, "busy event", statePayload(t, next(t, s)).State, fleet.StatusWorking, busyAt)

	clk.advance(time.Minute)
	idleAt := clk.now()
	f.emit("session.status", status(ref.ID, "idle"))
	wantSince(t, "idle event", statePayload(t, next(t, s)).State, fleet.StatusIdle, idleAt)

	// A read agrees with the event, although it never saw the turn.
	clk.advance(time.Minute)
	wantSince(t, "read after the events", parkState(t, d, ref), fleet.StatusIdle, idleAt)
}

// On 2.x a parent whose sub-task runs is busy to State (muster #698). A listing
// that called it idle would time an idle stretch the session is not in.
func TestSince_AListingReadsARunningSubTaskAsStateDoes(t *testing.T) {
	stand := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		if path == "/api/session/active" {
			_, _ = w.Write([]byte(`{"data":{"ses_child":{"type":"running"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}}
	d, srv := newWire2Driver(t, stand)
	d.markSeen("ses_parent", knownSession{srv: srv, startedAt: time.Now()})
	d.kids.note("ses_child", "ses_parent")

	col, err := d.List(context.Background(), testReq, driver.ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	items := col.Items()
	if len(items) != 1 {
		t.Fatalf("listed %d sessions, want 1", len(items))
	}
	if got := items[0].State.Status; got != fleet.StatusWorking {
		t.Errorf("status = %s (%q), want working", got, items[0].State.Evidence)
	}
	sinceOf(t, items[0].State)
}
