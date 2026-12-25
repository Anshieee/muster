//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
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
// What each test rests on was measured on 2.6.6 (the rework's own run): the
// agent's prompt and the context text both reach the model's system message, the
// context wrapped as `<context key="context">…</context>`; the instruction entry
// reads back as `{"data":[{"key":"context","value":"…"}]}`, and any other answer
// FAILS here rather than skipping; a prompt that carries no context clears the
// entry and tells the model to disregard it; and the interrupt answers the
// recorded fixture's 200 `{"interrupted":true}` (testdata/v2/abort.json).
//
// The model recorder (v2RecModel, below) is this file's own, so no other part's
// test file changes. It stands in for the model provider and records the message
// the runtime sends it; the same stub also answers the `subagent` call the busy
// test needs.

// ---- the recording model provider ---------------------------------------------

// v2RecModel is an OpenAI-compatible chat-completions endpoint on loopback that
// records what the runtime sends it and answers by a marker in the last user
// message:
//
//	SUBAGENT:<json>  a `subagent` tool call whose arguments are <json>, so the
//	                 runtime delegates to a child session (whose own prompt comes
//	                 from the arguments) — only when no tool result has come back
//	SLOW             one word every 500 ms for half a minute, so a turn stays open
//	anything else    the text "done ok"
//
// A request that carries a tool result gets the text answer, as with a real model.
type v2RecModel struct {
	*httptest.Server
	mu   sync.Mutex
	seen []v2RecRequest
}

// v2RecRequest is one request the runtime made to the model, kept for the
// assertions: the joined system messages, every message joined, the last user
// text (the marker carrier), whether a tool result was present, and the
// top-level `reasoning_effort` the provider was given (muster #710) — empty when
// the request carried none, which is the control the effort test reads against.
type v2RecRequest struct {
	system    string
	all       string
	last      string
	toolRes   bool
	reasoning string
}

func newV2RecModel(t *testing.T) *v2RecModel {
	t.Helper()
	m := &v2RecModel{}
	m.Server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.Close)
	return m
}

func (m *v2RecModel) note(req v2RecRequest) {
	m.mu.Lock()
	m.seen = append(m.seen, req)
	m.mu.Unlock()
}

func (m *v2RecModel) snapshot() []v2RecRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]v2RecRequest(nil), m.seen...)
}

// waitFor polls until a recorded request satisfies ok, or the limit runs out.
// what names the request being waited for in the failure.
func (m *v2RecModel) waitFor(t *testing.T, limit time.Duration, what string, ok func(v2RecRequest) bool) v2RecRequest {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		for _, req := range m.snapshot() {
			if ok(req) {
				return req
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the model was never sent %s in %s; it saw %d request(s):\n%s",
				what, limit, len(m.snapshot()), m.dump())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// dump renders every recorded request, trimmed, for a failure message.
func (m *v2RecModel) dump() string {
	var b strings.Builder
	for i, req := range m.snapshot() {
		fmt.Fprintf(&b, "#%d tool_result=%v reasoning_effort=%q\n  system: %s\n  all: %s\n",
			i, req.toolRes, req.reasoning, truncate([]byte(req.system), 400), truncate([]byte(req.all), 600))
	}
	return b.String()
}

func (m *v2RecModel) handle(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		// muster #710: the effort the runtime applied, top-level beside model and
		// messages. Absent or JSON null both land as "" — either way, no effort.
		ReasoningEffort string `json:"reasoning_effort"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	var system, all, last string
	hasToolResult := false
	for _, msg := range body.Messages {
		text := v2RecText(msg.Content)
		all += text + "\n"
		switch msg.Role {
		case "system":
			system += text + "\n"
		case "tool":
			hasToolResult = true
		case "user":
			last = text
		}
	}
	m.note(v2RecRequest{system: system, all: all, last: last, toolRes: hasToolResult, reasoning: body.ReasoningEffort})

	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	done := func() {
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}
	chunk := func(delta map[string]any, finish any) bool {
		o := map[string]any{"id": "x", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		raw, _ := json.Marshal(o)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
			return false
		}
		if fl != nil {
			fl.Flush()
		}
		return true
	}

	switch {
	case !hasToolResult && strings.Contains(last, "SUBAGENT:"):
		// The delegation the busy test needs: the runtime runs `subagent` with
		// these arguments, which makes a child session whose own prompt is the
		// arguments' `prompt` (there "SLOW work", so the child's turn stays open).
		spec := strings.TrimSpace(last[strings.Index(last, "SUBAGENT:")+len("SUBAGENT:"):])
		var args any
		_ = json.Unmarshal([]byte(spec), &args)
		raw, _ := json.Marshal(args)
		chunk(map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
			"index": 0, "id": "call_1", "type": "function", "function": map[string]any{"name": "subagent", "arguments": ""}}}}, nil)
		for i := 0; i < len(raw); i += 20 {
			end := i + 20
			if end > len(raw) {
				end = len(raw)
			}
			chunk(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": string(raw[i:end])}}}}, nil)
		}
		chunk(map[string]any{}, "tool_calls")
		done()
	case !hasToolResult && strings.Contains(last, "SLOW"):
		chunk(map[string]any{"role": "assistant", "content": ""}, nil)
		for i := 0; i < 60; i++ {
			if !chunk(map[string]any{"content": fmt.Sprintf("w%d ", i)}, nil) {
				return
			}
			select {
			case <-time.After(500 * time.Millisecond):
			case <-req.Context().Done():
				return
			}
		}
		chunk(map[string]any{}, "stop")
		done()
	default:
		chunk(map[string]any{"role": "assistant", "content": "done"}, nil)
		chunk(map[string]any{"content": " ok"}, nil)
		chunk(map[string]any{}, "stop")
		done()
	}
}

// v2RecText reads a chat message's content, which is a string or a list of parts.
func v2RecText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return ""
}

// v2RecEnv is the environment a driver-started 2.x session needs for the recorder
// to be its model provider. It mirrors v2StubEnv but points at the recorder (the
// stub's own Server cannot be reassigned without leaking its listener). The model
// declares no effort variants.
func v2RecEnv(t *testing.T, rec *v2RecModel) map[string]string {
	t.Helper()
	return v2RecEnvVariants(t, rec, nil)
}

// v2RecEnvVariants is v2RecEnv with the model's reasoning-effort variants
// declared (muster #710). A nil map leaves the key out entirely — the shape that
// makes the runtime auto-generate a set — while an empty map declares the model
// takes none. Each variant's effect comes from its `settings.reasoningEffort`,
// not its id, so the effort test declares e.g. {"high": {"reasoningEffort": "high"}}.
func v2RecEnvVariants(t *testing.T, rec *v2RecModel, variants map[string]any) map[string]string {
	t.Helper()
	model := map[string]any{"name": "m", "tool_call": true,
		"limit": map[string]any{"context": 100000, "output": 4000}}
	if variants != nil {
		model["variants"] = variants
	}
	cfg := map[string]any{
		"provider": map[string]any{"stub": map[string]any{
			"npm": "@ai-sdk/openai-compatible", "name": "stub",
			"options": map[string]any{"baseURL": rec.URL + "/v1", "apiKey": "x"},
			"models":  map[string]any{"m": model},
		}},
		"model": "stub/m", "small_model": "stub/m",
	}
	raw, _ := json.Marshal(cfg)
	return map[string]string{
		"OPENCODE_CONFIG_CONTENT":     string(raw),
		"OPENCODE_DISABLE_AUTOUPDATE": "1",
	}
}

// v2RecEnvTwoProviders is v2RecEnvVariants with a SECOND provider configured
// (both point at the recorder; only `stub` is ever sent a prompt), plus any
// extra configuration keys such as `disabled_providers` (muster #710). It is the
// shape that made a create wait the whole warm-up window: the runtime never
// lists the provider its policy switches off, so a read that waits for "every
// configured provider" waits for one that will never appear.
func v2RecEnvTwoProviders(t *testing.T, rec *v2RecModel, extra map[string]any) map[string]string {
	t.Helper()
	model := map[string]any{"name": "m", "tool_call": true,
		"limit": map[string]any{"context": 100000, "output": 4000}}
	provider := func(name, modelID string, m map[string]any) map[string]any {
		return map[string]any{
			"npm": "@ai-sdk/openai-compatible", "name": name,
			"options": map[string]any{"baseURL": rec.URL + "/v1", "apiKey": "x"},
			"models":  map[string]any{modelID: m},
		}
	}
	cfg := map[string]any{
		"provider": map[string]any{
			"stub":  provider("stub", "m", model),
			"other": provider("other", "n", map[string]any{"name": "n"}),
		},
		"model": "stub/m", "small_model": "stub/m",
	}
	for k, v := range extra {
		cfg[k] = v
	}
	raw, _ := json.Marshal(cfg)
	return map[string]string{
		"OPENCODE_CONFIG_CONTENT":     string(raw),
		"OPENCODE_DISABLE_AUTOUPDATE": "1",
	}
}

// ---- raw-call helpers over an already-started runtime -------------------------

// v2PromptServer is the raw-call view of a directly-started runtime: the helpers
// (v2OK, v2Poll, v2Call, v2Create2x, v2WaitIdle2x) take a *server, and a shared
// server pointed at the runtime is all they need.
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

// v2ActiveIDs reads the runtime's active map: the ids of the sessions it is
// running right now.
func v2ActiveIDs(t *testing.T, srv *server) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	if d, ok := jsonGet(v2OK(t, srv, "GET", "/api/session/active", nil), "data").(map[string]any); ok {
		for id := range d {
			out[id] = true
		}
	}
	return out
}

// ---- 1. the agent and the context reach the model -----------------------------

// TestV2Wire_AgentAndContextReachTheModel proves this part's two session-state
// writes end to end on a real 2.x server: sendPrompt sets the session's agent
// (POST /api/session/{id}/agent) and its context (PUT .../instructions/entries/context),
// then sends the flat `{text}` prompt, and BOTH land in the system message the
// model is given. The server is started THROUGH the driver, so it has cleared
// its configuration window before the agent is asked for (ADR §2) — a raw start
// races that window and lists no agent.
func TestV2Wire_AgentAndContextReachTheModel(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// A persona agent whose prompt is unmistakable, so finding it in the system
	// message is the operator agent's doing and not a default prompt.
	const personaMarker = "PERSONA-PROMPT-MARKER you are the wire2 persona"
	agents := writeAgentsFile(t, `{"agent":{"persona":{"description":"the wire2 persona","mode":"primary","prompt":"`+personaMarker+`"}}}`)

	rec := newV2RecModel(t)
	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(agents))
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "agent and context",
		Env:  v2RecEnv(t, rec),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)

	const contextMarker = "CONTEXT-REACHES-THE-MODEL"
	if err := d.sendPrompt(ctx, srv, id, "hello", "persona", contextMarker, "", ""); err != nil {
		t.Fatalf("sendPrompt through the seam: %v", err)
	}

	// The one request the model gets for this turn carries both session-state
	// writes in its system message.
	req := rec.waitFor(t, 90*time.Second, "the agent's prompt and the context", func(req v2RecRequest) bool {
		return strings.Contains(req.system, personaMarker) && strings.Contains(req.system, contextMarker)
	})
	for _, want := range []string{personaMarker, `<context key="context">`, contextMarker, `</context>`} {
		if !strings.Contains(req.system, want) {
			t.Errorf("the model's system message does not carry %q:\n%s", want, truncate([]byte(req.system), 1500))
		}
	}
}

// ---- 2. a parent whose subagent runs reads busy -------------------------------

// TestV2Wire_BusyWhileASubagentRuns proves the clause #698 owns end to end: while
// a session's subagent runs, the parent reads working and not idle even though the
// parent itself is ABSENT from the runtime's active map (which lists only running
// sessions, ADR §3). The stub answers the first prompt with a `subagent` tool call,
// so the runtime makes a child session whose own turn the stub keeps open; between
// the child appearing and it ending, the parent is away from the map but its
// subagent is running.
//
// The window is real and short (0.2 s to 8.2 s as measured), so the parent is
// marked seen by hand — it was created on the raw route, not through Create — and
// readState/idleNow are called at once, once the map holds the child and not the
// parent. idleNow is NOT called after the child ends: it needs GET /permission,
// which #697 registers.
func TestV2Wire_BusyWhileASubagentRuns(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()

	rec := newV2RecModel(t)
	d, _ := v2LaunchDriver(t, bin)
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "busy while a subagent runs",
		Env:  v2RecEnv(t, rec),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	parent := v2Create2x(t, srv, cwd)
	// The stub turns this into a `subagent` call; the child's own prompt is
	// "SLOW work", so the child's turn stays open for the whole measurement.
	v2Prompt2x(t, srv, parent, `SUBAGENT:{"agent":"general","description":"busy probe","prompt":"SLOW work"}`)

	// Wait for the window: the active map holds a child and NOT the parent.
	var child string
	v2Poll(t, srv, "/api/session/active", 90*time.Second, func(raw []byte) bool {
		active := map[string]bool{}
		if data, ok := jsonGet(raw, "data").(map[string]any); ok {
			for id := range data {
				active[id] = true
			}
		}
		if active[parent] {
			return false
		}
		for id := range active {
			if id != parent {
				child = id
				return true
			}
		}
		return false
	})
	if child == "" {
		t.Fatal("no child session appeared in the active map")
	}

	// The parent was made on the raw route, so the driver must be told it exists
	// before it can read its state.
	d.markSeen(parent, knownSession{srv: srv, cwd: fleet.AbsolutePath(cwd), name: "busy probe"})

	st, err := d.readState(ctx, fleet.SessionRef{ID: parent})
	if err != nil {
		t.Fatalf("readState while the subagent ran: %v", err)
	}
	if st.Status != fleet.StatusWorking {
		t.Errorf("readState said %q for a parent whose subagent (child %s) was running, want working", st.Status, child)
	}

	idle, err := d.idleNow(ctx, srv, parent)
	if err != nil {
		t.Fatalf("idleNow while the subagent ran: %v", err)
	}
	if idle {
		t.Error("idleNow said idle for a parent whose subagent was running")
	}
}

// ---- 3. the context is cleared when a prompt carries none ---------------------

// TestV2Wire_ContextIsClearedWhenAPromptHasNone drives the context half of the
// exception. On 1.x the system field applied to the one prompt that carried it; on
// 2.x the context is a lasting instruction entry, so a prompt with no context must
// clear it and tell the model to disregard it, or the text would ride every later
// prompt too.
//
// The entry's read-back route and its answer are MEASURED on 2.6.6
// (`GET /api/experimental/session/{id}/instructions/entries` answers
// `{"data":[{"key":"context","value":"…"}]}`), so v2ContextEntry FAILS on anything
// else rather than skipping: a wrong route is the fault this test exists to catch.
func TestV2Wire_ContextIsClearedWhenAPromptHasNone(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	rec := newV2RecModel(t)
	d, _ := v2LaunchDriver(t, bin)
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "context cleared",
		Env:  v2RecEnv(t, rec),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)

	const contextText = "you are a coder"
	if err := d.sendPrompt(ctx, srv, id, "with context", "", contextText, "", ""); err != nil {
		t.Fatalf("sendPrompt with a context: %v", err)
	}
	v2WaitIdle2x(t, srv, id, 90*time.Second)

	present, value := v2ContextEntry(t, srv, id)
	if !present {
		t.Errorf("the context instruction entry is not there after a prompt that carried a context")
	} else if !strings.Contains(value, contextText) {
		t.Errorf("the entry's value = %q, want it to carry %q", value, contextText)
	}
	rec.waitFor(t, 90*time.Second, "the context in the system message", func(req v2RecRequest) bool {
		return strings.Contains(req.system, contextText) && strings.Contains(req.system, `key="context"`)
	})

	// A prompt that carries no context clears the entry, so it does not last onto
	// later prompts, and the model is told to disregard it (docs/adr/575 §3).
	if err := d.sendPrompt(ctx, srv, id, "without context", "", "", "", ""); err != nil {
		t.Fatalf("sendPrompt with no context: %v", err)
	}
	v2WaitIdle2x(t, srv, id, 90*time.Second)

	if present, _ := v2ContextEntry(t, srv, id); present {
		t.Errorf("the context instruction entry outlived a prompt that carried none")
	}
	const disregard = `The context under "context" no longer applies. Disregard it.`
	rec.waitFor(t, 90*time.Second, "the instruction to disregard the cleared context", func(req v2RecRequest) bool {
		return strings.Contains(req.all, disregard)
	})
}

// v2ContextEntry reads the session's instruction entries from the ADR's route and
// reports whether one is keyed `context`, with its value. The route and its answer
// are measured on 2.6.6: the answer is `{"data":[{"key":"context","value":"…"}]}`.
// Anything else FAILS — a wrong route must not look like a pass, which is exactly
// what a skip would hide.
func v2ContextEntry(t *testing.T, srv *server, id string) (bool, string) {
	t.Helper()
	code, raw, err := v2Call(srv, "GET", "/api/experimental/session/"+id+"/instructions/entries", nil)
	if err != nil {
		t.Fatalf("GET the instruction entries: %v", err)
	}
	if code/100 != 2 {
		t.Fatalf("GET the instruction entries answered %d %s; the measured route answers 2xx", code, truncate(raw, 200))
	}
	if jsonGet(raw, "data") == nil {
		t.Fatalf("the instruction entries carry no `data` list; the measured answer is {\"data\":[{\"key\":\"context\",\"value\":\"…\"}]}: %s", truncate(raw, 200))
	}
	var body struct {
		Data []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("the instruction entries are not the measured shape {\"data\":[{\"key\":\"context\",\"value\":\"…\"}]}: %v: %s", err, truncate(raw, 200))
	}
	for _, e := range body.Data {
		if e.Key == instructionKey {
			return true, e.Value
		}
	}
	return false, ""
}

// ---- 4. the interrupt ends the turn -------------------------------------------

// TestV2Wire_InterruptEndsTheTurn drives the abort route: the driver asks its 1.x
// `/session/{id}/abort` and the seam asks the real `/api/session/{id}/interrupt`.
// The turn is a slow one the stub holds open, so the abort has something to stop.
// The interrupt's response is the recorded fixture's 200 `{"interrupted":true}`,
// so only success and the turn stopping are asserted here.
func TestV2Wire_InterruptEndsTheTurn(t *testing.T) {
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
	if err := d.sendPrompt(ctx, d.shared, id, "SLOW", "", "", "", ""); err != nil {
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

	// The driver's own abort request, moved onto 2.x's interrupt by the seam.
	if err := d.do(ctx, d.shared, "POST", "/session/"+id+"/abort", nil, nil); err != nil {
		t.Fatalf("abort through the seam: %v", err)
	}
	v2Poll(t, srv, "/api/session/active", 30*time.Second, func(raw []byte) bool {
		_, running := jsonGet(raw, "data", id).(map[string]any)
		return !running
	})
}

// ---- 5. delete then read is not found -----------------------------------------

// TestV2Wire_DeleteThenReadIsNotFound is the delete route's gated test. The route
// itself is #696's (wire2_session.go registers DELETE /session/:id); comment 2 on
// #698 hands this part its proof against a real server. The driver asks the 1.x
// DELETE, the seam moves it to 2.x, and the session is gone when read back.
func TestV2Wire_DeleteThenReadIsNotFound(t *testing.T) {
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

// ---- 6. the create-body effort reaches the provider ---------------------------

// TestV2Wire_EffortReachesTheProvider is the measurement clause #710 owns, run
// against a REAL 2.6.6 server with the recorder as its model provider. Every arm
// goes through the driver's OWN Create — the body Create builds, not one this
// test hand-writes — so what is proved is the driver's path, not a re-typed
// route: an effort pinned at create (sent as the model's `variant`) is applied by
// the runtime to the provider's OWN request — read from the body the provider was
// sent, not the server's echo — on the OPENING prompt AND on a later send, and
// the effort pin resolves from the turn's own record.
//
// The rows are the whole accepted-set table #710 measured, each one a Create:
//
//   - declared high,low accepts high;
//   - declared high refuses xhigh (`unsupported`), naming high;
//   - none declared accepts an auto-generated high (the runtime's own
//     low|medium|high);
//   - none declared refuses bogus (`unsupported`), naming the generated set;
//   - a variant declared with EMPTY settings is refused: it applies nothing, so
//     the model is not said to take it (finding 1 — an empty-settings variant used
//     to be accepted and reported honoured while the provider was sent no effort).
//
// The control arm is the SAME configuration with no effort pinned: its opening
// AND its later turn must reach the provider with no `reasoning_effort` at all,
// so a green above is the effort's doing and not a runtime that always sends one.
func TestV2Wire_EffortReachesTheProvider(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()

	highLow := map[string]any{
		"high": map[string]any{"reasoningEffort": "high"},
		"low":  map[string]any{"reasoningEffort": "low"},
	}
	high := map[string]any{"high": map[string]any{"reasoningEffort": "high"}}
	emptyTurbo := map[string]any{"turbo": map[string]any{}}

	rows := []struct {
		name     string
		variants map[string]any
		effort   string
		refused  bool
	}{
		{"declared high,low accepts high", highLow, "high", false},
		{"declared high refuses xhigh", high, "xhigh", true},
		{"none declared accepts an auto-generated high", nil, "high", false},
		{"none declared refuses bogus", nil, "bogus", true},
		{"an empty-settings variant is refused", emptyTurbo, "turbo", true},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			rec := newV2RecModel(t)
			d, _ := v2LaunchDriver(t, bin)
			cwd := t.TempDir()
			spec := fleet.SessionSpec{
				Cwd:    fleet.AbsolutePath(cwd),
				Name:   "effort reaches the provider",
				Model:  "stub/m",
				Effort: row.effort,
				Prompt: "EFFORT-OPENING",
				Env:    v2RecEnvVariants(t, rec, row.variants),
			}
			key := "effort-" + row.name

			sess, err := d.Create(ctx, testReq, key, spec)
			if row.refused {
				var fe *fleet.Error
				if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
					t.Fatalf("Create with effort %q over variants %v: err = %v, want an unsupported refusal", row.effort, row.variants, err)
				}
				if got := rec.snapshot(); len(got) != 0 {
					t.Errorf("the refused create still reached the provider with %d request(s):\n%s", len(got), rec.dump())
				}
				return
			}
			if err != nil {
				t.Fatalf("Create with effort %q over variants %v: %v", row.effort, row.variants, err)
			}
			info, ok := d.wasSeen(sess.ID)
			if !ok {
				t.Fatalf("session %s is not known to the driver", sess.ID)
			}
			v2WaitIdle2x(t, info.srv, sess.ID, 90*time.Second)

			// The opening prompt's own request, from the body the provider was sent.
			rec.waitFor(t, 60*time.Second, "the opening prompt with reasoning_effort "+row.effort, func(r v2RecRequest) bool {
				return strings.Contains(r.last, "EFFORT-OPENING") && r.reasoning == row.effort
			})

			// A later send takes the effort the session was created with.
			if _, err := d.Send(ctx, testReq, fleet.SessionRef{ID: sess.ID}, "EFFORT-LATER", driver.SendOptions{Submit: true}); err != nil {
				t.Fatalf("Send the later prompt: %v", err)
			}
			v2WaitIdle2x(t, info.srv, sess.ID, 90*time.Second)
			later := rec.waitFor(t, 60*time.Second, "the later send with reasoning_effort "+row.effort, func(r v2RecRequest) bool {
				return strings.Contains(r.last, "EFFORT-LATER") && r.reasoning == row.effort
			})
			if later.reasoning != row.effort {
				t.Errorf("the later send's request carried reasoning_effort %q, want %q", later.reasoning, row.effort)
			}

			// The effort pin resolves from the turn's own record: replay the create
			// under the same key, as effort_test.go does.
			again, err := d.Create(ctx, testReq, key, spec)
			if err != nil {
				t.Fatalf("replayed Create: %v", err)
			}
			if again.ID != sess.ID {
				t.Errorf("replay returned session %q, want %q", again.ID, sess.ID)
			}
			if again.Pins == nil || again.Pins.Effort == nil {
				t.Fatalf("replayed Pins = %+v, want an Effort entry", again.Pins)
			}
			p := again.Pins.Effort
			if p.Honoured == nil || !*p.Honoured {
				t.Fatalf("effort pin = %+v, want honoured (the runtime's record names variant %q)", p, row.effort)
			}
			if p.Applied != row.effort {
				t.Errorf("effort pin applied %q, want %q", p.Applied, row.effort)
			}
		})
	}

	// The control: the same config with NO effort pinned must reach the provider
	// with no reasoning_effort, on the opening prompt and on a later send.
	t.Run("control", func(t *testing.T) {
		rec := newV2RecModel(t)
		d, _ := v2LaunchDriver(t, bin)
		cwd := t.TempDir()
		spec := fleet.SessionSpec{
			Cwd:    fleet.AbsolutePath(cwd),
			Name:   "effort control",
			Model:  "stub/m",
			Prompt: "EFFORT-OPENING",
			Env:    v2RecEnvVariants(t, rec, highLow),
		}
		sess, err := d.Create(ctx, testReq, "effort-control", spec)
		if err != nil {
			t.Fatalf("Create with no effort pinned: %v", err)
		}
		info, ok := d.wasSeen(sess.ID)
		if !ok {
			t.Fatalf("session %s is not known to the driver", sess.ID)
		}
		v2WaitIdle2x(t, info.srv, sess.ID, 90*time.Second)
		opening := rec.waitFor(t, 60*time.Second, "the control opening prompt", func(r v2RecRequest) bool {
			return strings.Contains(r.last, "EFFORT-OPENING")
		})
		if opening.reasoning != "" {
			t.Errorf("the control's opening turn (no effort pinned) sent reasoning_effort %q to the provider, want none", opening.reasoning)
		}
		if _, err := d.Send(ctx, testReq, fleet.SessionRef{ID: sess.ID}, "EFFORT-LATER", driver.SendOptions{Submit: true}); err != nil {
			t.Fatalf("Send the control's later prompt: %v", err)
		}
		v2WaitIdle2x(t, info.srv, sess.ID, 90*time.Second)
		later := rec.waitFor(t, 60*time.Second, "the control later send", func(r v2RecRequest) bool {
			return strings.Contains(r.last, "EFFORT-LATER")
		})
		if later.reasoning != "" {
			t.Errorf("the control's later send (no effort pinned) sent reasoning_effort %q to the provider, want none", later.reasoning)
		}
	})
}

// ---- 7. a switched-off provider does not delay the create --------------------

// TestV2Wire_DeniedProviderDoesNotDelayCreate is the rework's two slow rows
// (muster #710) and the pattern row (muster #748), through the driver's own Create against a REAL 2.6.6: a
// configuration with two providers, one switched off, used to make every create
// wait the whole warm-up window (measured 3.95 s / 3.96 s), because the runtime
// never lists a provider its policy denies and the read waited for it anyway.
//
// The assertion is NOT on the total time — a loaded host is slow — but on the
// catalogue read: it must not have used up the server's warm-up window, which is
// what happens when a configured, non-denied provider is still missing. The
// create still has to work, so the opening prompt is waited for too.
func TestV2Wire_DeniedProviderDoesNotDelayCreate(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	rows := []struct {
		name string
		env  func(t *testing.T, rec *v2RecModel) map[string]string
		opts []Option
	}{
		{
			name: "one provider in disabled_providers",
			env: func(t *testing.T, rec *v2RecModel) map[string]string {
				return v2RecEnvTwoProviders(t, rec, map[string]any{"disabled_providers": []string{"other"}})
			},
		},
		{
			// muster #748: the runtime reads the entry as a pattern.
			name: "one provider switched off by a pattern",
			env: func(t *testing.T, rec *v2RecModel) map[string]string {
				return v2RecEnvTwoProviders(t, rec, map[string]any{"disabled_providers": []string{"oth*"}})
			},
		},
		{
			name: "service started with WithProviders(stub)",
			env:  func(t *testing.T, rec *v2RecModel) map[string]string { return v2RecEnvTwoProviders(t, rec, nil) },
			opts: []Option{WithProviders([]string{"stub"})},
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			rec := newV2RecModel(t)
			d, _ := v2LaunchDriver(t, bin, row.opts...)
			cwd := t.TempDir()
			spec := fleet.SessionSpec{
				Cwd:    fleet.AbsolutePath(cwd),
				Name:   "denied provider does not delay create",
				Model:  "stub/m",
				Prompt: "DENIED-PROVIDER",
				Env:    row.env(t, rec),
			}

			start := time.Now()
			sess, err := d.Create(ctx, testReq, "denied-"+row.name, spec)
			if err != nil {
				t.Fatalf("Create with one provider switched off: %v", err)
			}
			info, ok := d.wasSeen(sess.ID)
			if !ok {
				t.Fatalf("session %s is not known to the driver", sess.ID)
			}
			if info.srv.warmupSpent.Load() {
				t.Errorf("the catalogue read used up its window: the create took %s waiting for a switched-off provider", time.Since(start))
			}
			v2WaitIdle2x(t, info.srv, sess.ID, 90*time.Second)
			rec.waitFor(t, 60*time.Second, "the opening prompt of a create with a provider switched off", func(r v2RecRequest) bool {
				return strings.Contains(r.last, "DENIED-PROVIDER")
			})
		})
	}
}

// ---- what these cover, and what they do not -----------------------------------
//
// The first five are the plan's five for this part; the sixth is muster #710's
// measurement. Everything they rest on was measured on 2.6.6 with a server the
// driver started and a stub that records what the model is sent:
//
//   - Agent and context reach the model's system message, the context wrapped as
//     `<context key="context">…</context>` (test 1).
//   - While only a subagent is in the active map (0.2 s to 8.2 s), a parent reads
//     working and not idle, with nothing recorded about the child (test 2).
//   - A prompt that carries no context clears the entry and tells the model to
//     disregard it (test 3).
//   - The interrupt's response is the recorded fixture's 200 `{"interrupted":true}`
//     (test 4).
//   - A deleted session reads back 404 (test 5).
//   - A create-body effort (`model.variant`) reaches the provider's own request as
//     `reasoning_effort`, on the opening prompt and a later send, while the same
//     config with no effort pinned sends none (test 6, muster #710).
//
// Not covered here: the measurement above had further rows — a prompt carrying a
// different context, repeating the same context, and a no-context prompt sent
// while a turn runs. The plan does not name any of them among this part's five, so
// the five above are the whole of this part's gated proof; they skip without a
// real 2.x binary, and the next review runs them against one.
