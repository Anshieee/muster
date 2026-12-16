package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// A create's isolateEnvironment across a federation hop (muster #280). The
// rule under test is the MIXED-VERSION case, the mirror of conversationid_test:
// a peer that predates the field must never be handed a create that REQUIRES
// isolation, because it would answer 201 and start the session with its whole
// environment.

func isolatePeer(t *testing.T, supports bool) (*httptest.Server, *atomic.Int32, *string, *sync.Mutex) {
	t.Helper()
	var creates atomic.Int32
	var mu sync.Mutex
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/health":
			h := map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024}
			if supports {
				tr := true
				h["supportsIsolateEnvironment"] = &tr
			}
			_ = json.NewEncoder(w).Encode(h)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
			creates.Add(1)
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastBody = string(raw)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(fleet.Session{
				SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
				State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &creates, &lastBody, &mu
}

func TestCreateForwardsIsolateEnvironmentToAPeerThatCarriesIt(t *testing.T) {
	srv, creates, lastBody, mu := isolatePeer(t, true)
	d := New("peerbox", srv.URL)
	if _, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Cwd: "/work", IsolateEnvironment: true}); err != nil {
		t.Fatal(err)
	}
	if creates.Load() != 1 {
		t.Fatalf("creates = %d, want 1", creates.Load())
	}
	mu.Lock()
	body := *lastBody
	mu.Unlock()
	if !strings.Contains(body, `"isolateEnvironment":true`) {
		t.Errorf("create body %s does not carry isolateEnvironment", body)
	}
}

func TestCreateRefusesAnIsolatedCreateToAPeerThatWouldDropIt(t *testing.T) {
	srv, creates, _, _ := isolatePeer(t, false)
	d := New("peerbox", srv.URL)

	_, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Cwd: "/work", IsolateEnvironment: true})
	if kindOf(err) != fleet.ErrorUnsupported {
		t.Fatalf("err = %v, want unsupported", err)
	}
	if creates.Load() != 0 {
		t.Fatalf("the refused create reached the peer %d time(s)", creates.Load())
	}
	// A create that does not require isolation is unaffected.
	if _, err := d.Create(context.Background(), caller, "k2", fleet.SessionSpec{Cwd: "/work"}); err != nil {
		t.Fatalf("plain create: %v", err)
	}
	if creates.Load() != 1 {
		t.Fatalf("plain create did not reach the peer")
	}
}

// A create's isolateConfiguration across a federation hop (muster #392): the
// same mixed-version rule. A peer that predates the field would answer 201 and
// start a session that also loads the account's own settings and tool servers.

func configurationPeer(t *testing.T, supports bool) (*httptest.Server, *atomic.Int32, *string, *sync.Mutex) {
	t.Helper()
	var creates atomic.Int32
	var mu sync.Mutex
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/health":
			h := map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024}
			if supports {
				tr := true
				h["supportsIsolateConfiguration"] = &tr
			}
			_ = json.NewEncoder(w).Encode(h)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
			creates.Add(1)
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastBody = string(raw)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(fleet.Session{
				SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
				State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &creates, &lastBody, &mu
}

func TestCreateForwardsIsolateConfigurationToAPeerThatCarriesIt(t *testing.T) {
	srv, creates, lastBody, mu := configurationPeer(t, true)
	d := New("peerbox", srv.URL)
	if _, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Cwd: "/work", IsolateConfiguration: true}); err != nil {
		t.Fatal(err)
	}
	if creates.Load() != 1 {
		t.Fatalf("creates = %d, want 1", creates.Load())
	}
	mu.Lock()
	body := *lastBody
	mu.Unlock()
	if !strings.Contains(body, `"isolateConfiguration":true`) {
		t.Errorf("create body %s does not carry isolateConfiguration", body)
	}
}

func TestCreateRefusesAConfigurationCreateToAPeerThatWouldDropIt(t *testing.T) {
	srv, creates, _, _ := configurationPeer(t, false)
	d := New("peerbox", srv.URL)

	_, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Cwd: "/work", IsolateConfiguration: true})
	if kindOf(err) != fleet.ErrorUnsupported {
		t.Fatalf("err = %v, want unsupported", err)
	}
	if creates.Load() != 0 {
		t.Fatalf("the refused create reached the peer %d time(s)", creates.Load())
	}
	// A create that does not require it is unaffected, and does not carry the key.
	if _, err := d.Create(context.Background(), caller, "k2", fleet.SessionSpec{Cwd: "/work"}); err != nil {
		t.Fatalf("plain create: %v", err)
	}
	if creates.Load() != 1 {
		t.Fatalf("plain create did not reach the peer")
	}
}

// A create's statusLinePlanLimits across a federation hop (muster #594): a peer that
// predates the field would answer 201 and start a session with no relay, which
// reads as the opt-in being off to a caller who asked for figures.

func statusLinePeer(t *testing.T, supports bool) (*httptest.Server, *atomic.Int32, *string, *sync.Mutex) {
	t.Helper()
	var creates atomic.Int32
	var mu sync.Mutex
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/health":
			h := map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024}
			if supports {
				tr := true
				h["supportsStatusLinePlanLimits"] = &tr
			}
			_ = json.NewEncoder(w).Encode(h)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
			creates.Add(1)
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastBody = string(raw)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(fleet.Session{
				SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
				State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &creates, &lastBody, &mu
}

func TestCreateForwardsStatusLinePlanLimitsToAPeerThatCarriesIt(t *testing.T) {
	for _, want := range []bool{true, false} {
		srv, creates, lastBody, mu := statusLinePeer(t, true)
		d := New("peerbox", srv.URL)
		w := want
		if _, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Cwd: "/work", StatusLinePlanLimits: &w}); err != nil {
			t.Fatal(err)
		}
		if creates.Load() != 1 {
			t.Fatalf("creates = %d, want 1", creates.Load())
		}
		mu.Lock()
		body := *lastBody
		mu.Unlock()
		if !strings.Contains(body, fmt.Sprintf(`"statusLinePlanLimits":%v`, want)) {
			t.Errorf("create body %s does not carry statusLinePlanLimits:%v", body, want)
		}
	}
}

func TestCreateRefusesAStatusLinePlanLimitsCreateToAPeerThatWouldDropIt(t *testing.T) {
	srv, creates, lastBody, mu := statusLinePeer(t, false)
	d := New("peerbox", srv.URL)

	yes := true
	_, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Cwd: "/work", StatusLinePlanLimits: &yes})
	if kindOf(err) != fleet.ErrorUnsupported {
		t.Fatalf("err = %v, want unsupported", err)
	}
	if err == nil || !strings.Contains(err.Error(), "statusLinePlanLimits") {
		t.Errorf("err = %v, want a reason that names the field", err)
	}
	if creates.Load() != 0 {
		t.Fatalf("the refused create reached the peer %d time(s)", creates.Load())
	}
	// An explicit false, and a create that says nothing, ask for what the old peer does anyway.
	no := false
	for i, spec := range []fleet.SessionSpec{
		{Cwd: "/work", StatusLinePlanLimits: &no},
		{Cwd: "/work"},
	} {
		if _, err := d.Create(context.Background(), caller, fmt.Sprintf("k%d", i+2), spec); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if creates.Load() != 2 {
		t.Fatalf("creates = %d, want 2", creates.Load())
	}
	mu.Lock()
	body := *lastBody
	mu.Unlock()
	if strings.Contains(body, "statusLinePlanLimits") {
		t.Errorf("a create that said nothing carries the key: %s", body)
	}
}

// A peer that has since upgraded is not refused on stale evidence: the refusal
// re-asks, and the answer is learned with the rest of the peer's health.
func TestStatusLinePlanLimitsIsAskedAgainAfterARefusal(t *testing.T) {
	var supports atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/health":
			h := map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024}
			if supports.Load() {
				h["supportsStatusLinePlanLimits"] = true
			}
			_ = json.NewEncoder(w).Encode(h)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(fleet.Session{
				SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
				State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	d := New("peerbox", srv.URL)
	yes := true
	if _, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Cwd: "/work", StatusLinePlanLimits: &yes}); kindOf(err) != fleet.ErrorUnsupported {
		t.Fatalf("err = %v, want unsupported", err)
	}
	supports.Store(true)
	if _, err := d.Create(context.Background(), caller, "k2", fleet.SessionSpec{Cwd: "/work", StatusLinePlanLimits: &yes}); err != nil {
		t.Fatalf("after the peer upgraded: %v", err)
	}
}
