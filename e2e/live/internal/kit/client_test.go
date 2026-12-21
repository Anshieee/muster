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
