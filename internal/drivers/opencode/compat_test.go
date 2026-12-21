package opencode

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
