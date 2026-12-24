package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// muster #639: with the messaging tool on, the loopback listeners are bound
// before the rest, and the drivers are told the address they answer on.

func TestSplitLoopback(t *testing.T) {
	first, rest := splitLoopback([]string{"10.0.0.1:47300", "127.0.0.1:47300", "0.0.0.0:47301", ":47302", "[::1]:47303", "localhost:0", "peer.invalid:1"})
	if want := []string{"127.0.0.1:47300", "0.0.0.0:47301", ":47302", "[::1]:47303", "localhost:0"}; !reflect.DeepEqual(first, want) {
		t.Errorf("loopback = %v, want %v", first, want)
	}
	if want := []string{"10.0.0.1:47300", "peer.invalid:1"}; !reflect.DeepEqual(rest, want) {
		t.Errorf("rest = %v, want %v", rest, want)
	}
}

func TestLoopbackURL(t *testing.T) {
	up := func(addrs ...string) []addrStatus {
		var out []addrStatus
		for _, a := range addrs {
			out = append(out, addrStatus{Listening: a})
		}
		return out
	}
	for name, tc := range map[string]struct {
		listening []addrStatus
		want      string
	}{
		"nothing":           {nil, ""},
		"not loopback":      {up("10.0.0.1:47300"), ""},
		"loopback":          {up("10.0.0.1:47300", "127.0.0.1:51000"), "http://127.0.0.1:51000/v1/mcp"},
		"a wildcard":        {up("[::]:47300"), "http://127.0.0.1:47300/v1/mcp"},
		"four before six":   {up("[::1]:1", "127.0.0.1:2"), "http://127.0.0.1:2/v1/mcp"},
		"only six":          {up("[::1]:1"), "http://[::1]:1/v1/mcp"},
		"a waiting address": {up("", "127.0.0.1:2"), "http://127.0.0.1:2/v1/mcp"},
	} {
		if got := loopbackURL(tc.listening, "/v1/mcp"); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestHandlerSwitch(t *testing.T) {
	h := &handlerSwitch{}
	answer := func(body string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	for _, want := range []string{"starting", "ready"} {
		h.use(answer(want))
		resp, err := http.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(got) != want {
			t.Errorf("answered %q, want %q", got, want)
		}
	}
}
