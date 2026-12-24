package opencode

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// These exercise this part's routes (muster #698) against a stand-in server that
// records what it was asked: the whole exchange seam, the driver's own prompt path
// (sendPrompt's 2.x branch and applyPromptState), and the parent-busy correction
// parking and state reads turn on. No real binary is needed, the same reasoning
// wire2_exchange_test.go uses.

// ocCall is one request a stand-in server saw.
type ocCall struct{ method, path, body string }

// ocRecorder is a server that records every request, and answers through reply
// when one is set. It speaks whatever wire the driver was built for, so the same
// rig covers the 2.x and the 1.x paths.
type ocRecorder struct {
	mu    sync.Mutex
	calls []ocCall
	reply func(w http.ResponseWriter, c ocCall)
}

func (r *ocRecorder) handler(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	c := ocCall{method: req.Method, path: req.URL.Path, body: string(body)}
	r.mu.Lock()
	r.calls = append(r.calls, c)
	reply := r.reply
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if reply != nil {
		reply(w, c)
		return
	}
	w.Write([]byte(`{}`))
}

func (r *ocRecorder) recorded() []ocCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ocCall(nil), r.calls...)
}

// newWire2RecDriver builds a shared-mode 2.x driver against rec.
func newWire2RecDriver(t *testing.T, rec *ocRecorder) (*Driver, *server) {
	t.Helper()
	hs := httptest.NewServer(http.HandlerFunc(rec.handler))
	t.Cleanup(hs.Close)
	d, err := New(context.Background(), "test-machine",
		WithBaseURL(hs.URL),
		WithCredential("opencode", "pw"),
		withSharedWire2(),
		withStatusTTL(0, 0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.stopFeeds)
	if d.shared.wire != wire2 {
		t.Fatalf("the shared server is not on the 2.x wire: %v", d.shared.wire)
	}
	return d, d.shared
}

func assertCalls(t *testing.T, got, want []ocCall) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("the server saw %d requests, want %d:\n got %+v\nwant %+v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("request %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// muster #698: the routes this part registers translate by method and path the way
// 2.x expects (docs/adr/575 §3). The instruction entry's last segment is a NAME, so
// it is not folded like an id, and the entry moves under /api/experimental.
func TestWire2PromptRoutes_TranslateByMethodAndPath(t *testing.T) {
	cases := []struct{ method, path, want string }{
		{"POST", "/session/ses_1/prompt_async", "/api/session/ses_1/prompt"},
		{"POST", "/session/ses_1/abort", "/api/session/ses_1/interrupt"},
		{"POST", "/session/ses_1/agent", "/api/session/ses_1/agent"},
		{"PUT", "/session/ses_1/instructions/entries/context", "/api/experimental/session/ses_1/instructions/entries/context"},
		{"DELETE", "/session/ses_1/instructions/entries/context", "/api/experimental/session/ses_1/instructions/entries/context"},
	}
	for _, c := range cases {
		got, _, err := wire2Request(c.method, c.path, nil)
		if err != nil {
			t.Errorf("%s %s: %v", c.method, c.path, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s %s -> %q, want %q", c.method, c.path, got, c.want)
		}
	}
}

// muster #698: on 2.x the prompt body is the flat `{text}` sendPrompt builds; the
// 1.x `parts` (and its per-prompt `agent`/`system`) have no place on this route, and
// the seam carries the flat body through unchanged.
func TestWire2Prompt_FlatTextBodyIsCarriedThrough(t *testing.T) {
	body := map[string]any{"text": "hi"}
	path, got, err := wire2Request("POST", "/session/ses_1/prompt_async", body)
	if err != nil {
		t.Fatalf("wire2Request: %v", err)
	}
	if path != "/api/session/ses_1/prompt" {
		t.Errorf("path = %q, want /api/session/ses_1/prompt", path)
	}
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("body = %T, want a map", got)
	}
	if m["text"] != "hi" {
		t.Errorf("body text = %v, want hi", m["text"])
	}
	if _, hasParts := m["parts"]; hasParts {
		t.Errorf("a 1.x parts body reached the 2.x route: %v", m)
	}
}

// muster #698, the exception from ADR 575 §3: on 2.x the agent and the context are
// session state set BEFORE the prompt. The driver sets the agent, sets the context
// entry, and only then sends the flat prompt — in that order, so the state applies
// to the turn the prompt starts.
func TestWire2SendPrompt_SetsAgentAndContextThenPrompts(t *testing.T) {
	rec := &ocRecorder{}
	d, srv := newWire2RecDriver(t, rec)

	if err := d.sendPrompt(context.Background(), srv, "ses_1", "hello", "build", "you are a coder", "", ""); err != nil {
		t.Fatalf("sendPrompt: %v", err)
	}
	assertCalls(t, rec.recorded(), []ocCall{
		{method: "POST", path: "/api/session/ses_1/agent", body: `{"agent":"build"}`},
		{method: "PUT", path: "/api/experimental/session/ses_1/instructions/entries/context", body: `{"value":"you are a coder"}`},
		{method: "POST", path: "/api/session/ses_1/prompt", body: `{"text":"hello"}`},
	})
}

// muster #738: the chosen message id is `id` on 2.x.
func TestWire2SendPrompt_CarriesTheChosenMessageID(t *testing.T) {
	rec := &ocRecorder{}
	d, srv := newWire2RecDriver(t, rec)

	if err := d.sendPrompt(context.Background(), srv, "ses_1", "hello", "", "", "", "msg_chosen"); err != nil {
		t.Fatalf("sendPrompt: %v", err)
	}
	calls := rec.recorded()
	if last := calls[len(calls)-1]; last.path != "/api/session/ses_1/prompt" || last.body != `{"id":"msg_chosen","text":"hello"}` {
		t.Errorf("prompt = %s %s", last.path, last.body)
	}
}

// muster #698: a prompt that carries no context CLEARS the session's instruction
// entry, because a 2.x entry lasts where the 1.x field applied to one prompt. A
// clear of an entry that was never set answers 404, which is not a failure.
func TestWire2SendPrompt_ClearsContextWhenThePromptCarriesNone(t *testing.T) {
	rec := &ocRecorder{reply: func(w http.ResponseWriter, c ocCall) {
		if c.method == "DELETE" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(`{}`))
	}}
	d, srv := newWire2RecDriver(t, rec)

	if err := d.sendPrompt(context.Background(), srv, "ses_1", "hello", "build", "", "", ""); err != nil {
		t.Fatalf("sendPrompt over a 404 clear: %v", err)
	}
	assertCalls(t, rec.recorded(), []ocCall{
		{method: "POST", path: "/api/session/ses_1/agent", body: `{"agent":"build"}`},
		{method: "DELETE", path: "/api/experimental/session/ses_1/instructions/entries/context", body: ""},
		{method: "POST", path: "/api/session/ses_1/prompt", body: `{"text":"hello"}`},
	})
}

// muster #698: an empty agent is a session that runs as the default by its own
// choice, not a request to change it — so no agent route is called. The context
// clear still happens, and the prompt is still sent.
func TestWire2SendPrompt_EmptyAgentSendsNoAgentCall(t *testing.T) {
	rec := &ocRecorder{}
	d, srv := newWire2RecDriver(t, rec)

	if err := d.sendPrompt(context.Background(), srv, "ses_1", "hello", "", "", "", ""); err != nil {
		t.Fatalf("sendPrompt: %v", err)
	}
	assertCalls(t, rec.recorded(), []ocCall{
		{method: "DELETE", path: "/api/experimental/session/ses_1/instructions/entries/context", body: ""},
		{method: "POST", path: "/api/session/ses_1/prompt", body: `{"text":"hello"}`},
	})
}

// muster #698: the 1.x line is unchanged. sendPrompt still carries `parts` and the
// per-prompt `agent` and `system` on the prompt itself, byte for byte (the whole
// point of the seam, muster #696).
func TestSendPrompt_OneXStillCarriesPartsAgentAndSystem(t *testing.T) {
	rec := &ocRecorder{}
	hs := httptest.NewServer(http.HandlerFunc(rec.handler))
	t.Cleanup(hs.Close)
	d, err := New(context.Background(), "test-machine",
		WithBaseURL(hs.URL),
		WithCredential("opencode", "pw"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.stopFeeds)
	if d.shared.wire != wire1 {
		t.Fatalf("the shared server is not on the 1.x wire: %v", d.shared.wire)
	}

	if err := d.sendPrompt(context.Background(), d.shared, "ses_1", "hi", "build", "ctx", "", ""); err != nil {
		t.Fatalf("sendPrompt: %v", err)
	}
	calls := rec.recorded()
	if len(calls) != 1 || calls[0].method != "POST" || calls[0].path != "/session/ses_1/prompt_async" {
		t.Fatalf("the 1.x server saw %+v, want one POST /session/ses_1/prompt_async", calls)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(calls[0].body), &body); err != nil {
		t.Fatalf("1.x body %q is not JSON: %v", calls[0].body, err)
	}
	parts, ok := body["parts"].([]any)
	if !ok || len(parts) != 1 {
		t.Fatalf("1.x body parts = %v, want one part", body["parts"])
	}
	part, _ := parts[0].(map[string]any)
	if part["type"] != "text" || part["text"] != "hi" {
		t.Errorf("1.x part = %v, want text/hi", part)
	}
	if body["agent"] != "build" || body["system"] != "ctx" {
		t.Errorf("1.x per-prompt agent/system missing: %v", body)
	}
}

// muster #698: the parent-busy correction, end to end through the state read. A
// parent whose own turn has ended is absent from 2.x's active map (only running
// sessions are listed), but its subagent's session is running — so it must read
// busy, not idle. The record's kid map is what recognises the child on a server
// that serves every session.
func TestWire2ReadState_AParentWithARunningSubagentReadsBusy(t *testing.T) {
	rec := &ocRecorder{reply: func(w http.ResponseWriter, c ocCall) {
		switch c.path {
		case "/api/session/active":
			w.Write([]byte(`{"data":{"ses_c":{"type":"running"}}}`))
		case "/api/session/ses_p":
			w.Write([]byte(`{"data":{"id":"ses_p","title":"p","directory":"/w"}}`))
		default:
			w.Write([]byte(`[]`))
		}
	}}
	d, srv := newWire2RecDriver(t, rec)
	d.markSeen("ses_p", knownSession{srv: srv, cwd: "/w", name: "p"})
	d.kids.note("ses_c", "ses_p")

	st, err := d.readState(context.Background(), fleet.SessionRef{Machine: "test-machine", ID: "ses_p"})
	if err != nil {
		t.Fatalf("readState: %v", err)
	}
	if st.Status != fleet.StatusWorking {
		t.Errorf("a parent with a running subagent read %v, want working (busy)", st.Status)
	}
}

// muster #698: the same correction is what keeps the parent from being parked. It
// short-circuits before the ask/question reads, so a running subagent answers
// "not idle" without those reads at all (which on this branch are another part's
// routes).
func TestWire2IdleNow_AParentWithARunningSubagentIsNotIdle(t *testing.T) {
	rec := &ocRecorder{reply: func(w http.ResponseWriter, c ocCall) {
		if c.path == "/api/session/active" {
			w.Write([]byte(`{"data":{"ses_c":{"type":"running"}}}`))
			return
		}
		w.Write([]byte(`[]`))
	}}
	d, srv := newWire2RecDriver(t, rec)
	d.kids.note("ses_c", "ses_p")

	idle, err := d.idleNow(context.Background(), srv, "ses_p")
	if err != nil {
		t.Fatalf("idleNow: %v", err)
	}
	if idle {
		t.Error("a parent with a running subagent read idle, so it could be parked")
	}
	for _, c := range rec.recorded() {
		if c.path == "/api/permission" || c.path == "/api/question" {
			t.Errorf("the parent-busy answer did not short-circuit the ask reads: saw %s", c.path)
		}
	}
}
