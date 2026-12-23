package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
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
	lastURI   string
	lastBody  string
	lastUser  string
	lastPass  string
	reply     func(w http.ResponseWriter, path string)
	// replyURI is preferred over reply when set: it answers by the whole request
	// URI, so a test can drive a paged route whose pages differ only by query.
	replyURI func(w http.ResponseWriter, uri string)
}

func (s *wire2StandIn) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	uri := r.URL.RequestURI()
	s.mu.Lock()
	s.lastPath = r.URL.Path
	s.lastQuery = r.URL.RawQuery
	s.lastURI = uri
	s.lastBody = string(body)
	s.lastUser, s.lastPass, _ = r.BasicAuth()
	reply := s.reply
	replyURI := s.replyURI
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if replyURI != nil {
		replyURI(w, uri)
		return
	}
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
	if want := string(wire2Workdir(wire2, fleet.AbsolutePath("/w"))); loc["directory"] != want {
		t.Errorf("the server was sent %s, want location.directory %s", s.lastBody, want)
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

// A whole message-list read follows the cursor to the end of the list: 2.x serves
// the list newest-first one page at a time (muster #699). The seam asks for a full
// page, then asks again with each cursor until an empty page ends it, and the
// merged list is the whole record in 1.x oldest-first order.
func TestWire2Exchange_MessageListFollowsTheCursorToTheEnd(t *testing.T) {
	pages := map[string]string{
		"/api/session/ses_1/message?limit=200":           `{"data":[{"type":"user","id":"msg_n","text":"newest"},{"type":"user","id":"msg_n1","text":"second"}],"cursor":{"next":"c2"}}`,
		"/api/session/ses_1/message?cursor=c2&limit=200": `{"data":[{"type":"user","id":"msg_old","text":"older"}],"cursor":{"next":"c3"}}`,
		"/api/session/ses_1/message?cursor=c3&limit=200": `{"data":[{"type":"user","id":"msg_oldest","text":"oldest"}],"cursor":{"next":"c4"}}`,
		// 2.x offers a cursor even on the last page, and the page after it is empty.
		"/api/session/ses_1/message?cursor=c4&limit=200": `{"data":[],"cursor":{"next":null}}`,
	}
	var mu sync.Mutex
	var asked []string
	s := &wire2StandIn{replyURI: func(w http.ResponseWriter, uri string) {
		mu.Lock()
		asked = append(asked, uri)
		mu.Unlock()
		body, ok := pages[uri]
		if !ok {
			t.Errorf("the 2.x server was asked an unexpected page %q", uri)
			w.Write([]byte(`{"data":[]}`))
			return
		}
		w.Write([]byte(body))
	}}
	d, srv := newWire2Driver(t, s)

	var got []wireMessage
	if err := d.do(context.Background(), srv, "GET", "/session/ses_1/message", nil, &got); err != nil {
		t.Fatalf("do: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("the whole read gave %d messages, want 4 across the pages", len(got))
	}
	// Oldest first after the reversal: the reader must see the whole record, not
	// only the first page.
	if got[0].Info.ID != "msg_oldest" || got[len(got)-1].Info.ID != "msg_n" {
		t.Errorf("the merged list is %q..%q, want oldest..newest", got[0].Info.ID, got[len(got)-1].Info.ID)
	}
	want := []string{
		"/api/session/ses_1/message?limit=200",
		"/api/session/ses_1/message?cursor=c2&limit=200",
		"/api/session/ses_1/message?cursor=c3&limit=200",
		"/api/session/ses_1/message?cursor=c4&limit=200",
	}
	if !reflect.DeepEqual(asked, want) {
		t.Errorf("pages asked = %v, want %v", asked, want)
	}
}

// A page after the first that the runtime returns in a shape the translator cannot
// read fails the read: the pages that WERE readable are never presented as the
// whole record (muster #699).
func TestWire2Exchange_AnUnreadablePageFailsTheRead(t *testing.T) {
	pages := map[string]string{
		"/api/session/ses_1/message?limit=200":           `{"data":[{"type":"user","id":"msg_n","text":"newest"}],"cursor":{"next":"c2"}}`,
		"/api/session/ses_1/message?cursor=c2&limit=200": `{"data":{"oops":1}}`,
	}
	s := &wire2StandIn{replyURI: func(w http.ResponseWriter, uri string) {
		body, ok := pages[uri]
		if !ok {
			t.Errorf("the 2.x server was asked an unexpected page %q", uri)
			w.Write([]byte(`{"data":[]}`))
			return
		}
		w.Write([]byte(body))
	}}
	d, srv := newWire2Driver(t, s)

	var got []wireMessage
	if err := d.do(context.Background(), srv, "GET", "/session/ses_1/message", nil, &got); err == nil {
		t.Fatalf("a read whose second page is unreadable returned %d messages; want an error", len(got))
	}
}

// wire2MergePages refuses a page it cannot read rather than dropping it: a merge
// that silently loses a page presents a partial list as the whole (muster #699).
func TestWire2MergePages_RefusesAnUnreadablePage(t *testing.T) {
	if _, err := wire2MergePages([][]byte{
		[]byte(`{"data":[{"type":"user","id":"msg_n"}]}`),
		[]byte(`{"data":{"oops":1}}`),
	}); err == nil {
		t.Fatal("a merge over an unreadable page returned no error")
	}
	merged, err := wire2MergePages([][]byte{
		[]byte(`{"data":[{"type":"user","id":"msg_n"}]}`),
		[]byte(`{"data":[{"type":"user","id":"msg_o"}]}`),
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if data, ok := wire2PageData(merged); !ok || len(data) != 2 {
		t.Fatalf("merge = %s, want both messages", merged)
	}
}

// A read whose tail is reached within one page does not ask for another: the
// caller's `limit` is a bound on how much is read, not just on how much is kept
// (muster #699). The page size the request carries is the caller's own window.
func TestWire2Exchange_LimitStopsAskingForPages(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	s := &wire2StandIn{replyURI: func(w http.ResponseWriter, uri string) {
		mu.Lock()
		asked = append(asked, uri)
		mu.Unlock()
		// One message, and a cursor offering more: a one-message limit must not
		// follow it.
		w.Write([]byte(`{"data":[{"type":"user","id":"msg_1","text":"the only one"}],"cursor":{"next":"c2"}}`))
	}}
	d, srv := newWire2Driver(t, s)

	var got []wireMessage
	if err := d.do(context.Background(), srv, "GET", "/session/ses_1/message?limit=1", nil, &got); err != nil {
		t.Fatalf("do: %v", err)
	}
	if len(got) != 1 || got[0].Info.ID != "msg_1" {
		t.Errorf("limit=1 read %d messages, want the newest one", len(got))
	}
	if len(asked) != 1 {
		t.Errorf("limit=1 asked for %d pages, want 1 (the tail is reached): %v", len(asked), asked)
	}
	if len(asked) == 1 && asked[0] != "/api/session/ses_1/message?limit=1" {
		t.Errorf("the one page asked was %q, want the caller's own window", asked[0])
	}
}
