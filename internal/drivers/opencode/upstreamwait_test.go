package opencode

import (
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #626: a runtime holding an open model request writes nothing and uses no
// CPU while the model answers, so it looks exactly like a stuck one. The event bus
// says when a request is out: the runtime opens an assistant message (a message.updated
// with time.completed unset) when the request is sent, and step-start marks the first
// bytes of the answer, which arrive only once the provider has answered. A silent
// runtime with a request younger than the runtime's own request timeout is left alone;
// the cause of a replacement says which of the three the driver saw, in words a reader
// can search for: `waitingOn: upstream-request for 2m0s`, `waitingOn: none`,
// `waitingOn: unknown`.

// pushEvent dispatches one bus event for srv, as the runtime does. The bus is fed
// directly, so a test needs no subscription of its own for the driver to see it.
func pushEvent(t *testing.T, d *Driver, srv *server, body string) {
	t.Helper()
	d.feedOf(srv).dispatch([]byte(body))
}

// pushAssistantMessage dispatches a message.updated for an assistant message, open when
// the request is out (time.completed unset) or closed when the answer is in (completed
// set), as the runtime writes it.
func pushAssistantMessage(t *testing.T, d *Driver, srv *server, session, message string, completed bool) {
	t.Helper()
	tm := `{"created":1}`
	if completed {
		tm = `{"created":1,"completed":2}`
	}
	pushEvent(t, d, srv, `{"type":"message.updated","properties":{"sessionID":"`+session+`","info":{"id":"`+message+`","sessionID":"`+session+`","role":"assistant","time":`+tm+`}}}`)
}

// pushPart dispatches a message.part.updated for a step part of the given type on the
// given message, as the runtime does while a step runs.
func pushPart(t *testing.T, d *Driver, srv *server, session, message, partType string) {
	t.Helper()
	pushEvent(t, d, srv, `{"type":"message.part.updated","properties":{"sessionID":"`+session+`","part":{"id":"prt_`+partType+`","sessionID":"`+session+`","messageID":"`+message+`","type":"`+partType+`"}}}`)
}

// pushStatus dispatches a session.status of the given type for a session.
func pushStatus(t *testing.T, d *Driver, srv *server, session, status string) {
	t.Helper()
	pushEvent(t, d, srv, `{"type":"session.status","properties":{"sessionID":"`+session+`","status":{"type":"`+status+`"}}}`)
}

// A silent runtime with a request in flight is waiting on its model, not stuck: within
// the runtime's own request timeout it is not replaced. The events are the measured
// order — a busy status, then the assistant message with no completion, and no
// step-start (which arrives only when the provider's first bytes do).
func TestWedge_ARuntimeWaitingOnItsModelIsNotReplaced(t *testing.T) {
	d, clock, sink, _ := newWedgeDriver(t)
	shortWedge(d)
	d.wedgeUpstreamWait = 5 * time.Minute
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)

	hangServer(t, known.cwd, known.srv)
	// The measured order: a busy status, then the assistant message the runtime is
	// writing, and no step-start (it arrives only once the provider answers).
	pushStatus(t, d, known.srv, sess.ID, "busy")
	pushAssistantMessage(t, d, known.srv, sess.ID, "msg_1", false)
	clock.advance(time.Second) // the first timeout is not the answer to the event
	timedOutRead(t, d, sess.SessionRef)
	clock.advance(119 * time.Second) // the request has now been out two minutes at no CPU
	timedOutRead(t, d, sess.SessionRef)

	neverReplaced(t, d, sess.ID, known.srv)
	waitForLine(t, sink, "waiting on its model")
	if !sink.has("waitingOn: upstream-request for 2m0s") {
		t.Errorf("the log does not name the two-minute wait: %q", sink.lines)
	}
}

// The second request of a turn is protected the same way: the first message's step
// finish closes the first request, and the second message opens the next.
func TestWedge_TheSecondRequestOfATurnIsProtectedToo(t *testing.T) {
	d, clock, sink, _ := newWedgeDriver(t)
	shortWedge(d)
	d.wedgeUpstreamWait = 5 * time.Minute
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)

	hangServer(t, known.cwd, known.srv)
	// The turn's first request is opened and answered, then its second goes out.
	pushAssistantMessage(t, d, known.srv, sess.ID, "msg_1", false)
	pushPart(t, d, known.srv, sess.ID, "msg_1", "step-finish")
	pushAssistantMessage(t, d, known.srv, sess.ID, "msg_2", false)
	clock.advance(time.Second)
	timedOutRead(t, d, sess.SessionRef)
	clock.advance(119 * time.Second)
	timedOutRead(t, d, sess.SessionRef)

	neverReplaced(t, d, sess.ID, known.srv)
	waitForLine(t, sink, "waiting on its model")
	if !sink.has("waitingOn: upstream-request for 2m0s") {
		t.Errorf("the log does not name the second request's two-minute wait: %q", sink.lines)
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
	pushAssistantMessage(t, d, old, sess.ID, "msg_1", false)
	clock.advance(time.Second)
	timedOutRead(t, d, sess.SessionRef)
	clock.advance(11 * time.Second)
	timedOutRead(t, d, sess.SessionRef) // run 2, span 11s: held, the request is only 12s old
	neverReplaced(t, d, sess.ID, old)
	clock.advance(60 * time.Second)
	timedOutRead(t, d, sess.SessionRef) // run 3, span 72s, the request now 72s old: replaced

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

// Nothing in flight: the bus named the turn's assistant message and it completed, so
// the runtime is not waiting on a model, and the cause says so. The session's own state
// carries it too — read from a caller-env session, whose stop is listed at once and kept.
func TestWedge_ARuntimeWithNothingInFlightSaysWaitingOnNone(t *testing.T) {
	d, clock, sink, _ := newWedgeDriver(t)
	shortWedge(d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Env: map[string]string{"MODEL_KEY": reviveSecret}})
	known, _ := d.wasSeen(sess.ID)
	oldPID := pidOf(known.srv)

	hangServer(t, known.cwd, known.srv)
	pushAssistantMessage(t, d, known.srv, sess.ID, "msg_1", true) // the turn's message completed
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

// An open assistant message is a request and reports how long it has been out; setting
// time.completed closes it.
func TestUpstream_AnAssistantMessageInFlightIsARequest(t *testing.T) {
	var u upstreamTrack
	now := time.Now()
	gap := time.Minute
	u.observe("message.updated", []byte(`{"info":{"id":"msg_1","sessionID":"ses_1","role":"assistant"}}`), now.Add(-gap/2))
	if kind, age := u.waiting(now); kind != "upstream-request" || age != gap/2 {
		t.Fatalf("waiting with an open message = %q %s; want upstream-request %s", kind, age, gap/2)
	}
	u.observe("message.updated", []byte(`{"info":{"id":"msg_1","sessionID":"ses_1","role":"assistant","time":{"completed":7}}}`), now)
	if kind, _ := u.waiting(now); kind != "none" {
		t.Errorf("waiting after the message completed = %q; want none", kind)
	}
}

// A step-start part opens the request for a feed that attached mid-turn, and that
// message's step-finish closes it.
func TestUpstream_AStepOpensAndItsFinishClosesTheMessage(t *testing.T) {
	var u upstreamTrack
	now := time.Now()
	part := func(partType string) []byte {
		return []byte(`{"sessionID":"ses_1","part":{"id":"prt_1","sessionID":"ses_1","messageID":"msg_1","type":"` + partType + `"}}`)
	}
	u.observe("message.part.updated", part("step-start"), now.Add(-time.Minute))
	if kind, age := u.waiting(now); kind != "upstream-request" || age != time.Minute {
		t.Fatalf("waiting after step-start = %q %s; want upstream-request 1m0s", kind, age)
	}
	u.observe("message.part.updated", part("step-finish"), now)
	if kind, _ := u.waiting(now); kind != "none" {
		t.Errorf("waiting after the message's step-finish = %q; want none", kind)
	}
}

// session.idle closes one session's requests and leaves another's open: a runtime also
// carries its sub-tasks' events, and a child's idle is not the parent's answer.
func TestUpstream_OneSessionsIdleLeavesAnotherOpen(t *testing.T) {
	var u upstreamTrack
	now := time.Now()
	u.observe("message.updated", []byte(`{"info":{"id":"msg_p","sessionID":"ses_p","role":"assistant"}}`), now.Add(-30*time.Second))
	u.observe("message.updated", []byte(`{"info":{"id":"msg_c","sessionID":"ses_c","role":"assistant"}}`), now.Add(-20*time.Second))
	u.observe("session.idle", []byte(`{"sessionID":"ses_c"}`), now)
	if kind, age := u.waiting(now); kind != "upstream-request" || age != 30*time.Second {
		t.Errorf("waiting after the child went idle = %q %s; want upstream-request 30s (the parent's is still out)", kind, age)
	}
}

// A busy status alone does not name a request: the runtime is working, and the driver
// has not seen on what, so it is unknown, not a claim that nothing is in flight. A retry
// status says the call is still out.
func TestUpstream_ABusyStatusAloneIsUnknown(t *testing.T) {
	var u upstreamTrack
	now := time.Now()
	if kind, _ := u.waiting(now); kind != "unknown" {
		t.Fatalf("waiting before any event = %q; want unknown", kind)
	}
	u.observe("session.status", []byte(`{"sessionID":"ses_1","status":{"type":"busy"}}`), now)
	if kind, _ := u.waiting(now); kind != "unknown" {
		t.Errorf("waiting after busy = %q; want unknown (the runtime is working, not seen on what)", kind)
	}
	u.observe("session.status", []byte(`{"sessionID":"ses_1","status":{"type":"retry"}}`), now)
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
