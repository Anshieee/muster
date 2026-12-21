package opencode

import (
	"context"
	"errors"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #558: a `since` read that found nothing new is answered from memory while
// nothing says the record moved, with no request to the runtime. These tests count
// the requests the fake runtime receives, as the status-cache tests do.

// sessionReads counts every request that names the session (its own record and its
// message list).
func sessionReads(f *fakeServer, id string) int {
	return readsOf(f, "GET", "/session/"+id, true)
}

// unchangedRig is a session with one message, a stream attached, and the cursor of
// the read that reached the end of the record.
func unchangedRig(t *testing.T, withStream bool) (*fakeServer, *Driver, *stepClock, fleet.SessionRef, string) {
	t.Helper()
	f := newFakeServer(t)
	d, clk := cachedDriver(t, f)
	ref := createOne(t, d, "/work/x", "key-1")
	f.addMessage(ref.ID, tUser("msg_u1", 1000, "hello"))
	clk.advance(writeSettle + time.Second)
	if withStream {
		subscribe(t, d, driver.SubscribeFilter{})
		waitFor(t, "the bus to connect", func() bool { return f.busConns() == 1 })
		waitFor(t, "the stream to be counted", func() bool {
			st := &d.shared.status
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.buses == 1
		})
	}
	head := getRecord(t, d, ref, "", 0)
	return f, d, clk, ref, head.Next
}

func TestRecord_AnEmptySinceReadIsNotAskedOfTheRuntimeTwice(t *testing.T) {
	f, d, _, ref, cursor := unchangedRig(t, true)

	first := getRecord(t, d, ref, cursor, 0) // nothing new: a full read, which is kept
	if len(first.Messages) != 0 {
		t.Fatalf("setup: %v after the cursor", shapes(first))
	}
	before := sessionReads(f, ref.ID)
	for i := 0; i < 20; i++ {
		p := getRecord(t, d, ref, cursor, 0)
		if len(p.Messages) != 0 || p.Next != first.Next {
			t.Fatalf("read %d = %v next %q, want nothing and next %q", i, shapes(p), p.Next, first.Next)
		}
	}
	if got := sessionReads(f, ref.ID) - before; got != 0 {
		t.Errorf("20 reads of an unchanged record made %d runtime requests, want 0", got)
	}
}

// A carried call's result ends the short answer: the kept "nothing new" answer for a
// cursor that carries an open call must not stand once the sub-task reports, or the
// result would never be seen (muster #699, cond 6). The event the runtime writes when
// the parent's call completes is what drops it, exactly as for any other record move.
func TestRecord_ACarriedCallsResultEndsTheShortAnswer(t *testing.T) {
	f := newFakeServer(t)
	d, clk := cachedDriver(t, f)
	ref := createOne(t, d, "/work/x", "key-1")
	addChild(f, ref.ID, "ses_child")
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	// A finished assistant message holding a marked, still-open task call: the shape
	// the 2.x translator hands the record while the child works.
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40, rTool("call_task", "task", rTaskOpen("ses_child", 3))))
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 20, rSettled("one", 6, 7)))
	clk.advance(writeSettle + time.Second)

	subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the bus to connect", func() bool { return f.busConns() == 1 })
	waitFor(t, "the stream to be counted", func() bool {
		st := &d.shared.status
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.buses == 1
	})

	// The whole read leaves a cursor that carries the open call.
	head := getRecord(t, d, ref, "", 0)
	cursor := head.Next
	if got, want := withParents(head), []string{
		"|text/user:go",
		"|tool/assistant:call_task:running",
		"call_task|text/user:go look",
		"call_task|text/assistant:one",
	}; !eqStrings(got, want) {
		t.Fatalf("the first read = %q\nwant %q", got, want)
	}

	// A `since` read from it finds nothing new (the child has not written since) and
	// is kept; a second one is answered from memory with no request at all.
	if got := getRecord(t, d, ref, cursor, 0); len(got.Messages) != 0 {
		t.Fatalf("a poll while the child worked sent %q", withParents(got))
	}
	before := sessionReads(f, ref.ID)
	if got := getRecord(t, d, ref, cursor, 0); len(got.Messages) != 0 {
		t.Fatalf("the kept answer = %q, want nothing", withParents(got))
	}
	if got := sessionReads(f, ref.ID) - before; got != 0 {
		t.Fatalf("a kept empty answer cost %d runtime requests, want 0", got)
	}

	// The sub-task reports back: the call completes in the parent and the runtime
	// announces it. The kept answer must not stand any longer.
	f.mu.Lock()
	f.messages[ref.ID] = nil
	f.mu.Unlock()
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40, rTool("call_task", "task", rTaskDone("ses_child", 3, 30))))
	f.emit("message.part.updated", map[string]any{"sessionID": ref.ID})
	waitFor(t, "the event to drop the kept answer", func() bool {
		st := &d.shared.status
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.record) == 0
	})

	got := getRecord(t, d, ref, cursor, 0)
	if want := []string{"tool/assistant:call_task:completed"}; !eqStrings(shapes(got), want) {
		t.Fatalf("the result after a kept answer = %q\nwant %q", shapes(got), want)
	}
}

func TestRecord_ARecordEventEndsTheShortAnswer(t *testing.T) {
	for _, typ := range []string{"message.updated", "message.removed", "message.part.updated", "message.part.removed", "message.part.delta"} {
		t.Run(typ, func(t *testing.T) {
			f, d, _, ref, cursor := unchangedRig(t, true)
			getRecord(t, d, ref, cursor, 0)
			getRecord(t, d, ref, cursor, 0) // kept
			d.shared.status.mu.Lock()
			kept := len(d.shared.status.record)
			d.shared.status.mu.Unlock()
			if kept != 1 {
				t.Fatalf("setup: %d kept answers, want 1", kept)
			}

			f.addMessage(ref.ID, tAsst("msg_a1", 1001, 1900, rSettled("done", 1002, 1850)))
			f.emit(typ, map[string]any{"sessionID": ref.ID})
			waitFor(t, "the event to drop the kept answer", func() bool {
				st := &d.shared.status
				st.mu.Lock()
				defer st.mu.Unlock()
				return len(st.record) == 0
			})
			p := getRecord(t, d, ref, cursor, 0)
			if got, want := shapes(p), []string{"text/assistant:done"}; !eqStrings(got, want) {
				t.Errorf("read after %s = %q, want %q", typ, got, want)
			}
		})
	}
}

func TestRecord_NothingIsKeptWithNoStreamAttached(t *testing.T) {
	f, d, _, ref, cursor := unchangedRig(t, false)
	getRecord(t, d, ref, cursor, 0)
	before := sessionReads(f, ref.ID)
	getRecord(t, d, ref, cursor, 0)
	if got := sessionReads(f, ref.ID) - before; got == 0 {
		t.Error("with no stream, a repeated read made no runtime request: nothing may be kept without a signal behind it")
	}
}

func TestRecord_TheShortAnswerIsBoundedByTheBusWindow(t *testing.T) {
	f, d, clk, ref, cursor := unchangedRig(t, true)
	getRecord(t, d, ref, cursor, 0)
	clk.advance(statusTTLBus + time.Second)
	before := sessionReads(f, ref.ID)
	getRecord(t, d, ref, cursor, 0)
	if got := sessionReads(f, ref.ID) - before; got == 0 {
		t.Error("past the window, a read made no runtime request: a silent stream must not keep an answer for ever")
	}
}

func TestRecord_AWriteEndsTheShortAnswer(t *testing.T) {
	f, d, clk, ref, cursor := unchangedRig(t, true)
	getRecord(t, d, ref, cursor, 0)
	if _, err := d.Send(context.Background(), testReq, ref, "more", driver.SendOptions{Submit: true}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	clk.advance(writeSettle + time.Second)
	before := sessionReads(f, ref.ID)
	getRecord(t, d, ref, cursor, 0)
	if got := sessionReads(f, ref.ID) - before; got == 0 {
		t.Error("a read after this driver's own write was answered from memory")
	}
}

func TestRecord_AnotherIncarnationIsNotServedTheShortAnswer(t *testing.T) {
	_, d, _, ref, cursor := unchangedRig(t, true)
	getRecord(t, d, ref, cursor, 0)
	other := time.UnixMilli(1)
	req := fleet.RequestFrom(fleet.Caller{})
	req.Expect.StartedAt = &other
	_, err := d.Record(context.Background(), req, ref, fleet.RecordQuery{Since: cursor})
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("startedAt of another incarnation: err = %v, want ErrAmbiguousTarget", err)
	}
}
