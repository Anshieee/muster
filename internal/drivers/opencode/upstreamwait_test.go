package opencode

import (
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #626: a runtime holding an open model request writes nothing and uses no
// CPU while the model answers, so it looks exactly like a stuck one. The event bus
// says when a step is in flight (a step-start part with no step-finish yet), and a
// silent runtime with a step younger than the runtime's own request timeout is left
// alone; past that bound, or with nothing in flight, silence is silence again. The
// cause of a replacement says which of the three the driver saw, in words a reader
// can search for: `waitingOn: upstream-request for 2m0s`, `waitingOn: none`,
// `waitingOn: unknown`.

// pushPart dispatches one message.part.updated for a part of the given type on srv's
// bus, as the runtime does while a step runs. The bus is fed directly, so a test needs
// no subscription of its own for the driver to see it.
func pushPart(t *testing.T, d *Driver, srv *server, partType string) {
	t.Helper()
	d.feedOf(srv).dispatch([]byte(`{"type":"message.part.updated","properties":{"part":{"type":"` + partType + `"}}}`))
}

// A silent runtime with a step in flight is waiting on its model, not stuck: within
// the runtime's own request timeout it is not replaced.
func TestWedge_ARuntimeWaitingOnItsModelIsNotReplaced(t *testing.T) {
	d, clock, sink, _ := newWedgeDriver(t)
	shortWedge(d)
	d.wedgeUpstreamWait = 5 * time.Minute
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)

	hangServer(t, known.cwd, known.srv)
	pushPart(t, d, known.srv, "step-start") // a model request is out
	clock.advance(time.Second)              // so the first timeout is not the answer to the event
	timedOutRead(t, d, sess.SessionRef)
	clock.advance(119 * time.Second) // the request has now been out two minutes at no CPU
	timedOutRead(t, d, sess.SessionRef)

	neverReplaced(t, d, sess.ID, known.srv)
	waitForLine(t, sink, "waiting on its model")
	if !sink.has("waitingOn: upstream-request for 2m0s") {
		t.Errorf("the log does not name the two-minute wait: %q", sink.lines)
	}
}

// Past the runtime's own request timeout the request would have been abandoned anyway:
// the runtime is replaced, and the cause names how long it had been waiting.
func TestWedge_ARuntimeWaitingOnItsModelLongerThanTheBoundIsReplaced(t *testing.T) {
	d, clock, sink, _ := newWedgeDriver(t)
	shortWedge(d)
	d.wedgeUpstreamWait = time.Minute
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	old, oldPID := known.srv, pidOf(known.srv)

	hangServer(t, known.cwd, old)
	pushPart(t, d, old, "step-start")
	clock.advance(time.Second)
	timedOutRead(t, d, sess.SessionRef)
	clock.advance(11 * time.Second)
	timedOutRead(t, d, sess.SessionRef) // run 2, span 11s: held, the step is only 12s old
	neverReplaced(t, d, sess.ID, old)
	clock.advance(60 * time.Second)
	timedOutRead(t, d, sess.SessionRef) // run 3, span 71s, the step now 72s old: replaced

	nsrv := replacedBy(t, d, sess.ID, old)
	if pidOf(nsrv) == oldPID {
		t.Fatal("the session is on the same process")
	}
	waitGone(t, "the stuck server", oldPID)
	waitForLine(t, sink, "replaced the runtime of session "+sess.ID)
	if !sink.has("waitingOn: upstream-request for 1m12s") {
		t.Errorf("the cause does not name the wait: %q", sink.lines)
	}
}

// Nothing in flight: the bus saw the turn's step finish, so the runtime is not waiting
// on a model, and the cause says so. The session's own state carries it too — read from
// a caller-env session, whose stop is listed at once and kept.
func TestWedge_ARuntimeWithNothingInFlightSaysWaitingOnNone(t *testing.T) {
	d, clock, sink, _ := newWedgeDriver(t)
	shortWedge(d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Env: map[string]string{"MODEL_KEY": reviveSecret}})
	known, _ := d.wasSeen(sess.ID)
	oldPID := pidOf(known.srv)

	hangServer(t, known.cwd, known.srv)
	pushPart(t, d, known.srv, "step-start")
	pushPart(t, d, known.srv, "step-finish") // the turn has nothing in flight
	clock.advance(time.Second)
	timedOutRead(t, d, sess.SessionRef)
	clock.advance(time.Minute)
	timedOutRead(t, d, sess.SessionRef)

	waitForLine(t, sink, "needs its caller's environment")
	waitGone(t, "the silent server", oldPID)
	st := parkState(t, d, sess.SessionRef)
	if st.Status != fleet.StatusUnknown || !strings.Contains(st.Evidence, "waitingOn: none") {
		t.Errorf("state = %s %q; want unknown with waitingOn: none", st.Status, st.Evidence)
	}
}

// The bus said nothing about the turn, so the driver does not guess: the cause says
// what it could not tell, `waitingOn: unknown`.
func TestWedge_ARuntimeTheBusNeverSpokeOfSaysWaitingOnUnknown(t *testing.T) {
	d, clock, sink, _ := newWedgeDriver(t)
	shortWedge(d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Env: map[string]string{"MODEL_KEY": reviveSecret}})
	known, _ := d.wasSeen(sess.ID)
	oldPID := pidOf(known.srv)

	hangServer(t, known.cwd, known.srv) // no bus event at any point
	timedOutRead(t, d, sess.SessionRef)
	clock.advance(11 * time.Second)
	timedOutRead(t, d, sess.SessionRef)

	waitForLine(t, sink, "needs its caller's environment")
	waitGone(t, "the silent server", oldPID)
	st := parkState(t, d, sess.SessionRef)
	if st.Status != fleet.StatusUnknown || !strings.Contains(st.Evidence, "waitingOn: unknown") {
		t.Errorf("state = %s %q; want unknown with waitingOn: unknown", st.Status, st.Evidence)
	}
}

// A step in flight is closed by a session.idle event as well as by a step-finish part,
// and an open step reports how long it has been out.
func TestUpstream_AnIdleStatusClosesAnOpenStep(t *testing.T) {
	var u upstreamTrack
	now := time.Now()
	gap := time.Minute
	u.observe("message.part.updated", []byte(`{"part":{"type":"step-start"}}`), now.Add(-gap/2))
	if kind, age := u.waiting(now); kind != "upstream-request" || age != gap/2 {
		t.Fatalf("waiting after step-start = %q %s; want upstream-request %s", kind, age, gap/2)
	}
	u.observe("session.idle", []byte(`{}`), now)
	if kind, _ := u.waiting(now); kind != "none" {
		t.Errorf("waiting after session.idle = %q; want none", kind)
	}
}

// A busy status names the turn without claiming a step: it is not enough to protect a
// silent runtime, and not a lie when no step was ever seen.
func TestUpstream_ABusyStatusNamesTheTurnButNotAStep(t *testing.T) {
	var u upstreamTrack
	now := time.Now()
	if kind, _ := u.waiting(now); kind != "unknown" {
		t.Fatalf("waiting before any event = %q; want unknown", kind)
	}
	u.observe("session.status", []byte(`{"status":{"type":"busy"}}`), now)
	if kind, _ := u.waiting(now); kind != "none" {
		t.Errorf("waiting after busy = %q; want none (the turn is known, no step is out)", kind)
	}
	u.observe("session.status", []byte(`{"status":{"type":"retry"}}`), now)
	if kind, _ := u.waiting(now); kind != "upstream-request" {
		t.Errorf("waiting after retry = %q; want upstream-request (the call is still out)", kind)
	}
}

// The waiting note is the one a reader of the log or the record searches for.
func TestUpstream_WaitingNoteNamesTheThreeOutcomes(t *testing.T) {
	if got := waitingNote("upstream-request", 2*time.Minute); got != "waitingOn: upstream-request for 2m0s" {
		t.Errorf("open note = %q", got)
	}
	if got := waitingNote("none", 0); got != "waitingOn: none" {
		t.Errorf("none note = %q", got)
	}
	if got := waitingNote("unknown", 0); got != "waitingOn: unknown" {
		t.Errorf("unknown note = %q", got)
	}
}
