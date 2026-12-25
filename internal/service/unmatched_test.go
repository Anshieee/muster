package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #744: what the router refuses on its own, an unknown path and a wrong
// method, answers in the error envelope, and everything else is the router's.

func TestUnknownPathAnswersInTheEnvelope(t *testing.T) {
	_, srv, _ := openAPIRig(t, Config{Token: testToken})
	for _, token := range []string{testToken, ""} {
		for _, path := range []string{"/", "/v1", "/v1/nope", "/v2/sessions", "/v1/machines/m/sessions/a/nope"} {
			code, raw := labelCall(t, http.MethodGet, srv.URL+path, token, nil, nil)
			if code != http.StatusNotFound {
				t.Fatalf("GET %s = %d %s, want 404", path, code, raw)
			}
			env := decodeEnvelope(t, raw)
			if env.Error.Kind != fleet.ErrorNotFound || env.Error.Reason != fleet.ReasonNoSuchRoute {
				t.Errorf("GET %s: kind %q reason %q", path, env.Error.Kind, env.Error.Reason)
			}
			if !strings.Contains(env.Error.Message, openAPIPath) {
				t.Errorf("GET %s: the message does not name the description: %q", path, env.Error.Message)
			}
		}
	}
}

func TestWrongMethodAnswersInTheEnvelopeAndKeepsAllow(t *testing.T) {
	_, _, m := openAPIRig(t, Config{Token: testToken})
	for _, one := range []struct{ method, path string }{
		{http.MethodPost, "/v1/health"},
		{http.MethodPatch, "/v1/sessions"},
		{http.MethodPut, "/v1/machines/m/sessions/a"},
		{http.MethodGet, "/v1/mcp"},
		{http.MethodDelete, openAPIPath},
	} {
		plain := httptest.NewRecorder()
		m.ServeMux.ServeHTTP(plain, httptest.NewRequest(one.method, one.path, nil))
		got := httptest.NewRecorder()
		m.ServeHTTP(got, httptest.NewRequest(one.method, one.path, nil))
		if got.Code != http.StatusMethodNotAllowed || plain.Code != got.Code {
			t.Fatalf("%s %s = %d (router alone: %d), want 405", one.method, one.path, got.Code, plain.Code)
		}
		if got.Header().Get("Allow") == "" || got.Header().Get("Allow") != plain.Header().Get("Allow") {
			t.Errorf("%s %s: Allow = %q, the router says %q", one.method, one.path,
				got.Header().Get("Allow"), plain.Header().Get("Allow"))
		}
		env := decodeEnvelope(t, got.Body.Bytes())
		if env.Error.Kind != fleet.ErrorInvalid || env.Error.Reason != fleet.ReasonMethodNotAllowed ||
			!strings.Contains(env.Error.Message, openAPIPath) {
			t.Errorf("%s %s: %+v", one.method, one.path, env.Error)
		}
		if got.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%s %s: Content-Type = %q", one.method, one.path, got.Header().Get("Content-Type"))
		}
	}
}

// Redirects, HEAD on a GET route and the trailing-slash patterns are untouched.
func TestRouterBehaviourIsOtherwiseUnchanged(t *testing.T) {
	_, _, m := openAPIRig(t, Config{Token: testToken})
	for _, one := range []struct{ method, path string }{
		{http.MethodHead, "/v1/health"},
		{http.MethodGet, "/v1//health"},
		{http.MethodGet, "/v1//nope"},
		{http.MethodGet, "/v1/x/../nope"},
		{http.MethodGet, "/v1/debug/pprof"},
		{http.MethodGet, "/v1/debug/pprof/"},
		{http.MethodPost, "/v1/debug/pprof"},
		{http.MethodOptions, "*"},
	} {
		do := func(h http.Handler) *httptest.ResponseRecorder {
			r := httptest.NewRequest(one.method, one.path, nil)
			r.Header.Set("Authorization", "Bearer "+testToken)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			return rec
		}
		plain, got := do(m.ServeMux), do(m)
		refused := plain.Code == http.StatusNotFound || plain.Code == http.StatusMethodNotAllowed
		if refused && plain.Header().Get("Content-Type") != "application/json" {
			// A refusal of the router's own, in plain text: the one thing that changes.
			if got.Code != plain.Code || got.Header().Get("Content-Type") != "application/json" {
				t.Errorf("%s %s = %d %q", one.method, one.path, got.Code, got.Header().Get("Content-Type"))
			}
			continue
		}
		if got.Code != plain.Code || got.Header().Get("Location") != plain.Header().Get("Location") {
			t.Errorf("%s %s = %d %q, the router alone says %d %q", one.method, one.path,
				got.Code, got.Header().Get("Location"), plain.Code, plain.Header().Get("Location"))
		}
	}
}

// A caller's path never becomes a metrics label.
func TestUnmatchedRequestsAddNoMetricRows(t *testing.T) {
	svc, srv, _ := openAPIRig(t, Config{Token: testToken})
	before := len(rowsOf(svc))
	for i := range 20 {
		labelCall(t, http.MethodGet, fmt.Sprintf("%s/v1/nope-%d", srv.URL, i), testToken, nil, nil)
		labelCall(t, http.MethodPatch, srv.URL+"/v1/health", testToken, nil, nil)
	}
	if after := len(rowsOf(svc)); after != before {
		t.Errorf("unmatched requests added %d metric rows", after-before)
	}
}
