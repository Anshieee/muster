package opencode

import (
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #626, corrected by #680: the runtime announces an assistant message (a
// message.updated with time.completed unset) BEFORE it calls the model, so an open
// message is not proof a request is out — a hang between the announcement and the call
// looks the same. What the bus measured is still reported in the cause, but an open
// message no longer spares a silent runtime: one that answers nothing at 0% CPU is
// stopped at the ordinary silence limit (wedgeTimeoutRun and wedgeTimeoutSpan). Only
// CPU still moves that limit (#596). The cause says `waitingOn: an open assistant
// message for 2m0s`, `waitingOn: none` or `waitingOn: unknown`.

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

// muster #680: the runtime announces an assistant message, then answers nothing and
// uses no CPU. The open message is not proof a model request is out — the runtime
// announces it before it calls the model — so it is stopped at the ordinary silence
// limit, and the cause says what was measured. This is the case #626 spared for ten
// minutes and lost the turn.
func TestWedge_AnnouncedMessageIsNoShelterForAHungRuntime(t *testing.T) {
	d, clock, sink, _ := newWedgeDriver(t, withCPU(func(int) (time.Duration, bool) { return 0, true }))
	shortWedge(d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	old, oldPID := known.srv, pidOf(known.srv)

	hangServer(t, known.cwd, old)
	// The measured order: a busy status, then the assistant message the runtime
	// announced, and no step-start (it arrives only once the provider answers).
	pushStatus(t, d, known.srv, sess.ID, "busy")
	pushAssistantMessage(t, d, known.srv, sess.ID, "msg_1", false)
	clock.advance(time.Second) // the first timeout is not the answer to the event
	timedOutRead(t, d, sess.SessionRef)
	clock.advance(11 * time.Second) // run 2, span 12s, the message 12s open at 0% CPU
	timedOutRead(t, d, sess.SessionRef)

	nsrv := replacedBy(t, d, sess.ID, old)
	if pidOf(nsrv) == oldPID {
		t.Fatal("the session is on the same process")
	}
	waitGone(t, "the stuck server", oldPID)
	waitForLine(t, sink, "replaced the runtime of session "+sess.ID)
	if !sink.has("waitingOn: an open assistant message for 12s") {
		t.Errorf("the cause does not name the open message and its age: %q", sink.lines)
	}
	if sink.has("upstream-request") {
		t.Errorf("the cause still speaks of an upstream request: %q", sink.lines)
	}
}

// The second message of a turn is announced after the first is finished. It is no more
// proof of a request than the first: a runtime that announced it and then went silent at
// 0% CPU is stuck, and is stopped.
func TestWedge_TheSecondMessageOfATurnIsNoShelterEither(t *testing.T) {
	d, clock, sink, _ := newWedgeDriver(t, withCPU(func(int) (time.Duration, bool) { return 0, true }))
	shortWedge(d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)
	old := known.srv

	hangServer(t, known.cwd, old)
	// The turn's first message is announced and finished, then its second is announced
	// and never finished.
	pushAssistantMessage(t, d, known.srv, sess.ID, "msg_1", false)
	pushPart(t, d, known.srv, sess.ID, "msg_1", "step-finish")
	pushAssistantMessage(t, d, known.srv, sess.ID, "msg_2", false)
	clock.advance(time.Second)
	timedOutRead(t, d, sess.SessionRef)
	clock.advance(11 * time.Second)
	timedOutRead(t, d, sess.SessionRef)

	replacedBy(t, d, sess.ID, old)
	waitForLine(t, sink, "replaced the runtime of session "+sess.ID)
	if !sink.has("waitingOn: an open assistant message for 12s") {
		t.Errorf("the cause does not name the second message's open age: %q", sink.lines)
	}
}

// A runtime whose model request is slow but which still answers requests is working, not
// stuck: its answer ends any run of timeouts, so it is never stopped however long the
// message stays open. This is the case #626 was written for, and it still holds — by the
// answer, not by the open message.
func TestWedge_ASlowModelWithAResponsiveRuntimeIsNeverReplaced(t *testing.T) {
	d, clock, _, _ := newWedgeDriver(t, withCPU(func(int) (time.Duration, bool) { return 0, true }))
	shortWedge(d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	known, _ := d.wasSeen(sess.ID)

	// The message stays open for many minutes — well past wedgeTimeoutSpan, and past
	// what the old wedgeUpstreamWait spared — while every read of the runtime is
	// answered.
	pushAssistantMessage(t, d, known.srv, sess.ID, "msg_1", false)
	for i := 0; i < 8; i++ {
		clock.advance(time.Minute)
		if st := parkState(t, d, sess.SessionRef); st.Status != fleet.StatusIdle {
			t.Fatalf("a responsive runtime read as %s", st.Status)
		}
	}
	neverReplaced(t, d, sess.ID, known.srv)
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

// An open assistant message reports how long it has been open; setting time.completed
// closes it. It is a measured fact, named "open-message" — not a claim a request is out.
func TestUpstream_AnAssistantMessageInFlightIsAnOpenMessage(t *testing.T) {
	var u upstreamTrack
	now := time.Now()
	gap := time.Minute
	u.observe("message.updated", []byte(`{"info":{"id":"msg_1","sessionID":"ses_1","role":"assistant"}}`), now.Add(-gap/2))
	if kind, age := u.waiting(now); kind != "open-message" || age != gap/2 {
		t.Fatalf("waiting with an open message = %q %s; want open-message %s", kind, age, gap/2)
	}
	u.observe("message.updated", []byte(`{"info":{"id":"msg_1","sessionID":"ses_1","role":"assistant","time":{"completed":7}}}`), now)
	if kind, _ := u.waiting(now); kind != "none" {
		t.Errorf("waiting after the message completed = %q; want none", kind)
	}
}

// A step-start part opens the message for a feed that attached mid-turn, and that
// message's step-finish closes it.
func TestUpstream_AStepOpensAndItsFinishClosesTheMessage(t *testing.T) {
	var u upstreamTrack
	now := time.Now()
	part := func(partType string) []byte {
		return []byte(`{"sessionID":"ses_1","part":{"id":"prt_1","sessionID":"ses_1","messageID":"msg_1","type":"` + partType + `"}}`)
	}
	u.observe("message.part.updated", part("step-start"), now.Add(-time.Minute))
	if kind, age := u.waiting(now); kind != "open-message" || age != time.Minute {
		t.Fatalf("waiting after step-start = %q %s; want open-message 1m0s", kind, age)
	}
	u.observe("message.part.updated", part("step-finish"), now)
	if kind, _ := u.waiting(now); kind != "none" {
		t.Errorf("waiting after the message's step-finish = %q; want none", kind)
	}
}

// session.idle closes one session's open messages and leaves another's open: a runtime
// also carries its sub-tasks' events, and a child's idle is not the parent's answer.
func TestUpstream_OneSessionsIdleLeavesAnotherOpen(t *testing.T) {
	var u upstreamTrack
	now := time.Now()
	u.observe("message.updated", []byte(`{"info":{"id":"msg_p","sessionID":"ses_p","role":"assistant"}}`), now.Add(-30*time.Second))
	u.observe("message.updated", []byte(`{"info":{"id":"msg_c","sessionID":"ses_c","role":"assistant"}}`), now.Add(-20*time.Second))
	u.observe("session.idle", []byte(`{"sessionID":"ses_c"}`), now)
	if kind, age := u.waiting(now); kind != "open-message" || age != 30*time.Second {
		t.Errorf("waiting after the child went idle = %q %s; want open-message 30s (the parent's is still open)", kind, age)
	}
}

// A busy status alone does not name a message: the runtime is working, and the driver
// has not seen on what, so it is unknown, not a claim that nothing is open. A retry
// status says the runtime is calling again, so a message is open.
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
	if kind, _ := u.waiting(now); kind != "open-message" {
		t.Errorf("waiting after retry = %q; want open-message (a call is going out again)", kind)
	}
}

// The waiting note is the one a reader of the cause searches for.
func TestUpstream_WaitingNoteNamesTheThreeOutcomes(t *testing.T) {
	if got := waitingNote("open-message", 2*time.Minute); got != "waitingOn: an open assistant message for 2m0s" {
		t.Errorf("open note = %q", got)
	}
	if got := waitingNote("none", 0); got != "waitingOn: none" {
		t.Errorf("none note = %q", got)
	}
	if got := waitingNote("unknown", 0); got != "waitingOn: unknown" {
		t.Errorf("unknown note = %q", got)
	}
}
