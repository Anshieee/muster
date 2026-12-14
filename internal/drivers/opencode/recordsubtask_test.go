package opencode

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// A sub-task's entries in the record (muster #531). Synthetic fixtures, as in
// record_test.go: the runtime's `task` tool records the session it started as
// state.metadata.sessionId, and that session's own parentID names the session that
// delegated.

// rTaskDone is a completed `task` call whose metadata names the child session.
func rTaskDone(child string, start, end int64) map[string]any {
	st := rDone(map[string]any{"description": "look", "prompt": "go look", "subagent_type": "explore"}, "the sub-agent's final words", start, end)
	st["metadata"] = map[string]any{"sessionId": child, "LEAK": "LEAK-metadata"}
	return st
}

func rTaskRunning(child string, start int64) map[string]any {
	st := rRunning(map[string]any{"description": "look", "prompt": "go look"}, start)
	st["metadata"] = map[string]any{"sessionId": child}
	return st
}

// addChild registers a session started inside parent.
func addChild(f *fakeServer, parent, child string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[child] = wireSession{ID: child, ParentID: parent, Time: wireTime{Created: 500}}
}

// entries are the shape of each entry with its parent: "parent|shape".
func withParents(p fleet.RecordPage) []string {
	out := make([]string, 0, len(p.Messages))
	for _, m := range p.Messages {
		out = append(out, m.Parent+"|"+shape(m))
	}
	return out
}

func startCursor(f *fakeServer, ref fleet.SessionRef) string {
	return recordCursor{P: -1}.encode(recordScope{session: ref.ID, created: f.sessions[ref.ID].Time.Created})
}

// pageForward reads the whole record from its start, limit entries at a time.
func pageForward(t *testing.T, f *fakeServer, d *Driver, ref fleet.SessionRef, limit int) []string {
	t.Helper()
	var got []string
	cur := startCursor(f, ref)
	for n := 0; ; n++ {
		if n > 200 {
			t.Fatalf("limit %d: paging forward does not end", limit)
		}
		pg := getRecord(t, d, ref, cur, limit)
		if len(pg.Messages) > limit {
			t.Fatalf("limit %d: a page of %d", limit, len(pg.Messages))
		}
		got = append(got, withParents(pg)...)
		if len(pg.Messages) == 0 {
			return got
		}
		cur = pg.Next
	}
}

func subtaskSession(t *testing.T) (*fakeServer, *Driver, fleet.SessionRef) {
	f, d, ref := newRecordSession(t)
	addChild(f, ref.ID, "ses_child")
	f.addMessage(ref.ID, tUser("msg_u1", 1, "look around"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40,
		tPart("subtask", map[string]any{"prompt": "LEAK-subtask", "description": "LEAK-d", "agent": "explore"}),
		tText("delegating"),
		rTool("call_task", "task", rTaskDone("ses_child", 3, 30)),
		rSettled("it found it", 31, 32)))
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 20,
		rTool("call_c1", "read", rDone(map[string]any{"path": "/f"}, "contents", 6, 7)),
		rSettled("found", 8, 9)))
	return f, d, ref
}

// The oracle of the issue: a `task` call is followed by its child session's entries,
// each carrying the call's id as `parent`, in the child's order; nothing else of the
// parent's record carries one, and nothing of the call's metadata or of the `subtask`
// part is sent.
func TestRecordSubtask_EntriesFollowTheirCallWithParent(t *testing.T) {
	f, d, ref := subtaskSession(t)
	p := getRecord(t, d, ref, "", 0)
	want := []string{
		"|text/user:look around",
		"|text/assistant:delegating",
		"|tool/assistant:call_task:completed",
		"call_task|text/user:go look",
		"call_task|tool/assistant:call_c1:completed",
		"call_task|text/assistant:found",
		"|text/assistant:it found it",
	}
	if got := withParents(p); !eqStrings(got, want) {
		t.Fatalf("record = %q\nwant %q", got, want)
	}
	if j := mustJSON(t, p); strings.Contains(j, "LEAK") || strings.Contains(j, "ses_child") {
		t.Errorf("the page carries a subtask part, a tool's metadata or the child's id: %s", j)
	}
	_ = f
}

// Paging forward at any size, and backward at any size, shows the same entries
// once and in order, with a page ending inside a sub-task.
func TestRecordSubtask_PagingInsideASubtask(t *testing.T) {
	f, d, ref := subtaskSession(t)
	want := withParents(getRecord(t, d, ref, "", 0))
	for _, limit := range []int{1, 2, 3, 4, 50} {
		if got := pageForward(t, f, d, ref, limit); !eqStrings(got, want) {
			t.Fatalf("forward at %d: %q\nwant %q", limit, got, want)
		}
	}
	for _, limit := range []int{1, 2, 3, 50} {
		pg := getRecord(t, d, ref, "", limit)
		pages := []fleet.RecordPage{pg}
		for n := 0; pg.HasOlder != nil && *pg.HasOlder; n++ {
			if n > 100 {
				t.Fatalf("limit %d: paging back does not end", limit)
			}
			pg = getBefore(t, d, ref, pg.Prev, limit)
			pages = append(pages, pg)
		}
		var got []string
		for i := len(pages) - 1; i >= 0; i-- {
			got = append(got, withParents(pages[i])...)
		}
		if !eqStrings(got, want) {
			t.Fatalf("backward at %d: %q\nwant %q", limit, got, want)
		}
	}
}

// A call that is still running goes out running, its sub-task's entries follow as the
// child writes them, and when it finishes the same call goes out again complete — by
// the same id — after what is left of the child, once.
func TestRecordSubtask_ARunningCallStreamsItsSubtask(t *testing.T) {
	f, d, ref := newRecordSession(t)
	addChild(f, ref.ID, "ses_child")
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 0, rTool("call_task", "task", rTaskRunning("ses_child", 3))))
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 0, rSettled("one", 6, 7), rTool("call_c1", "read", rRunning(map[string]any{"path": "/f"}, 8))))

	p1 := getRecord(t, d, ref, "", 0)
	want1 := []string{
		"|text/user:go",
		"|tool/assistant:call_task:running",
		"call_task|text/user:go look",
		"call_task|text/assistant:one",
		"call_task|tool/assistant:call_c1:running",
	}
	if got := withParents(p1); !eqStrings(got, want1) {
		t.Fatalf("first read = %q\nwant %q", got, want1)
	}
	// Nothing new: nothing is sent.
	if got := getRecord(t, d, ref, p1.Next, 0); len(got.Messages) != 0 {
		t.Fatalf("an unchanged record sent %q", withParents(got))
	}

	// The child goes on: its call completes and it writes more.
	f.mu.Lock()
	f.messages["ses_child"] = nil
	f.mu.Unlock()
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 20, rSettled("one", 6, 7),
		rTool("call_c1", "read", rDone(map[string]any{"path": "/f"}, "contents", 8, 9)), rSettled("two", 10, 11)))
	p2 := getRecord(t, d, ref, p1.Next, 0)
	want2 := []string{
		"call_task|tool/assistant:call_c1:completed",
		"call_task|text/assistant:two",
	}
	if got := withParents(p2); !eqStrings(got, want2) {
		t.Fatalf("second read = %q\nwant %q", got, want2)
	}

	// The call itself finishes.
	f.mu.Lock()
	f.messages[ref.ID] = nil
	f.mu.Unlock()
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40, rTool("call_task", "task", rTaskDone("ses_child", 3, 30)), rSettled("done", 31, 32)))
	p3 := getRecord(t, d, ref, p2.Next, 0)
	want3 := []string{
		"|tool/assistant:call_task:completed",
		"|text/assistant:done",
	}
	if got := withParents(p3); !eqStrings(got, want3) {
		t.Fatalf("third read = %q\nwant %q", got, want3)
	}
	if p3.Messages[0].Tool.Result != "the sub-agent's final words" {
		t.Errorf("the completed call = %+v", p3.Messages[0].Tool)
	}
	if got := getRecord(t, d, ref, p3.Next, 0); len(got.Messages) != 0 {
		t.Fatalf("a finished record sent %q", withParents(got))
	}
}

// The id in a call's metadata is only a claim: a session that does not name this one
// as its parent is not read, and a session that is gone has nothing under its call.
func TestRecordSubtask_ALinkThatDoesNotCheckOutIsNotRead(t *testing.T) {
	f, d, ref := newRecordSession(t)
	other := createOne(t, d, "/work/y", "k2")
	f.mu.Lock()
	f.sessions["ses_other_child"] = wireSession{ID: "ses_other_child", ParentID: other.ID, Time: wireTime{Created: 1}}
	f.mu.Unlock()
	f.addMessage("ses_other_child", tUser("msg_x", 1, "SECRET-of-another-session"))
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 9,
		rTool("call_1", "task", rTaskDone("ses_other_child", 3, 4)),
		rTool("call_2", "task", rTaskDone("ses_gone", 5, 6)),
		rTool("call_3", "task", rDone(map[string]any{}, "no metadata", 7, 8))))

	p := getRecord(t, d, ref, "", 0)
	want := []string{"|text/user:go", "|tool/assistant:call_1:completed", "|tool/assistant:call_2:completed", "|tool/assistant:call_3:completed"}
	if got := withParents(p); !eqStrings(got, want) {
		t.Fatalf("record = %q\nwant %q", got, want)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if strings.Contains(r.path, "ses_other_child/message") {
			t.Errorf("the reader read the messages of a session that is not this one's sub-task: %s", r.path)
		}
	}
}

// A sub-task that starts its own is read in turn, each entry carrying the id of the
// call it was made inside; below recordMaxDepth levels a call has no entries.
func TestRecordSubtask_NestsAndStopsAtTheDepthCap(t *testing.T) {
	f, d, ref := newRecordSession(t)
	chain := []string{ref.ID}
	for i := 1; i <= recordMaxDepth+1; i++ {
		chain = append(chain, fmt.Sprintf("ses_l%d", i))
	}
	for i := 1; i < len(chain); i++ {
		addChild(f, chain[i-1], chain[i])
	}
	for i, s := range chain {
		f.addMessage(s, tUser(fmt.Sprintf("msg_u%d", i), int64(10+i), fmt.Sprintf("level %d", i)))
		parts := []map[string]any{}
		if i+1 < len(chain) {
			parts = append(parts, rTool(fmt.Sprintf("call_%d", i+1), "task", rTaskDone(chain[i+1], 3, 4)))
		}
		f.addMessage(s, tAsst(fmt.Sprintf("msg_a%d", i), int64(20+i), int64(30+i), parts...))
	}
	var want []string
	parent := ""
	for i := 0; i <= recordMaxDepth; i++ {
		want = append(want, parent+"|text/user:level "+fmt.Sprint(i))
		want = append(want, fmt.Sprintf("%s|tool/assistant:call_%d:completed", parent, i+1))
		parent = fmt.Sprintf("call_%d", i+1)
	}
	// the deepest level read holds a call whose own session is not read
	if got := withParents(getRecord(t, d, ref, "", 0)); !eqStrings(got, want) {
		t.Fatalf("record = %q\nwant %q", got, want)
	}
	for _, limit := range []int{1, 2, 3} {
		if got := pageForward(t, f, d, ref, limit); !eqStrings(got, want) {
			t.Fatalf("forward at %d: %q\nwant %q", limit, got, want)
		}
	}
}

// A sub-task's images have no reference: the media read does not follow a sub-task.
func TestRecordSubtask_ImagesInASubtaskAreLeftOut(t *testing.T) {
	f, d, ref := newRecordSession(t)
	addChild(f, ref.ID, "ses_child")
	_, png := pngData()
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 9, rTool("call_task", "task", rTaskDone("ses_child", 3, 4))))
	f.addMessage("ses_child", map[string]any{
		"info":  map[string]any{"id": "msg_cu1", "role": "user", "time": map[string]any{"created": 5}},
		"parts": []any{tText("look"), rFile("image/png", png)},
	})
	got := withParents(getRecord(t, d, ref, "", 0))
	want := []string{"|text/user:go", "|tool/assistant:call_task:completed", "call_task|text/user:look"}
	if !eqStrings(got, want) {
		t.Fatalf("record = %q\nwant %q", got, want)
	}
}

// What a client may present as a cursor: a position inside a sub-task, as the reader
// issued it; never one that is nested deeper than the reader reads or holds more
// running calls than it carries.
func TestRecordSubtask_RefusesACursorItCouldNotHaveIssued(t *testing.T) {
	f, d, ref := newRecordSession(t)
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	sc := recordScope{session: ref.ID, created: f.sessions[ref.ID].Time.Created}
	deep := &recordCursor{M: "m", P: -1}
	for i := 0; i < recordMaxDepth; i++ {
		deep = &recordCursor{M: "m", P: 0, X: deep}
	}
	many := recordCursor{M: "m", P: 0}
	for i := 0; i <= recordMaxPending; i++ {
		many.W = append(many.W, recordPending{ID: fmt.Sprint("c", i)})
	}
	for name, c := range map[string]recordCursor{
		"too deep":                 {M: "m", P: 0, X: deep},
		"too many calls":           many,
		"a position of no message": {M: "m", P: 0, X: &recordCursor{P: -1}},
	} {
		_, err := d.Record(context.Background(), fleet.RequestFrom(fleet.Caller{}), ref, fleet.RecordQuery{Since: c.encode(sc)})
		if err == nil || errors.Is(err, fleet.ErrAmbiguousTarget) {
			t.Errorf("%s: err = %v, want a plain invalid-cursor error", name, err)
		}
	}
}

// A child session growing under a running call is the growth of the record that
// holds the call: the parent's record event follows, with a cursor that moved.
func TestRecordSubtask_ChildGrowthSignalsTheParentsRecord(t *testing.T) {
	f, d, ref := newRecordSession(t)
	addChild(f, ref.ID, "ses_child")
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 0, rTool("call_task", "task", rTaskRunning("ses_child", 3))))
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 0, rSettled("one", 6, 7)))
	// A read is what learns whose sub-task the session is.
	head := getRecord(t, d, ref, "", 0)

	s := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })
	f.emit(growthHint("message.part.updated", ref.ID))
	first := recordPayload(t, next(t, s))
	if first.Cursor != head.Next {
		t.Fatalf("the head the stream reports = %q, the route's = %q", first.Cursor, head.Next)
	}

	f.addMessage("ses_child", tAsst("msg_ca2", 8, 0, rSettled("two", 9, 10), rSettled("three", 11, 12)))
	f.emit(growthHint("message.part.updated", "ses_child"))
	p := recordPayload(t, next(t, s))
	if p.Ref.ID != ref.ID || p.Cursor == first.Cursor {
		t.Fatalf("event = %+v; want the parent's, with a cursor that moved from %q", p, first.Cursor)
	}
	got := getRecord(t, d, ref, first.Cursor, 0)
	if want := []string{"call_task|text/assistant:two", "call_task|text/assistant:three"}; !eqStrings(withParents(got), want) {
		t.Fatalf("from the first cursor: %q, want %q", withParents(got), want)
	}
}
