package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// These exercise the whole exchange seam against a stand-in 2.x server: the
// driver's call sites ask in their 1.x shapes, the seam translates on the way
// out and back, and the answer the caller decodes is the 1.x one. No real
// binary is needed (the same reasoning the shared-server seams already use,
// fake_server_test.go). muster #696.

// wire2StandIn is a server that speaks only 2.x and records what it was asked.
type wire2StandIn struct {
	mu        sync.Mutex
	lastPath  string
	lastQuery string
	lastBody  string
	lastUser  string
	lastPass  string
	reply     func(w http.ResponseWriter, path string)
}

func (s *wire2StandIn) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.lastPath = r.URL.Path
	s.lastQuery = r.URL.RawQuery
	s.lastBody = string(body)
	s.lastUser, s.lastPass, _ = r.BasicAuth()
	reply := s.reply
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	reply(w, r.URL.Path)
}

func newWire2Driver(t *testing.T, s *wire2StandIn) (*Driver, *server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(srv.Close)
	d, err := New(context.Background(), "test-machine",
		WithBaseURL(srv.URL),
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

func TestWire2Exchange_StatusIsAskedOfActiveAndMappedBackToBusy(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		if path != "/api/session/active" {
			t.Errorf("the 2.x server was asked %q, want /api/session/active", path)
		}
		w.Write([]byte(`{"data":{"ses_1":{"type":"running"}}}`))
	}}
	d, srv := newWire2Driver(t, s)

	var got statusMap
	if err := d.do(context.Background(), srv, "GET", "/session/status", nil, &got); err != nil {
		t.Fatalf("do: %v", err)
	}
	if got["ses_1"].Type != "busy" {
		t.Errorf("status = %+v, want ses_1 busy", got)
	}
	if s.lastPath != "/api/session/active" {
		t.Errorf("server saw %q", s.lastPath)
	}
}

func TestWire2Exchange_ReadSessionUnwrapsAndFlattensTheDirectory(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		if path != "/api/session/ses_1" {
			t.Errorf("the 2.x server was asked %q", path)
		}
		w.Write([]byte(`{"data":{"id":"ses_1","title":"t","agent":"a","location":{"directory":"/w"},"time":{"created":7}}}`))
	}}
	d, srv := newWire2Driver(t, s)

	var got wireSession
	if err := d.do(context.Background(), srv, "GET", "/session/ses_1", nil, &got); err != nil {
		t.Fatalf("do: %v", err)
	}
	if got.ID != "ses_1" || got.Directory != "/w" || got.Title != "t" || got.Agent != "a" {
		t.Errorf("session = %+v", got)
	}
}

func TestWire2Exchange_CreateMovesTheDirectoryIntoTheLocationBody(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		if path != "/api/session" {
			t.Errorf("the 2.x server was asked %q", path)
		}
		w.Write([]byte(`{"data":{"id":"ses_new","title":"t","agent":"a","location":{"directory":"/w"}}}`))
	}}
	d, srv := newWire2Driver(t, s)

	body := map[string]any{"title": "t", "agent": "a"}
	var got wireSession
	if err := d.do(context.Background(), srv, "POST", "/session?directory=%2Fw", body, &got); err != nil {
		t.Fatalf("do: %v", err)
	}
	if got.ID != "ses_new" || got.Directory != "/w" {
		t.Errorf("session = %+v", got)
	}
	// The server was sent the moved body; the caller's map was not touched.
	var sent map[string]any
	if err := json.Unmarshal([]byte(s.lastBody), &sent); err != nil {
		t.Fatalf("server body %q is not JSON: %v", s.lastBody, err)
	}
	loc, _ := sent["location"].(map[string]any)
	if loc["directory"] != "/w" {
		t.Errorf("the server was sent %s, want location.directory /w", s.lastBody)
	}
	if _, moved := body["location"]; moved {
		t.Errorf("the caller's body was mutated: %v", body)
	}
	// The 1.x caller name reaches the 2.x server as the name 2.x always answers
	// to: the driver was told `opencode`, and that is what it presented.
	if s.lastUser != wire2Username {
		t.Errorf("auth user = %q, want %q", s.lastUser, wire2Username)
	}
}

// A 1.x route no part has registered is refused at the seam with the typed
// `unsupported` answer, naming the route, and NEVER reaches the server (muster
// #696 item 4). Sending it untranslated could return a working-looking 1.x
// shape that the caller would read as the truth.
func TestWire2Exchange_UnregisteredRouteIsUnsupported(t *testing.T) {
	var called bool
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		called = true
		w.Write([]byte(`{}`))
	}}
	d, srv := newWire2Driver(t, s)

	// The permission route belongs to a later part, so it is unregistered here;
	// the query is not part of the route's name.
	err := d.do(context.Background(), srv, "GET", "/session/ses_1/permission?tool=bash", nil, nil)
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("an unregistered route gave %v, want fleet.ErrorUnsupported", err)
	}
	if !strings.Contains(err.Error(), "GET /session/ses_1/permission") {
		t.Errorf("the refusal does not name the route: %v", err)
	}
	if strings.Contains(err.Error(), "tool=bash") {
		t.Errorf("the refusal named the query string: %v", err)
	}
	if called {
		t.Errorf("an unregistered route was sent to the server")
	}
}
