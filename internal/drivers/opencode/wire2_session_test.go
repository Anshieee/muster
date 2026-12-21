package opencode

import (
	"encoding/json"
	"testing"
)

func TestWire2Request_MovesDirectoryIntoTheCreateBody(t *testing.T) {
	body := map[string]any{"title": "t", "agent": "a"}
	path, got := wire2Request("POST", "/session?directory=%2Fwork%2Fdir", body)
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
		{"GET", "/session/ses_1/message?limit=1", "/api/session/ses_1/message?limit=1"},
	}
	for _, c := range cases {
		got, _, _ := wire2RequestPath(c.method, c.path)
		if got != c.want {
			t.Errorf("%s %s -> %q, want %q", c.method, c.path, got, c.want)
		}
	}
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
