package opencode

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/futurelastic/muster/internal/compat"
)

// TestOpencodeCompatSuiteCoversTheCatalogue is the opencode half of the rule
// the tmux driver's suite test states: the suite implements exactly the
// catalogue rows for its runtime. A catalogue row with no check is a promise
// the command does not keep; a check with no row cannot be named in --only.
func TestOpencodeCompatSuiteCoversTheCatalogue(t *testing.T) {
	s := newOpencodeCompatSuite(newTestHarness())
	if err := s.Validate(); err != nil {
		t.Fatalf("the suite is not well formed: %v", err)
	}
	var got []string
	for _, c := range s.Checks {
		got = append(got, c.ID)
	}
	var want []string
	for _, sp := range compat.CatalogueFor(compat.RuntimeOpencode) {
		want = append(want, sp.ID)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the suite implements %v, but the catalogue's opencode rows are %v", got, want)
	}
}

// TestOpencodeCompatRunPassesOnThePinnedShapes drives the whole suite against a
// synthetic runtime that answers every pinned shape, and asserts the run
// certifies it. It is the "a good build passes" half of the check: if this
// fails, the suite is rejecting the very shapes it pins.
func TestOpencodeCompatRunPassesOnThePinnedShapes(t *testing.T) {
	srv := newShapeServer(t)
	rep, err := RunCompat(context.Background(), CompatOptions{
		BaseURL:  srv.URL,
		Username: "muster",
		Password: "secret",
		Log:      io.Discard,
		Getenv:   func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("RunCompat: %v", err)
	}
	if rep.Runtime != compat.RuntimeOpencode {
		t.Errorf("runtime = %q, want %q", rep.Runtime, compat.RuntimeOpencode)
	}
	if rep.Opencode == nil {
		t.Fatal("the report names no opencode candidate")
	}
	if !rep.Pass {
		for _, c := range rep.Checks {
			if !c.Pass {
				t.Errorf("check %s did not pass: %s", c.ID, c.Detail)
			}
		}
		t.Fatal("a runtime that answers every pinned shape did not pass")
	}
	if len(rep.Checks) == 0 {
		t.Fatal("the run judged nothing")
	}
}

// TestOpencodeCompatRunFailsOnAChangedShape is the "a changed build fails, by
// name" half: one field of one endpoint is retyped, and the check that reads it
// must fail and name the path. A check that failed without naming where would
// leave whoever reads the report to find the break by hand.
func TestOpencodeCompatRunFailsOnAChangedShape(t *testing.T) {
	srv := newShapeServer(t, withSessionMutation(func(session map[string]any) {
		time, _ := session["time"].(map[string]any)
		time["created"] = "not-a-number" // was an integer
	}))
	rep, err := RunCompat(context.Background(), CompatOptions{
		BaseURL:  srv.URL,
		Username: "muster",
		Password: "secret",
		Log:      io.Discard,
		Getenv:   func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("RunCompat: %v", err)
	}
	if rep.Pass {
		t.Fatal("a runtime with a retyped field passed")
	}
	var found bool
	for _, c := range rep.Checks {
		if c.ID == "O-SESSION" && !c.Pass && !c.Error {
			found = true
			if !strings.Contains(c.Detail, "time.created") {
				t.Errorf("O-SESSION failed without naming the path: %s", c.Detail)
			}
		}
	}
	if !found {
		t.Errorf("O-SESSION did not fail on the retyped field; checks: %+v", rep.Checks)
	}
}

// TestParseVersionOutputReadsTheVersionTheRuntimePrints covers the shapes a
// real `--version` line comes in: a bare number, the program name before it, a
// leading `v`, and output carrying no version at all, which must stay an error
// so a certification report never names the wrong build.
func TestParseVersionOutputReadsTheVersionTheRuntimePrints(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want string
	}{
		{"bare version", "1.19.6\n", "1.19.6"},
		{"program name and v", "opencode v2.6.6\n", "2.6.6"},
		{"program name", "opencode 1.19.6\n", "1.19.6"},
		{"no version", "opencode\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseVersionOutput(tc.out)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("parseVersionOutput(%q) = %q, want an error", tc.out, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseVersionOutput(%q): %v", tc.out, err)
			}
			if got != tc.want {
				t.Errorf("parseVersionOutput(%q) = %q, want %q", tc.out, got, tc.want)
			}
		})
	}
}

// TestOpencodeVersionRunsInItsOwnHome is the isolation half: a candidate that
// writes a cache under $HOME while answering --version must not reach the
// caller's home, because docs/compat.md promises a run leaves it alone. The
// stand-in also prints `opencode v2.6.6`, so the same run proves the version is
// read from a line carrying a program name and a leading `v`.
func TestOpencodeVersionRunsInItsOwnHome(t *testing.T) {
	skipOnWindows(t, "the stand-in is a #!/bin/sh script")
	callerHome := t.TempDir()
	bin := filepath.Join(t.TempDir(), "fake-opencode")
	script := "#!/bin/sh\n" +
		"mkdir -p \"$HOME/.cache/opencode\"\n" +
		": > \"$HOME/.cache/opencode/marker\"\n" +
		"echo opencode v2.6.6\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("writing the stand-in: %v", err)
	}
	getenv := func(name string) string {
		if name == "HOME" {
			return callerHome
		}
		return ""
	}
	got, err := opencodeVersion(context.Background(), bin, getenv)
	if err != nil {
		t.Fatalf("opencodeVersion: %v", err)
	}
	if got != "2.6.6" {
		t.Errorf("version = %q, want 2.6.6", got)
	}
	if _, err := os.Stat(filepath.Join(callerHome, ".cache", "opencode", "marker")); err == nil {
		t.Fatal("the candidate wrote into the caller's home; the probe did not isolate HOME")
	}
}

func newTestHarness() *compatHarness {
	return &compatHarness{
		getenv: func(string) string { return "" },
		log:    io.Discard,
		caps:   map[string]opencodeCapture{},
	}
}

// shapeServerOption tunes the synthetic runtime a test builds.
type shapeServerOption func(f *shapeFixture)

// shapeFixture is the state newShapeServer serves.
type shapeFixture struct {
	session        map[string]any
	mutateMessages func([]any) []any
	seedRefused    bool
}

// withSessionMutation retypes a field of the session object before it is served,
// so a test can watch the check catch it.
func withSessionMutation(mutate func(session map[string]any)) shapeServerOption {
	return func(f *shapeFixture) { mutate(f.session) }
}

// withMessageMutation rewrites the message list before it is served, so a test
// can retype a field of one message and watch O-MESSAGE catch it, or replace the
// list with an empty one.
func withMessageMutation(mutate func(messages []any) []any) shapeServerOption {
	return func(f *shapeFixture) { f.mutateMessages = mutate }
}

// withSeedRefusal makes both seeding routes answer a refusal, so a test can watch
// the seed probe report it and O-MESSAGE read "could not run" rather than judging
// a list nothing was ever stored in.
func withSeedRefusal() shapeServerOption {
	return func(f *shapeFixture) { f.seedRefused = true }
}

// shapeServer is the synthetic runtime, plus the session directory each route
// was asked for, so a test can prove the driver sent one.
type shapeServer struct {
	*httptest.Server
	mu        *sync.Mutex
	directory map[string]string
}

// sawDirectory returns the directory the runtime was asked for on a route, or
// "" when the route was never hit.
func (s *shapeServer) sawDirectory(route string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.directory[route]
}

// newShapeServer answers every endpoint the suite reads, in the pinned shape.
// The message list is not fixed: it starts empty and the two seeding routes
// append to it, as the runtime does, so O-MESSAGE's pass is judged on a record
// the probe really asked for. An option retypes a field or replaces the list, so
// a test can watch the check catch it.
func newShapeServer(t *testing.T, opts ...shapeServerOption) *shapeServer {
	t.Helper()
	f := &shapeFixture{session: map[string]any{
		"id":        "ses_1",
		"directory": "/work",
		"title":     "compat",
		"time":      map[string]any{"created": 1700000000000, "updated": 1700000000001},
	}}
	for _, opt := range opts {
		opt(f)
	}
	var mu sync.Mutex
	var messages []any
	directory := map[string]string{}
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	// userMessage and assistantToolMessage are what the runtime records for the
	// two seeding calls: a user message with a text part, and an assistant
	// message with a tool part, cost, tokens and the provider and model.
	userMessage := func() map[string]any {
		return map[string]any{
			"info": map[string]any{
				"id":   "msg_user",
				"role": "user",
				"time": map[string]any{"created": 1700000000002},
			},
			"parts": []any{map[string]any{"type": "text"}},
		}
	}
	assistantToolMessage := func() map[string]any {
		return map[string]any{
			"info": map[string]any{
				"id":         "msg_asst",
				"role":       "assistant",
				"time":       map[string]any{"created": 1700000000003, "completed": 1700000000004},
				"providerID": "opencode",
				"modelID":    "m",
				"agent":      "build",
				"cost":       0,
				"tokens": map[string]any{
					"input": 1, "output": 1,
					"cache": map[string]any{"read": 0, "write": 0},
				},
			},
			"parts": []any{map[string]any{"type": "tool"}},
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/session", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, f.session)
	})
	mux.HandleFunc("/session/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ses_1": map[string]any{"type": "busy"}})
	})
	mux.HandleFunc("/session/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/message") && r.Method == http.MethodPost:
			if f.seedRefused {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			mu.Lock()
			messages = append(messages, userMessage())
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/shell") && r.Method == http.MethodPost:
			if f.seedRefused {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			mu.Lock()
			messages = append(messages, assistantToolMessage())
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/message"):
			mu.Lock()
			out := append([]any(nil), messages...)
			mu.Unlock()
			if f.mutateMessages != nil {
				out = f.mutateMessages(out)
			}
			writeJSON(w, out)
		default:
			writeJSON(w, f.session)
		}
	})
	mux.HandleFunc("/permission", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []any{})
	})
	mux.HandleFunc("/agent", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		directory["/agent"] = r.URL.Query().Get("directory")
		mu.Unlock()
		writeJSON(w, []any{})
	})
	mux.HandleFunc("/config/providers", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"providers": []any{map[string]any{"id": "opencode", "models": map[string]any{"m": map[string]any{}}}},
			"default":   map[string]any{"opencode": "m"},
		})
	})
	mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		directory["/config"] = r.URL.Query().Get("directory")
		mu.Unlock()
		writeJSON(w, map[string]any{"model": "opencode/m"})
	})
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"type\":\"session.updated\",\"properties\":{}}\n\n")
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &shapeServer{Server: srv, mu: &mu, directory: directory}
}

// TestOpencodeCompatMessageCheckFailsOnAChangedMessageField retypes one field of
// one message (a token cache count) and requires O-MESSAGE to fail with that
// path named. It is the message half of "a changed build fails, by name": the
// check must judge a real record, not an empty list it cannot compare.
func TestOpencodeCompatMessageCheckFailsOnAChangedMessageField(t *testing.T) {
	srv := newShapeServer(t, withMessageMutation(func(messages []any) []any {
		for _, m := range messages {
			obj, _ := m.(map[string]any)
			info, _ := obj["info"].(map[string]any)
			if info["role"] != "assistant" {
				continue
			}
			tokens, _ := info["tokens"].(map[string]any)
			cache, _ := tokens["cache"].(map[string]any)
			cache["read"] = "not-a-number" // was an integer
		}
		return messages
	}))
	rep, err := RunCompat(context.Background(), CompatOptions{
		BaseURL:  srv.URL,
		Username: "muster",
		Password: "secret",
		Log:      io.Discard,
		Getenv:   func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("RunCompat: %v", err)
	}
	if rep.Pass {
		t.Fatal("a runtime with a retyped message field passed")
	}
	var found bool
	for _, c := range rep.Checks {
		if c.ID == "O-MESSAGE" && !c.Pass && !c.Error {
			found = true
			if !strings.Contains(c.Detail, "info.tokens.cache.read") {
				t.Errorf("O-MESSAGE failed without naming the path: %s", c.Detail)
			}
		}
	}
	if !found {
		t.Errorf("O-MESSAGE did not fail on the retyped field; checks: %+v", rep.Checks)
	}
}

// TestOpencodeCompatMessageCheckDoesNotPassOnAnEmptyList is the point the rework
// measured: a check that reads a list with nothing in it compares nothing, so it
// must not certify. An empty list is an error ("could not run"), never a pass —
// both end to end, through a runtime that answers the list empty, and in the
// judge itself.
func TestOpencodeCompatMessageCheckDoesNotPassOnAnEmptyList(t *testing.T) {
	srv := newShapeServer(t, withMessageMutation(func([]any) []any { return []any{} }))
	rep, err := RunCompat(context.Background(), CompatOptions{
		BaseURL:  srv.URL,
		Username: "muster",
		Password: "secret",
		Log:      io.Discard,
		Getenv:   func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("RunCompat: %v", err)
	}
	var found bool
	for _, c := range rep.Checks {
		if c.ID != "O-MESSAGE" {
			continue
		}
		found = true
		if c.Pass {
			t.Errorf("an empty message list passed O-MESSAGE: %s", c.Detail)
		}
	}
	if !found {
		t.Errorf("the run judged no O-MESSAGE; checks: %+v", rep.Checks)
	}

	h := newTestHarness()
	h.record("session.message", opencodeCapture{
		method: http.MethodGet, route: "/session/ses_1/message",
		status: http.StatusOK, contentType: "application/json", body: []byte(`[]`),
	})
	if v := h.judgeMessageList(); v.Pass || !v.Err {
		t.Errorf("judgeMessageList on an empty list = %+v, want an error", v)
	}
}

// TestOpencodeCompatMessageCheckErrorsWhenSeedingIsRefused is the failure the
// rework's real-build run exposed: a runtime that refuses to store the probe's
// message (no provider, a bad body) used to leave the seed probe reporting "ok"
// and O-MESSAGE judging an empty list. The seeding calls are now checked, so a
// refusal is the seed probe's error and O-MESSAGE reads "could not run" — never a
// pass on a list nothing was stored in.
func TestOpencodeCompatMessageCheckErrorsWhenSeedingIsRefused(t *testing.T) {
	srv := newShapeServer(t, withSeedRefusal())
	rep, err := RunCompat(context.Background(), CompatOptions{
		BaseURL:  srv.URL,
		Username: "muster",
		Password: "secret",
		Log:      io.Discard,
		Getenv:   func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("RunCompat: %v", err)
	}
	if rep.Pass {
		t.Fatal("a runtime that refused to seed the probe passed")
	}
	var found bool
	for _, c := range rep.Checks {
		if c.ID != "O-MESSAGE" {
			continue
		}
		found = true
		if c.Pass {
			t.Errorf("O-MESSAGE passed while seeding was refused: %s", c.Detail)
		}
		if !c.Error {
			t.Errorf("O-MESSAGE = %+v, want an error (could not run), not a shape failure on nothing", c)
		}
		if !strings.Contains(c.Detail, "session.seed") {
			t.Errorf("O-MESSAGE error does not name the seeding probe: %s", c.Detail)
		}
	}
	if !found {
		t.Errorf("the run judged no O-MESSAGE; checks: %+v", rep.Checks)
	}
}

// TestOpencodeCompatSendsTheSessionDirectoryToAgentAndConfig is the route half
// of the rework: /agent and /config are built when the suite is assembled, so
// they used to be read with an empty directory. The driver always sends the
// session's, and the fixture now proves it arrives.
func TestOpencodeCompatSendsTheSessionDirectoryToAgentAndConfig(t *testing.T) {
	srv := newShapeServer(t)
	if _, err := RunCompat(context.Background(), CompatOptions{
		BaseURL:  srv.URL,
		Username: "muster",
		Password: "secret",
		Log:      io.Discard,
		Getenv:   func(string) string { return "" },
	}); err != nil {
		t.Fatalf("RunCompat: %v", err)
	}
	for _, route := range []string{"/agent", "/config"} {
		if got := srv.sawDirectory(route); got == "" {
			t.Errorf("GET %s was sent with an empty directory; the driver always sends the session's", route)
		}
	}
}

// TestOpencodeCompatEnvDisablesAutoupdate pins the environment the compat server
// is started under: a check must never update the very binary it is checking, as
// docs/compat.md promises.
func TestOpencodeCompatEnvDisablesAutoupdate(t *testing.T) {
	env := opencodeCompatEnv(t.TempDir(), func(string) string { return "" })
	if !containsArg(env, "OPENCODE_DISABLE_AUTOUPDATE=1") {
		t.Errorf("opencodeCompatEnv = %v, want it to carry OPENCODE_DISABLE_AUTOUPDATE=1", env)
	}
}
