//go:build unix

package opencode

import (
	"context"
	"testing"
	"time"
)

// muster #698: this part's clauses against a REAL 2.x server. The prompt path
// (sendPrompt's 2.x branch and applyPromptState) is what the stand-in tests in
// wire2_prompt_test.go pin down shape by shape; here the SAME path is pointed at
// a real server, so the routes and bodies this part sends are proven against the
// artifact and not only against our reading of the ADR.
//
// It is opt-in and skips cleanly, exactly as the probes and the launch tests do:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
//
// Two shapes the ADR names are NOT measured by the probe (they are skipped in
// testdata/v2): the instruction entry's own read-back, and the interrupt's
// response body. The tests below say which of their assertions rest on a
// measured shape and which on the ADR alone, so a red here is not mistaken for a
// bad test.

// v2PromptServer is the raw-call view of the started runtime: the driver-started
// server helpers (v2OK, v2Poll, v2Call, v2Create2x, v2WaitIdle2x) take a *server,
// and a shared server pointed at the runtime is all they need.
func v2PromptServer(r *v2Runtime) *server {
	return &server{baseURL: r.base, username: v2User, password: v2Password}
}

// v2PromptDriver points the driver at the runtime on the 2.x wire, in shared mode.
func v2PromptDriver(t *testing.T, r *v2Runtime) *Driver {
	t.Helper()
	d, err := New(context.Background(), "test-machine",
		WithBaseURL(r.base),
		WithCredential(v2User, v2Password),
		withSharedWire2(),
		withStatusTTL(0, 0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.stopFeeds)
	return d
}

// v2FirstAgent is the name of the first agent the runtime lists, so the test does
// not assume a particular built-in agent exists.
func v2FirstAgent(t *testing.T, raw []byte) string {
	t.Helper()
	for _, e := range v2Array(raw) {
		if m, ok := e.(map[string]any); ok {
			if n, ok := m["name"].(string); ok && n != "" {
				return n
			}
		}
	}
	return ""
}

// TestV2Wire_PromptSetsTheAgentAndRunsTheTurn proves this part's prompt path end
// to end on a real 2.x server: sendPrompt sets the session's agent, then sends the
// flat `{text}` prompt on `/api/session/{id}/prompt`, and the turn runs to idle.
//
// The agent's landing on the session is a MEASURED shape (GET /api/session/{id}
// carries `agent`; docs/adr/575 §3). The turn running proves the flattened body
// and the `prompt_async` → `prompt` move were accepted by the real route.
func TestV2Wire_PromptSetsTheAgentAndRunsTheTurn(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)
	r := startV2(t, stub, v2Opts{bin: bin})
	if _, ok := r.ready(60 * time.Second); !ok {
		t.Fatalf("the real 2.x server did not become ready; log:\n%s", readLog(r.log))
	}
	srv := v2PromptServer(r)
	d := v2PromptDriver(t, r)
	ctx := context.Background()

	id := v2Create2x(t, srv, r.work)
	agent := v2FirstAgent(t, v2OK(t, srv, "GET", "/api/agent", nil))
	if agent == "" {
		t.Fatal("the runtime listed no agent, so the session-state set has nothing to name")
	}

	// Set the agent, put the context entry, then prompt — all on the driver's own
	// 2.x path.
	if err := d.sendPrompt(ctx, d.shared, id, "hello", agent, "you are a coder"); err != nil {
		t.Fatalf("sendPrompt through the seam: %v", err)
	}

	back, _ := jsonGet(v2OK(t, srv, "GET", "/api/session/"+id, nil), "data").(map[string]any)
	if back["agent"] != agent {
		t.Errorf("the session's agent = %v, want %q (the agent route did not make it session state)", back["agent"], agent)
	}

	// The prompt was accepted and the turn ends.
	v2WaitIdle2x(t, srv, id, 90*time.Second)
}

// TestV2Wire_PromptContextEntryIsSetAndCleared drives the context half of the
// exception. It reads the instruction entry back through the ADR's route, which
// the probe did not measure, so it skips that half rather than failing when the
// binary serves the entry list elsewhere.
func TestV2Wire_PromptContextEntryIsSetAndCleared(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)
	r := startV2(t, stub, v2Opts{bin: bin})
	if _, ok := r.ready(60 * time.Second); !ok {
		t.Fatalf("the real 2.x server did not become ready; log:\n%s", readLog(r.log))
	}
	srv := v2PromptServer(r)
	d := v2PromptDriver(t, r)
	ctx := context.Background()

	id := v2Create2x(t, srv, r.work)

	if err := d.sendPrompt(ctx, d.shared, id, "with context", "", "you are a coder"); err != nil {
		t.Fatalf("sendPrompt with a context: %v", err)
	}
	if !v2ContextEntryPresent(t, srv, id) {
		t.Errorf("the context instruction entry is not there after a prompt that carried a context")
	}

	// A prompt that carries no context clears the entry, so it does not last onto
	// later prompts (docs/adr/575 §3).
	if err := d.sendPrompt(ctx, d.shared, id, "without context", "", ""); err != nil {
		t.Fatalf("sendPrompt with no context: %v", err)
	}
	if v2ContextEntryPresent(t, srv, id) {
		t.Errorf("the context instruction entry outlived a prompt that carried none")
	}
}

// v2ContextEntryPresent reads the session's instruction entries from the ADR's
// route and reports whether one is keyed `context`. The route is the ADR's, not a
// measured shape: an answer that is not the entry list skips, because a red here
// would be the test's own guess and not the driver's work.
func v2ContextEntryPresent(t *testing.T, srv *server, id string) bool {
	t.Helper()
	code, raw, err := v2Call(srv, "GET", "/api/experimental/session/"+id+"/instructions/entries", nil)
	if err != nil {
		t.Fatalf("GET the instruction entries: %v", err)
	}
	if code == 404 {
		t.Skipf("the binary does not serve the entry list under the ADR path /api/experimental/session/{id}/instructions/entries; the entry's persistence is not asserted here")
	}
	if code/100 != 2 {
		t.Skipf("the entry list answered %d %s; the ADR names the route but not the answer's shape", code, truncate(raw, 200))
	}
	for _, e := range v2Array(raw) {
		switch v := e.(type) {
		case string:
			if v == instructionKey {
				return true
			}
		case map[string]any:
			for _, f := range []string{"key", "name", "id"} {
				if v[f] == instructionKey {
					return true
				}
			}
		}
	}
	return false
}

// TestV2Wire_InterruptStopsARunningTurn drives the abort route: the driver asks
// its 1.x `/session/{id}/abort` and the seam asks the real `/api/session/{id}/interrupt`.
// The turn is a slow one the stub holds open, so the abort has something to stop.
func TestV2Wire_InterruptStopsARunningTurn(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)
	r := startV2(t, stub, v2Opts{bin: bin})
	if _, ok := r.ready(60 * time.Second); !ok {
		t.Fatalf("the real 2.x server did not become ready; log:\n%s", readLog(r.log))
	}
	srv := v2PromptServer(r)
	d := v2PromptDriver(t, r)
	ctx := context.Background()

	id := v2Create2x(t, srv, r.work)
	// SLOW holds the stub open for half a minute, so the turn is still running when
	// the abort arrives.
	if err := d.sendPrompt(ctx, d.shared, id, "SLOW", "", ""); err != nil {
		t.Fatalf("sendPrompt: %v", err)
	}
	v2Poll(t, srv, "/api/session/active", 30*time.Second, func(raw []byte) bool {
		_, running := jsonGet(raw, "data", id).(map[string]any)
		return running
	})

	// While it runs, the driver's status read must see it busy.
	var st statusMap
	if err := d.do(ctx, d.shared, "GET", "/session/status", nil, &st); err != nil {
		t.Fatalf("status read through the seam while running: %v", err)
	}
	if ws, ok := st[id]; !ok || ws.Type == "idle" {
		t.Errorf("the status map reports %v for a running session", st[id])
	}

	// The driver's own abort request, moved onto 2.x's interrupt by the seam. The
	// interrupt's response body is not measured, so this asserts only that the
	// request succeeded and the turn then stops.
	if err := d.do(ctx, d.shared, "POST", "/session/"+id+"/abort", nil, nil); err != nil {
		t.Fatalf("abort through the seam: %v", err)
	}
	v2Poll(t, srv, "/api/session/active", 30*time.Second, func(raw []byte) bool {
		_, running := jsonGet(raw, "data", id).(map[string]any)
		return !running
	})
}

// TestV2Wire_DeleteRemovesTheSession is the delete route's gated test. The route
// itself is #696's (wire2_session.go registers DELETE /session/:id); comment 2 on
// #698 hands this part its proof against a real server. The driver asks the 1.x
// DELETE, the seam moves it to 2.x, and the session is gone when read back.
func TestV2Wire_DeleteRemovesTheSession(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)
	r := startV2(t, stub, v2Opts{bin: bin})
	if _, ok := r.ready(60 * time.Second); !ok {
		t.Fatalf("the real 2.x server did not become ready; log:\n%s", readLog(r.log))
	}
	srv := v2PromptServer(r)
	d := v2PromptDriver(t, r)
	ctx := context.Background()

	id := v2Create2x(t, srv, r.work)
	if err := d.do(ctx, d.shared, "DELETE", "/session/"+id, nil, nil); err != nil {
		t.Fatalf("delete through the seam: %v", err)
	}
	code, raw, err := v2Call(srv, "GET", "/api/session/"+id, nil)
	if err != nil {
		t.Fatalf("read back after delete: %v", err)
	}
	if code != 404 {
		t.Errorf("the deleted session read back %d %s, want 404", code, truncate(raw, 200))
	}
}

// NOTE: the parent-busy clause is exercised by the stand-in tests
// (TestWire2ReadState_AParentWithARunningSubagentReadsBusy and
// TestWire2IdleNow_AParentWithARunningSubagentIsNotIdle). Running it against a real
// server needs a real subagent session, whose record the probe cannot produce
// (docs/adr/575 §3, dispatch: "a subtask is a child session created with parentID
// ... not measured"); that belongs with the transcript part (#699) and the event
// part (#700), which own the child record.
