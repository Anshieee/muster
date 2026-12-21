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
	srv := newShapeServer(t, nil)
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
	srv := newShapeServer(t, func(session map[string]any) {
		time, _ := session["time"].(map[string]any)
		time["created"] = "not-a-number" // was an integer
	})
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

// newShapeServer answers every endpoint the suite reads, in the pinned shape.
// mutate, when set, is applied to the session object before it is served, so a
// test can retype one field and see the check catch it.
func newShapeServer(t *testing.T, mutate func(session map[string]any)) *httptest.Server {
	t.Helper()
	session := map[string]any{
		"id":        "ses_1",
		"directory": "/work",
		"title":     "compat",
		"time":      map[string]any{"created": 1700000000000, "updated": 1700000000001},
	}
	if mutate != nil {
		mutate(session)
	}
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/session", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, session)
	})
	mux.HandleFunc("/session/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ses_1": map[string]any{"type": "busy"}})
	})
	mux.HandleFunc("/session/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/message") {
			writeJSON(w, []any{})
			return
		}
		writeJSON(w, session)
	})
	mux.HandleFunc("/permission", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []any{})
	})
	mux.HandleFunc("/agent", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []any{})
	})
	mux.HandleFunc("/config/providers", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"providers": []any{map[string]any{"id": "opencode", "models": map[string]any{"m": map[string]any{}}}},
			"default":   map[string]any{"opencode": "m"},
		})
	})
	mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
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
	return srv
}
