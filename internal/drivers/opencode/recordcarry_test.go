package opencode

import (
	"encoding/base64"
	"fmt"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// A call the translator carries past its finished message (muster #699).
//
// On the 2.x wire the runtime stamps a delegated sub-task's call completed the moment
// it hands the work off, and it finishes the parent's message then. So the record
// meets an OPEN `task` call inside a message the runtime has already finished — the
// shape a remnant has, which is otherwise closed as interrupted. The translator marks
// such a call (`state.background`), and the record CARRIES it past its message until
// the child reports back. These fixtures are 1.x-shaped, as in record_test.go:
// rTaskOpen is rTaskRunning with the translator's mark.

// rTaskOpen is a `task` call the translator holds running because the child has not
// reported back yet: its state carries the private `background` mark (muster #699).
func rTaskOpen(child string, start int64) map[string]any {
	st := rTaskRunning(child, start)
	st["background"] = true
	return st
}

// carrySession is a parent with one finished assistant message holding a marked,
// still-open `task` call, and a child session that has answered once.
func carrySession(t *testing.T) (*fakeServer, *Driver, fleet.SessionRef) {
	t.Helper()
	f, d, ref := newRecordSession(t)
	addChild(f, ref.ID, "ses_child")
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40, rTool("call_task", "task", rTaskOpen("ses_child", 3))))
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 0, rSettled("one", 6, 7)))
	return f, d, ref
}

// A marked call in a finished message reads running, not interrupted; the cursor
// names its message and place; a later read resolves it to the same call, complete,
// with the same tool.id, ahead of what is new — and the child's remaining entries go
// out once, never twice (muster #699, the oracle: conds 1, 2 and 4).
func TestRecordCarry_AnOpenMarkedCallSurvivesItsFinishedMessage(t *testing.T) {
	f, d, ref := carrySession(t)

	p1 := getRecord(t, d, ref, "", 0)
	want1 := []string{
		"|text/user:go",
		"|tool/assistant:call_task:running",
		"call_task|text/user:go look",
		"call_task|text/assistant:one",
	}
	if got := withParents(p1); !eqStrings(got, want1) {
		t.Fatalf("first read = %q\nwant %q", got, want1)
	}
	running := p1.Messages[1]
	if running.Tool.Result != "" {
		t.Errorf("a running carried call carries a result: %+v", running.Tool)
	}

	// The carried call is named in the cursor: its call id, its message, and how far
	// into the call's child the read has gone (cond 2).
	sc := recordScope{session: ref.ID, created: f.sessions[ref.ID].Time.Created}
	cur, err := readRecordCursor(p1.Next, sc)
	if err != nil {
		t.Fatalf("the cursor the read issued did not decode: %v", err)
	}
	if len(cur.W) != 1 || cur.W[0].ID != "call_task" || cur.W[0].Msg != "msg_a1" || cur.W[0].X == nil {
		t.Fatalf("the carried call in the cursor = %+v", cur.W)
	}

	// Polling while the child works: nothing new.
	if got := getRecord(t, d, ref, p1.Next, 0); len(got.Messages) != 0 {
		t.Fatalf("a poll while the child works sent %q", withParents(got))
	}

	// The child goes on: its next entry goes out under the still-running call.
	f.mu.Lock()
	f.messages["ses_child"] = nil
	f.mu.Unlock()
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 0, rSettled("one", 6, 7), rSettled("two", 8, 9)))
	p2 := getRecord(t, d, ref, p1.Next, 0)
	if got, want := withParents(p2), []string{"call_task|text/assistant:two"}; !eqStrings(got, want) {
		t.Fatalf("while the child worked = %q\nwant %q", got, want)
	}

	// The result arrives. The same call goes out complete, by the same id, ahead of
	// what is new, and the child's remaining entry follows it (cond 4).
	f.mu.Lock()
	f.messages["ses_child"] = nil
	f.mu.Unlock()
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 20, rSettled("one", 6, 7), rSettled("two", 8, 9), rSettled("three", 10, 11)))
	f.deleteMessage(ref.ID, "msg_a1")
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40, rTool("call_task", "task", rTaskDone("ses_child", 3, 30))))
	f.addMessage(ref.ID, tUser("msg_u2", 50, "next"))
	p3 := getRecord(t, d, ref, p2.Next, 0)
	want3 := []string{
		"|tool/assistant:call_task:completed",
		"call_task|text/assistant:three",
		"|text/user:next",
	}
	if got := withParents(p3); !eqStrings(got, want3) {
		t.Fatalf("after the result = %q\nwant %q", got, want3)
	}
	done := p3.Messages[0]
	if done.Tool.ID != running.Tool.ID || done.Tool.Result != "the sub-agent's final words" || !done.At.Equal(running.At) {
		t.Errorf("the completed call = %+v; want the running call %+v with the result", done, running)
	}

	// Nothing was sent twice: the child's entries stop at "three".
	if rest := getRecord(t, d, ref, p3.Next, 0); len(rest.Messages) != 0 {
		t.Fatalf("a finished record sent %q", withParents(rest))
	}
}

// The cursor bounds the calls it carries whether or not they are carried past their
// message, and a cursor naming more than the reader carries could not have been
// issued (muster #699, cond 2).
func TestRecordCarry_TheCursorBoundsCarriedCalls(t *testing.T) {
	sc := recordScope{session: "ses_x", created: 5}
	with := func(n int) recordCursor {
		c := recordCursor{M: "m", P: 0}
		for i := 0; i < n; i++ {
			c.W = append(c.W, recordPending{ID: fmt.Sprintf("c%d", i), Msg: "m"})
		}
		return c
	}
	most := with(recordMaxPending)
	if !validRecordCursor(&most) || pendingCount(&most) != recordMaxPending {
		t.Fatalf("a cursor with %d carried calls is not valid", recordMaxPending)
	}
	if _, err := readRecordCursor(most.encode(sc), sc); err != nil {
		t.Fatalf("a cursor with %d carried calls did not decode: %v", recordMaxPending, err)
	}
	tooMany := with(recordMaxPending + 1)
	if validRecordCursor(&tooMany) {
		t.Fatal("a cursor with more carried calls than the reader carries is valid")
	}
	if _, err := readRecordCursor(tooMany.encode(sc), sc); err == nil {
		t.Fatal("a cursor with too many carried calls decoded")
	}
}

// Only a call the translator marked is carried: a plain unfinished call in a
// finished message is an interrupted remnant, exactly as before (muster #699, cond
// 1), while the marked one beside it reads running.
func TestRecordCarry_OnlyAMarkedCallIsCarried(t *testing.T) {
	f, d, ref := newRecordSession(t)
	addChild(f, ref.ID, "ses_child")
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40,
		rTool("call_task", "task", rTaskOpen("ses_child", 3)),
		rTool("call_plain", "bash", rRunning(map[string]any{"command": "x"}, 5))))
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 0, rSettled("one", 6, 7)))

	p := getRecord(t, d, ref, "", 0)
	want := []string{
		"|text/user:go",
		"|tool/assistant:call_task:running",
		"call_task|text/user:go look",
		"call_task|text/assistant:one",
		"|tool/assistant:call_plain:error",
	}
	if got := withParents(p); !eqStrings(got, want) {
		t.Fatalf("record = %q\nwant %q", got, want)
	}
}

// A cursor issued before the carried-call mark existed still decodes and means the
// same: a running call of the cursor's own message, resolved the way it always was
// (muster #699, cond 1).
func TestRecordCarry_ACursorFromBeforeTheMarkStillDecodes(t *testing.T) {
	sc := recordScope{session: "ses_x", created: 7}
	// Exactly the bytes the reader issued before the mark: a running call with no
	// message named.
	old := fmt.Sprintf(`{"v":%q,"s":%q,"c":%d,"m":"msg_x","p":0,"w":[{"i":"call_1"}]}`,
		recordCursorVersion, sc.session, sc.created)
	cur, err := readRecordCursor(base64.RawURLEncoding.EncodeToString([]byte(old)), sc)
	if err != nil {
		t.Fatalf("a cursor from before the change did not decode: %v", err)
	}
	if len(cur.W) != 1 || cur.W[0].ID != "call_1" || cur.W[0].Msg != "" {
		t.Fatalf("the decoded cursor = %+v, want the same call and no carried message", cur.W)
	}
}

// The read window keeps the OLDEST carried call's message, not only the cursor's
// own: with the record moved on past the first tail window, a `since` read still
// resolves a call whose message the newest window no longer holds (muster #699,
// cond 3).
func TestRecordCarry_TheWindowKeepsTheCarriedCallsMessage(t *testing.T) {
	f, d, ref := carrySession(t)
	p1 := getRecord(t, d, ref, "", 0) // the running call, the child's "one"

	// The parent moves on far past its first message, well past the first tail
	// window the driver asks the runtime for (turnsWindowStart).
	f.mu.Lock()
	f.messages[ref.ID] = nil
	f.mu.Unlock()
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40, rTool("call_task", "task", rTaskDone("ses_child", 3, 30))))
	for i := 0; i < 40; i++ {
		f.addMessage(ref.ID, tUser(fmt.Sprintf("msg_l%02d", i), int64(100+i), fmt.Sprintf("later %d", i)))
	}
	f.mu.Lock()
	f.messages["ses_child"] = nil
	f.mu.Unlock()
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 20, rSettled("one", 6, 7)))

	p2 := getRecord(t, d, ref, p1.Next, 0)
	if len(p2.Messages) == 0 || shape(p2.Messages[0]) != "tool/assistant:call_task:completed" {
		t.Fatalf("the carried call's result was not resolved from beyond the tail window: %q", shapes(p2))
	}
}

// A carried call whose child can no longer report — its session is gone, or it named
// none — ends as an interrupted call and is let go, never carried for ever (muster
// #699, cond 5).
func TestRecordCarry_ACallWhoseChildCannotReportEndsInterrupted(t *testing.T) {
	f, d, ref := newRecordSession(t)
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	// A call naming a session that does not exist: it can never report.
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40, rTool("call_task", "task", rTaskOpen("ses_gone", 3))))

	p1 := getRecord(t, d, ref, "", 0)
	if got, want := withParents(p1), []string{"|text/user:go", "|tool/assistant:call_task:running"}; !eqStrings(got, want) {
		t.Fatalf("first read = %q\nwant %q", got, want)
	}
	p2 := getRecord(t, d, ref, p1.Next, 0)
	if got, want := shapes(p2), []string{"tool/assistant:call_task:error"}; !eqStrings(got, want) {
		t.Fatalf("a call whose child is gone = %q\nwant %q", got, want)
	}
	if rest := getRecord(t, d, ref, p2.Next, 0); len(rest.Messages) != 0 {
		t.Fatalf("the dropped call came back: %q", shapes(rest))
	}
}

// pageBackward reads a whole record from its newest page back to its first, at a
// page size, and returns every entry oldest first.
func pageBackward(t *testing.T, d *Driver, ref fleet.SessionRef, limit int) []string {
	t.Helper()
	pg := getRecord(t, d, ref, "", limit)
	pages := []fleet.RecordPage{pg}
	for n := 0; pg.HasOlder != nil && *pg.HasOlder; n++ {
		if n > 400 {
			t.Fatalf("limit %d: paging back does not end", limit)
		}
		pg = getBefore(t, d, ref, pg.Prev, limit)
		pages = append(pages, pg)
	}
	var got []string
	for i := len(pages) - 1; i >= 0; i-- {
		got = append(got, withParents(pages[i])...)
	}
	return got
}

// A backward page keeps its rule: a call that has its result is served complete, not
// again as running, however the page is cut — and while the call is open it is
// running, once (muster #699, cond 7).
func TestRecordCarry_BackwardPagesNeverShowAResultAsRunning(t *testing.T) {
	f, d, ref := newRecordSession(t)
	addChild(f, ref.ID, "ses_child")
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40, rTool("call_task", "task", rTaskOpen("ses_child", 3))))
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 0, rSettled("one", 6, 7)))
	f.addMessage(ref.ID, tUser("msg_u2", 50, "next"))

	// Open: the call is running, at its place, once, with the child's entry.
	openWant := []string{
		"|text/user:go",
		"|tool/assistant:call_task:running",
		"call_task|text/user:go look",
		"call_task|text/assistant:one",
		"|text/user:next",
	}
	// With the result: the same call is complete, once, never running.
	doneWant := []string{
		"|text/user:go",
		"|tool/assistant:call_task:completed",
		"call_task|text/user:go look",
		"call_task|text/assistant:one",
		"|text/user:next",
	}
	for _, limit := range []int{1, 2, 3, 7, 100} {
		if got := pageBackward(t, d, ref, limit); !eqStrings(got, openWant) {
			t.Fatalf("limit %d, while open: %q\nwant %q", limit, got, openWant)
		}
	}

	// The result arrives.
	f.mu.Lock()
	f.messages["ses_child"] = nil
	f.messages[ref.ID] = nil
	f.mu.Unlock()
	f.addMessage("ses_child", tUser("msg_cu1", 4, "go look"))
	f.addMessage("ses_child", tAsst("msg_ca1", 5, 20, rSettled("one", 6, 7)))
	f.addMessage(ref.ID, tUser("msg_u1", 1, "go"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 40, rTool("call_task", "task", rTaskDone("ses_child", 3, 30))))
	f.addMessage(ref.ID, tUser("msg_u2", 50, "next"))

	for _, limit := range []int{1, 2, 3, 7, 100} {
		if got := pageBackward(t, d, ref, limit); !eqStrings(got, doneWant) {
			t.Fatalf("limit %d, with the result: %q\nwant %q", limit, got, doneWant)
		}
	}
}
