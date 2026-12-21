package kit

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientSendsAuthAndHeaders(t *testing.T) {
	var got http.Header
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "s3cr3t", 10*time.Second)
	resp, err := c.Do(context.Background(), "POST", "/v1/thing", map[string]string{"a": "b"},
		map[string]string{"Idempotency-Key": "k1"})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if resp.Status != 200 || !resp.OK() {
		t.Fatalf("status = %d", resp.Status)
	}
	if got.Get("Authorization") != "Bearer s3cr3t" {
		t.Errorf("authorization = %q", got.Get("Authorization"))
	}
	if got.Get("Idempotency-Key") != "k1" {
		t.Errorf("idempotency key = %q", got.Get("Idempotency-Key"))
	}
	if got.Get("Content-Type") != "application/json" {
		t.Errorf("content-type = %q", got.Get("Content-Type"))
	}
	if got.Get("Fleet-Deadline-Ms") == "" {
		t.Errorf("deadline header missing")
	}
	if string(gotBody) != `{"a":"b"}` {
		t.Errorf("body = %s", gotBody)
	}
}

func TestClientTokenNeverLeaks(t *testing.T) {
	c := NewClient("http://example.invalid", "tok-secret", time.Second)
	if strings.Contains(c.String(), "tok-secret") {
		t.Fatalf("String() leaks the token: %s", c.String())
	}
	// A transport error mentions the URL; it must not carry the token.
	_, err := c.Get(context.Background(), "/x")
	if err != nil && strings.Contains(err.Error(), "tok-secret") {
		t.Fatalf("error leaks the token: %v", err)
	}
}

func TestResponseExpectAndDecode(t *testing.T) {
	r := &Response{Status: 404, Body: []byte(`{"error":"no"}`)}
	if err := r.Expect(200, 201); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("Expect = %v", err)
	}
	if err := r.AsStatusError(); err == nil || !IsNotFound(err) {
		t.Fatalf("AsStatusError/IsNotFound = %v", err)
	}
	var v struct {
		Error string `json:"error"`
	}
	if err := r.Decode(&v); err != nil || v.Error != "no" {
		t.Fatalf("Decode = %v (%+v)", err, v)
	}
	bad := &Response{Status: 200, Body: []byte(`{`)}
	if err := bad.Decode(&v); err == nil {
		t.Fatalf("Decode accepted malformed JSON")
	}
	ok := &Response{Status: 204}
	if err := ok.AsStatusError(); err != nil {
		t.Fatalf("2xx treated as error: %v", err)
	}
}

func TestClientPassesRawBytesVerbatim(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "", time.Second)
	if _, err := c.Post(context.Background(), "/x", []byte("raw-body")); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if string(got) != "raw-body" {
		t.Fatalf("body = %q", got)
	}
}

func TestClientDecodesJSONReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"hello": "world"})
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "", time.Second)
	resp, err := c.Get(context.Background(), "/x")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var v map[string]string
	if err := resp.Decode(&v); err != nil || v["hello"] != "world" {
		t.Fatalf("Decode = %v %v", err, v)
	}
}

func TestErrorKindAndReason(t *testing.T) {
	body := []byte(`{"error":{"kind":"unauthorized","message":"grant missing: create"}}`)
	if got := ErrorKind(body); got != ErrorUnauthorized {
		t.Errorf("ErrorKind = %q, want %q", got, ErrorUnauthorized)
	}
	if got := ErrorReason(body); got != "grant missing: create" {
		t.Errorf("ErrorReason = %q", got)
	}
	// A body with no message falls back to the kind, then to the raw text.
	if got := ErrorReason([]byte(`{"error":{"kind":"not_found"}}`)); got != "not_found" {
		t.Errorf("ErrorReason(kind only) = %q", got)
	}
	if got := ErrorReason([]byte(`plain text`)); got != "plain text" {
		t.Errorf("ErrorReason(raw) = %q", got)
	}
	if got := ErrorKind([]byte(`not json`)); got != "" {
		t.Errorf("ErrorKind(bad) = %q, want empty", got)
	}
	long := ErrorReason([]byte(strings.Repeat("x", 500)))
	if len(long) > 203 || !strings.HasSuffix(long, "…") {
		t.Errorf("ErrorReason did not cap a long body: %d bytes %q", len(long), long[len(long)-3:])
	}
}

func TestGrantRefusal(t *testing.T) {
	body := []byte(`{"error":{"kind":"unauthorized","message":"grant missing: relay"}}`)

	// A relayed refusal is a Skip carrying the service's message.
	err := GrantRefusal(401, body, true)
	if err == nil {
		t.Fatalf("relayed 401 was not classified")
	}
	sk, ok := Skipped(err)
	if !ok {
		t.Fatalf("relayed 401 should skip, got %T: %v", err, err)
	}
	if !strings.Contains(sk.Reason, "grant missing: relay") {
		t.Fatalf("skip reason = %q, want the service's message", sk.Reason)
	}

	// The entry's own refusal is a plain error, so the case fails.
	err = GrantRefusal(401, body, false)
	if err == nil {
		t.Fatalf("entry 401 was not classified")
	}
	if _, ok := Skipped(err); ok {
		t.Fatalf("entry 401 must not skip: %v", err)
	}

	// A 403 is accepted defensively, even with no parseable body.
	if err := GrantRefusal(403, nil, true); err == nil {
		t.Fatalf("a 403 was not classified")
	}
	// A kind of `unauthorized` at any status is a refusal.
	if err := GrantRefusal(400, body, true); err == nil {
		t.Fatalf("kind unauthorized at 400 was not classified")
	}
	// Anything else is not this helper's business.
	for _, status := range []int{200, 400, 404, 409, 500, 501} {
		if err := GrantRefusal(status, []byte(`{"error":{"kind":"invalid"}}`), true); err != nil {
			t.Errorf("status %d wrongly classified: %v", status, err)
		}
	}
}
