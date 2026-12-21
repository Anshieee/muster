package opencode

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestWire2Request_MovesDirectoryIntoTheCreateBody(t *testing.T) {
	body := map[string]any{"title": "t", "agent": "a"}
	path, got, err := wire2Request("POST", "/session?directory=%2Fwork%2Fdir", body)
	if err != nil {
		t.Fatalf("wire2Request: %v", err)
	}
	if path != "/api/session" {
		t.Errorf("path = %q, want /api/session", path)
	}
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("body = %T, want a map", got)
	}
	loc, ok := m["location"].(map[string]any)
	if !ok || loc["directory"] != "/work/dir" {
		t.Errorf("location.directory = %v, want /work/dir", m["location"])
	}
	if m["title"] != "t" || m["agent"] != "a" {
		t.Errorf("the create fields were not carried: %v", m)
	}
	// The caller's map is not mutated (a shared idempotency request relies on it).
	if _, moved := body["location"]; moved {
		t.Errorf("the caller's body was mutated: %v", body)
	}
}

func TestWire2Request_RoutesByMethodAndPath(t *testing.T) {
	cases := []struct {
		method, path, want string
	}{
		{"GET", "/session", "/api/session"},
		{"GET", "/session/status", "/api/session/active"},
		{"GET", "/session/ses_1", "/api/session/ses_1"},
		{"DELETE", "/session/ses_1", "/api/session/ses_1"},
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

// A 1.x route no part has registered is answered `unsupported`, naming the
// route, rather than sent on untranslated (muster #696 item 4). A session's
// shell route is not one the 2.x translation covers — no part of the plan
// registers it — so it stays unregistered and is the example here. It must not
// be a route a later part owns: every route a part registers is registered at
// package init, so naming one here would make the refusal a registration.
func TestWire2Request_UnregisteredRouteNamesTheRoute(t *testing.T) {
	_, _, err := wire2Request("POST", "/session/ses_1/shell?limit=1", nil)
	var missing *wire2UnsupportedRoute
	if !errors.As(err, &missing) {
		t.Fatalf("an unregistered route gave %v, want a wire2UnsupportedRoute", err)
	}
	if !strings.Contains(err.Error(), "POST /session/ses_1/shell") {
		t.Errorf("the refusal does not name the route: %q", err)
	}
	// The query is not part of the route's name.
	if strings.Contains(err.Error(), "limit=1") {
		t.Errorf("the refusal named the query string: %q", err)
	}
}

// Two parts never register the same 1.x key: a duplicate is a programming error
// and panics at package init, where it is found once (muster #696 item 4).
func TestRegisterWire2Route_PanicsOnADuplicate(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("registering a route another part already owns did not panic")
		}
	}()
	// GET /session is launch's own, registered in init.
	registerWire2Route("GET", "/session", wire2Route{toRequest: wire2NoBody})
}

func TestWire2Response_UnwrapsData(t *testing.T) {
	raw := []byte(`{"data":{"version":"2.6.6","pid":42}}`)
	got := wire2Unwrap(raw)
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m["version"] != "2.6.6" || m["pid"] != float64(42) {
		t.Errorf("unwrapped = %v", m)
	}
}

func TestWire2Response_UnwrappedPassesThrough(t *testing.T) {
	raw := []byte(`{"version":"2.6.6"}`)
	if got := wire2Unwrap(raw); string(got) != string(raw) {
		t.Errorf("an unwrapped answer changed: %s", got)
	}
	// An array has no `data` key and is handed back as it is.
	arr := []byte(`[1,2,3]`)
	if got := wire2Unwrap(arr); string(got) != string(arr) {
		t.Errorf("an array changed: %s", got)
	}
}

func TestWire2Response_SessionMovesLocationDirectory(t *testing.T) {
	raw := []byte(`{"data":{"id":"ses_1","title":"t","agent":"a","location":{"directory":"/w"},"parentID":"p","time":{"created":5,"updated":6},"cost":9}}`)
	out, err := wire2Response("GET", "/session/ses_1", raw)
	if err != nil {
		t.Fatalf("wire2Response: %v", err)
	}
	var s wireSession
	if err := json.Unmarshal(out, &s); err != nil {
		t.Fatalf("decode into wireSession: %v (out=%s)", err, out)
	}
	if s.ID != "ses_1" || s.Directory != "/w" || s.Title != "t" || s.Agent != "a" || s.ParentID != "p" || s.Time.Created != 5 {
		t.Errorf("mapped session = %+v", s)
	}
}

func TestWire2Response_ListMapsEachSession(t *testing.T) {
	raw := []byte(`{"data":[{"id":"a","location":{"directory":"/1"}},{"id":"b","location":{"directory":"/2"}}]}`)
	out, err := wire2Response("GET", "/session", raw)
	if err != nil {
		t.Fatalf("wire2Response: %v", err)
	}
	var list []wireSession
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatalf("decode list: %v (out=%s)", err, out)
	}
	if len(list) != 2 || list[0].Directory != "/1" || list[1].Directory != "/2" {
		t.Errorf("mapped list = %+v", list)
	}
}

func TestWire2Response_StatusMapsRunningToBusy(t *testing.T) {
	raw := []byte(`{"data":{"ses_1":{"type":"running"},"ses_2":{"type":"other"}}}`)
	out, err := wire2Response("GET", "/session/status", raw)
	if err != nil {
		t.Fatalf("wire2Response: %v", err)
	}
	var m statusMap
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("decode statusMap: %v (out=%s)", err, out)
	}
	if m["ses_1"].Type != "busy" {
		t.Errorf("a running session mapped to %q, want busy", m["ses_1"].Type)
	}
	if m["ses_2"].Type != "other" {
		t.Errorf("an unknown type changed to %q", m["ses_2"].Type)
	}
}

// fixtureSessionCreate is the 2.x session object a real 2.6.6 server answered a
// create with, read from the recording in testdata/v2 (muster #696 item 6). It
// is the wire, not a hand-written shape, so a translator test over it is a test
// over what the runtime really sends.
func fixtureSessionCreate(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/v2/text-turn.json")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	var rec struct {
		Steps []struct {
			Method   string         `json:"method"`
			Path     string         `json:"path"`
			Response map[string]any `json:"response"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("parsing the fixture: %v", err)
	}
	for _, s := range rec.Steps {
		if s.Method != "POST" || s.Path != "/api/session" {
			continue
		}
		if data, ok := s.Response["data"].(map[string]any); ok {
			return data
		}
	}
	t.Fatal("the fixture holds no POST /api/session answer")
	return nil
}

// muster #696 item 6, over a real 2.x answer: a field a translator does not
// recognise is left UNKNOWN — not copied, and nothing put in its place. The
// create answer carries cost, model, tokens, projectID and a location the driver
// does not read; the 1.x view must hold only the fields the driver uses, and no
// directory invented from a field it does not read.
func TestWire2Fixture_UnknownFieldsAreDroppedNeverGuessed(t *testing.T) {
	sess := fixtureSessionCreate(t)
	raw := []byte(mustJSON(t, map[string]any{"data": sess}))

	out, err := wire2Response("POST", "/session", raw)
	if err != nil {
		t.Fatalf("wire2Response: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("decode: %v (out=%s)", err, out)
	}
	for _, known := range []string{"id", "title", "time"} {
		if _, ok := m[known]; !ok {
			t.Errorf("the translator dropped a field the driver reads: %q (out=%s)", known, out)
		}
	}
	for _, unknown := range []string{"cost", "model", "tokens", "projectID", "location"} {
		if _, ok := m[unknown]; ok {
			t.Errorf("the translator carried a field it does not read: %q (out=%s)", unknown, out)
		}
	}
	if _, guessed := m["directory"]; guessed {
		t.Errorf("a directory was invented from a field the driver does not read: out=%s", out)
	}
}

// muster #696 item 6, the other half: a field the 2.x object does not carry is
// left UNKNOWN in the 1.x view — the key is absent, not filled in with an empty
// or a guessed value. A session whose directory the wire did not report reads as
// one with no directory, which the caller already handles.
func TestWire2Fixture_MissingFieldIsNotInvented(t *testing.T) {
	sess := fixtureSessionCreate(t)
	delete(sess, "location") // the wire reports no directory for this session
	raw := []byte(mustJSON(t, map[string]any{"data": sess}))

	out, err := wire2Response("POST", "/session", raw)
	if err != nil {
		t.Fatalf("wire2Response: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("decode: %v (out=%s)", err, out)
	}
	if v, present := m["directory"]; present {
		t.Errorf("a directory was invented for a session the wire gave none: %v (out=%s)", v, out)
	}
}

// muster #698: in isolated mode a server serves ONE session's tree, so any other
// running session on it is a sub-task's — the parent of a running subagent reads
// busy. The parent's own running state, and a session the map calls idle, are not.
func TestChildrenRunning_IsolatedReadsAnyOtherRunningSessionAsAChild(t *testing.T) {
	d := &Driver{} // isolated: d.shared is nil
	if !d.childrenRunning(statusMap{"ses_c": {Type: "busy"}}, "ses_p") {
		t.Error("a running session on the parent's own server was not read as its sub-task")
	}
	if d.childrenRunning(statusMap{"ses_p": {Type: "busy"}}, "ses_p") {
		t.Error("the parent's own running state was read as a sub-task")
	}
	if d.childrenRunning(statusMap{"ses_c": {Type: "idle"}}, "ses_p") {
		t.Error("an idle session was read as a running sub-task")
	}
	if d.childrenRunning(statusMap{}, "ses_p") {
		t.Error("an empty status map reads as a running sub-task")
	}
}

// muster #698: in shared mode one server serves every session, so a running session
// is a child only when the record's kid map says so — an unrelated busy session is
// not read as one. The map is filled lazily, which the isolated case above covers
// the gap for.
func TestChildrenRunning_SharedNeedsTheRecordToKnowTheChild(t *testing.T) {
	d := &Driver{shared: &server{}}
	m := statusMap{"ses_c": {Type: "busy"}}
	if d.childrenRunning(m, "ses_p") {
		t.Error("an unrelated running session was read as a sub-task in shared mode")
	}
	d.kids.note("ses_c", "ses_p")
	if !d.childrenRunning(m, "ses_p") {
		t.Error("a running sub-task the record knows was not read as busy")
	}
}
