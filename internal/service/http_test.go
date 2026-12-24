package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

const testToken = "test-token"

func newTestServer(t *testing.T) (*Service, *httptest.Server) {
	t.Helper()
	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 200}); err != nil {
		t.Fatalf("RegisterLocalDriver: %v", err)
	}
	mux := NewMux(svc, Config{Token: testToken, AllowLocalMutations: true})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return svc, srv
}

func authedRequest(t *testing.T, method, url string, body []byte) *http.Request {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func decodeError(t *testing.T, resp *http.Response) fleet.ErrorEnvelope {
	t.Helper()
	var env fleet.ErrorEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	return env
}

func TestHealth_OK(t *testing.T) {
	_, srv := newTestServer(t)

	req := authedRequest(t, http.MethodGet, srv.URL+"/v1/health", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := body["epoch"]; !ok {
		t.Error("health response missing epoch")
	}
}

// muster #224: a peer's own /v1/health is how internal/drivers/remote
// learns whether it may forward conversationId without it being silently
// dropped (requireConversationId) — the same protocol-level signal `labels`
// already is one field up.
func TestHealth_ReportsSupportsConversationId(t *testing.T) {
	_, srv := newTestServer(t)

	req := authedRequest(t, http.MethodGet, srv.URL+"/v1/health", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, ok := body["supportsConversationId"].(bool); !ok || !got {
		t.Errorf("supportsConversationId = %v (present=%v), want true", body["supportsConversationId"], ok)
	}
}

// muster #247: a peer's /v1/health is how internal/drivers/remote learns
// whether it may forward `settings` (requireLaunchSettings).
func TestHealth_ReportsSupportsLaunchSettings(t *testing.T) {
	_, srv := newTestServer(t)
	resp, err := http.DefaultClient.Do(authedRequest(t, http.MethodGet, srv.URL+"/v1/health", nil))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, ok := body["supportsLaunchSettings"].(bool); !ok || !got {
		t.Errorf("supportsLaunchSettings = %v (present=%v), want true", body["supportsLaunchSettings"], ok)
	}
}

// muster #254: what separates a peer that carries non-bypass settings from one
// that carries only #247's bypass-only field is this list on /v1/health.
func TestHealth_ReportsLaunchSettingsOutsideBypass(t *testing.T) {
	_, srv := newTestServer(t)
	resp, err := http.DefaultClient.Do(authedRequest(t, http.MethodGet, srv.URL+"/v1/health", nil))
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Keys []string `json:"launchSettingsOutsideBypass"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Keys) != 1 || body.Keys[0] != "crossSessionInbound" {
		t.Errorf("launchSettingsOutsideBypass = %v, want [crossSessionInbound]", body.Keys)
	}
}

// muster #247: bad shape and the bypass-only pairing are 400s that name the
// problem, before any driver is resolved.
func TestCreate_RefusesInvalidLaunchSettings(t *testing.T) {
	_, srv := newTestServer(t)
	for _, tc := range []struct{ name, body, want string }{
		{"no bypass", `{"cwd":"/w","settings":{"a":1}}`, "permissionMode"},
		// muster #254: outside bypass the refusal names the key that is out of bounds.
		{"no bypass names the key", `{"cwd":"/w","settings":{"crossSessionInbound":"accept","zzz":1}}`, `key \"zzz\"`},
		{"no bypass not an object", `{"cwd":"/w","settings":["a"]}`, "JSON object"},
		{"not an object", `{"cwd":"/w","permissionMode":"bypass","settings":["a"]}`, "JSON object"},
	} {
		req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", []byte(tc.body))
		req.Header.Set("Idempotency-Key", "k-settings-"+tc.name)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: Do: %v", tc.name, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), tc.want) {
			t.Errorf("%s: got %d %s, want 400 naming %q", tc.name, resp.StatusCode, raw, tc.want)
		}
	}
}

// countingStubDriver is stub.Driver plus a fixed set of counters — the
// smallest fake that exercises handleHealth's optional-capability branch
// (#9) without standing up a real tmux session to increment a real one.
type countingStubDriver struct {
	stub.Driver
	counts map[string]int64
}

func (d *countingStubDriver) Counters() map[string]int64 { return d.counts }

var _ driver.CounterReporter = (*countingStubDriver)(nil)

// TestHealth_ExposesRegisteredCounters is the fails-first case #9 asks for:
// a driver that reports counts must have them readable from /v1/health,
// broken down by runtime, alongside the startedAt this repo already carries
// — that pairing is what turns a raw count into a rate.
func TestHealth_ExposesRegisteredCounters(t *testing.T) {
	svc := New("test-machine")
	fake := &countingStubDriver{
		Driver: stub.Driver{DeadlineMs: 200},
		counts: map[string]int64{"initial_prompt.delivery_retried": 3},
	}
	if err := svc.RegisterLocalDriver("tmux", fake); err != nil {
		t.Fatalf("RegisterLocalDriver: %v", err)
	}
	mux := NewMux(svc, Config{Token: testToken, AllowLocalMutations: true})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	req := authedRequest(t, http.MethodGet, srv.URL+"/v1/health", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		StartedAt string                      `json:"startedAt"`
		Counters  map[string]map[string]int64 `json:"counters"`
		Drivers   []map[string]any            `json:"drivers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.StartedAt == "" {
		t.Error("health response missing startedAt — a count without it cannot become a rate")
	}
	got, ok := body.Counters["tmux"]
	if !ok {
		t.Fatalf("health response counters missing runtime %q; got %v", "tmux", body.Counters)
	}
	if got["initial_prompt.delivery_retried"] != 3 {
		t.Errorf("counters[tmux][initial_prompt.delivery_retried] = %d, want 3", got["initial_prompt.delivery_retried"])
	}
}

// TestHealth_OmitsRuntimesWithNoCounters is the negative half: a driver that
// does not implement CounterReporter (the stub) must not fabricate a zeroed
// entry — that would claim an observation nobody made.
func TestHealth_OmitsRuntimesWithNoCounters(t *testing.T) {
	_, srv := newTestServer(t) // registers plain stub.Driver under "stub"

	req := authedRequest(t, http.MethodGet, srv.URL+"/v1/health", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		Counters map[string]map[string]int64 `json:"counters"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := body.Counters["stub"]; ok {
		t.Errorf("counters reported an entry for a driver that never implemented CounterReporter: %v", body.Counters)
	}
}

func TestAuth_MissingTokenIs401(t *testing.T) {
	_, srv := newTestServer(t)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/health", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 — api-http.md §5: no unauthenticated mode, ever", resp.StatusCode)
	}
	env := decodeError(t, resp)
	if env.Error.Kind != fleet.ErrorUnauthorized {
		t.Fatalf("error kind = %q, want %q", env.Error.Kind, fleet.ErrorUnauthorized)
	}
}

func TestAuth_WrongTokenIs401(t *testing.T) {
	_, srv := newTestServer(t)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/health", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestCreateSession_MissingIdempotencyKeyIs400(t *testing.T) {
	_, srv := newTestServer(t)

	body, _ := json.Marshal(map[string]string{"runtime": "stub", "cwd": "/tmp"})
	req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", body)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (§10: Idempotency-Key is required, not optional)", resp.StatusCode)
	}
	env := decodeError(t, resp)
	if env.Error.Kind != fleet.ErrorInvalid {
		t.Fatalf("error kind = %q, want %q", env.Error.Kind, fleet.ErrorInvalid)
	}
}

// muster #114: an over-long prompt must be rejected outright, not
// accepted and left to strand in the composer.
func TestCreateSession_OverLongPromptIs400(t *testing.T) {
	_, srv := newTestServer(t)

	body, _ := json.Marshal(map[string]string{
		"runtime": "stub", "cwd": "/tmp",
		"prompt": strings.Repeat("x", defaultMaxInputBytes+1),
	})
	req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", body)
	req.Header.Set("Idempotency-Key", "key-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (#114: prompt over %d bytes must be rejected outright)", resp.StatusCode, defaultMaxInputBytes)
	}
	env := decodeError(t, resp)
	if env.Error.Kind != fleet.ErrorInvalid {
		t.Fatalf("error kind = %q, want %q", env.Error.Kind, fleet.ErrorInvalid)
	}
	if !strings.Contains(env.Error.Message, "prompt") || !strings.Contains(env.Error.Message, strconv.Itoa(defaultMaxInputBytes)) {
		t.Fatalf("message = %q, want it to name the field and the %d-byte limit", env.Error.Message, defaultMaxInputBytes)
	}
}

// muster #224: conversationId and resume answer the same question —
// which conversation this session's is — in two incompatible ways, so
// sending both is refused before any driver is even resolved.
func TestCreateSession_ConversationIdAndResumeIs400(t *testing.T) {
	_, srv := newTestServer(t)

	body, _ := json.Marshal(map[string]string{
		"runtime": "stub", "cwd": "/tmp",
		"conversationId": "7f3a1c22-0b9e-4d51-9f2a-8e6b1d4c5a70",
		"resume":         "some-other-conversation",
	})
	req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", body)
	req.Header.Set("Idempotency-Key", "key-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (#224: conversationId + resume is mutually exclusive)", resp.StatusCode)
	}
	env := decodeError(t, resp)
	if env.Error.Kind != fleet.ErrorInvalid {
		t.Fatalf("error kind = %q, want %q", env.Error.Kind, fleet.ErrorInvalid)
	}
}

// muster #224: a conversationId that is not UUID-shaped is refused at
// the boundary, before it can ever reach a driver that would pass it straight
// to a runtime's command line.
func TestCreateSession_MalformedConversationIdIs400(t *testing.T) {
	_, srv := newTestServer(t)

	body, _ := json.Marshal(map[string]string{
		"runtime": "stub", "cwd": "/tmp",
		"conversationId": "not-a-uuid",
	})
	req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", body)
	req.Header.Set("Idempotency-Key", "key-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (#224: conversationId must be UUID-shaped)", resp.StatusCode)
	}
	env := decodeError(t, resp)
	if env.Error.Kind != fleet.ErrorInvalid {
		t.Fatalf("error kind = %q, want %q", env.Error.Kind, fleet.ErrorInvalid)
	}
}

func TestCreateSession_StubReturnsUnsupported501(t *testing.T) {
	_, srv := newTestServer(t)

	body, _ := json.Marshal(map[string]string{"runtime": "stub", "cwd": "/tmp"})
	req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", body)
	req.Header.Set("Idempotency-Key", "key-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", resp.StatusCode)
	}
	env := decodeError(t, resp)
	if env.Error.Kind != fleet.ErrorUnsupported {
		t.Fatalf("error kind = %q, want %q", env.Error.Kind, fleet.ErrorUnsupported)
	}
}

func TestGetSession_UnknownMachineIs404(t *testing.T) {
	_, srv := newTestServer(t)

	req := authedRequest(t, http.MethodGet, srv.URL+"/v1/machines/nowhere/sessions/abc", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

func TestGetSession_AmbiguousRuntimeIs400(t *testing.T) {
	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("stub-a", &stub.Driver{DeadlineMs: 200}); err != nil {
		t.Fatalf("RegisterLocalDriver: %v", err)
	}
	if err := svc.RegisterLocalDriver("stub-b", &stub.Driver{DeadlineMs: 200}); err != nil {
		t.Fatalf("RegisterLocalDriver: %v", err)
	}
	mux := NewMux(svc, Config{Token: testToken, AllowLocalMutations: true})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	req := authedRequest(t, http.MethodGet, srv.URL+"/v1/machines/test-machine/sessions/abc", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 — two local runtimes and no ?runtime= hint is genuinely ambiguous (api-http.md §3.3)", resp.StatusCode)
	}

	// The disambiguated form must succeed in routing (still 501, since the
	// driver itself is unsupported, but no longer ambiguous).
	req2 := authedRequest(t, http.MethodGet, srv.URL+"/v1/machines/test-machine/sessions/abc?runtime=stub-a", nil)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 once ?runtime= disambiguates", resp2.StatusCode)
	}
}

func TestListSessions_StubReportsDegradedSource(t *testing.T) {
	_, srv := newTestServer(t)

	req := authedRequest(t, http.MethodGet, srv.URL+"/v1/sessions?scope=local", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 — a source that can't answer degrades the envelope, it does not fail the whole call (§3.3)", resp.StatusCode)
	}

	var col fleet.Collection[fleet.Session]
	if err := json.NewDecoder(resp.Body).Decode(&col); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if col.Complete() {
		t.Fatal("Complete() = true, want false — the only driver returned ErrUnsupported")
	}
	if len(col.Sources()) != 1 || col.Sources()[0].Status != fleet.SourceDegraded {
		t.Fatalf("Sources() = %+v, want exactly one degraded source", col.Sources())
	}
	if len(col.Items()) != 0 {
		t.Fatalf("Items() = %v, want empty", col.Items())
	}
}

func TestListSessions_InvalidScopeIs400(t *testing.T) {
	_, srv := newTestServer(t)

	req := authedRequest(t, http.MethodGet, srv.URL+"/v1/sessions?scope=bogus", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

// /v1/events used to answer "unsupported" honestly while no driver could
// stream. It streams now; what must hold is that it opens as SSE rather than
// buffering, since a buffered event stream is indistinguishable from a hung
// one.
func TestEventsOpensAsAStream(t *testing.T) {
	svc := New("testbox")
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/events", nil)
	req = req.WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content-type = %q, want text/event-stream", ct)
	}
}

func TestSendInput_RefusalIsNotAnHTTPError(t *testing.T) {
	// This skeleton's stub driver only ever returns ErrUnsupported (a
	// driver-level failure, correctly 501) — it cannot produce a refused
	// DeliveryReceipt to prove the 200-not-4xx rule end to end. That
	// requires a driver capable of returning DeliveryReceipt{Outcome:
	// refused} at all, which does not exist yet in this repo. Documented
	// here as a known gap, not silently skipped.
	t.Skip("no driver in this skeleton can produce a refused DeliveryReceipt; see comment")
}

// muster #114: an over-long `text` must be rejected outright, before
// any driver is even resolved — this needs no driver support to prove,
// unlike TestSendInput_RefusalIsNotAnHTTPError just above.
func TestSendInput_OverLongTextIs400(t *testing.T) {
	_, srv := newTestServer(t)

	body, _ := json.Marshal(map[string]interface{}{
		"text": strings.Repeat("x", defaultMaxInputBytes+1),
	})
	req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions/some-id/input", body)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (#114: text over %d bytes must be rejected outright)", resp.StatusCode, defaultMaxInputBytes)
	}
	env := decodeError(t, resp)
	if env.Error.Kind != fleet.ErrorInvalid {
		t.Fatalf("error kind = %q, want %q", env.Error.Kind, fleet.ErrorInvalid)
	}
	if !strings.Contains(env.Error.Message, "text") || !strings.Contains(env.Error.Message, strconv.Itoa(defaultMaxInputBytes)) {
		t.Fatalf("message = %q, want it to name the field and the %d-byte limit", env.Error.Message, defaultMaxInputBytes)
	}
}

// §6 requirement 3: mutations are opt-in. The default must be closed, because
// a single shared token cannot distinguish a peer from a local supervisor, and
// the first thing a fleet exposes across machines should not be the ability to
// start processes.
func TestMutationsAreDeniedByDefault(t *testing.T) {
	svc := New("testbox")
	if err := svc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 1000}); err != nil {
		t.Fatal(err)
	}
	// Note: no AllowMutations.
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken}))
	defer srv.Close()

	cases := []struct {
		name, method, path string
	}{
		{"create", http.MethodPost, "/v1/machines/testbox/sessions"},
		{"input", http.MethodPost, "/v1/machines/testbox/sessions/s1/input"},
		{"interrupt", http.MethodPost, "/v1/machines/testbox/sessions/s1/interrupt"},
		{"close", http.MethodDelete, "/v1/machines/testbox/sessions/s1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, srv.URL+tc.path, strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+testToken)
			req.Header.Set("Idempotency-Key", "k")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != 401 && resp.StatusCode != 403 {
				t.Errorf("%s returned %d; a read-only instance must refuse mutating verbs",
					tc.name, resp.StatusCode)
			}
			// Unauthorized, never unsupported: the driver is capable, this
			// instance is configured not to permit it. Saying "unsupported"
			// would tell a caller something false about the runtime.
			if resp.StatusCode == 501 {
				t.Errorf("%s reported unsupported; the capability exists, the permission does not", tc.name)
			}
		})
	}
}

// Reads must stay open in the same configuration, or "read-only" would just
// mean "off".
func TestReadsStayOpenWhenMutationsAreDenied(t *testing.T) {
	svc := New("testbox")
	if err := svc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 1000}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken}))
	defer srv.Close()

	for _, path := range []string{"/v1/health", "/v1/machines", "/v1/runtimes", "/v1/sessions"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			t.Errorf("%s returned %d; reads are permitted by default (§6)", path, resp.StatusCode)
		}
	}
}

// §6 / defect D6: "may mutate sessions on this machine" and "may relay a
// mutation to a peer" are different grants. A hardened host must still be
// able to act as a full-featured client, and vice versa.
func TestHostAndRelayPermissionsAreIndependent(t *testing.T) {
	newSrv := func(local, relay bool) *httptest.Server {
		svc := New("testbox")
		if err := svc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 1000}); err != nil {
			t.Fatal(err)
		}
		if err := svc.RegisterPeerDriver("otherbox", &stub.Driver{DeadlineMs: 1000}); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(NewMux(svc, Config{
			Token: testToken, AllowLocalMutations: local, AllowPeerRelay: relay,
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	post := func(srv *httptest.Server, machine string) int {
		req, err := http.NewRequest(http.MethodPost,
			srv.URL+"/v1/machines/"+machine+"/sessions/s1/input", strings.NewReader(`{"text":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	denied := func(code int) bool { return code == 401 || code == 403 }

	// The configuration D6 made impossible: hardened host, full client.
	s := newSrv(false, true)
	if !denied(post(s, "testbox")) {
		t.Error("host is read-only but accepted a mutation of its own session")
	}
	if denied(post(s, "otherbox")) {
		t.Error("relay is permitted, yet forwarding to a peer was refused — this is D6")
	}

	// And the mirror: mutate locally, refuse to be a relay.
	s = newSrv(true, false)
	if denied(post(s, "testbox")) {
		t.Error("local mutations permitted but refused")
	}
	if !denied(post(s, "otherbox")) {
		t.Error("relay is not permitted, yet the mutation was forwarded")
	}

	// Both closed is still the default posture.
	s = newSrv(false, false)
	if !denied(post(s, "testbox")) || !denied(post(s, "otherbox")) {
		t.Error("with both grants closed, nothing mutating may pass")
	}
}

// §13.2's principle applied to errors: a peer's classification is relayed,
// never re-derived. Found by watching a correct 409 become a 400 in transit.
func TestPeerErrorKindIsRelayedNotReclassified(t *testing.T) {
	rec := httptest.NewRecorder()
	writeDriverError(rec, "peerbox", time.Second,
		&fleet.Error{Kind: fleet.ErrorConflict, Message: "stale expectation", Machine: "peerbox"})
	if rec.Code != 409 {
		t.Errorf("status = %d, want 409; the peer had already classified this and "+
			"re-deriving a kind here can only lose information", rec.Code)
	}
}

// api-http.md §3.1 tells clients they MUST consult /v1/runtimes before relying
// on a capability. That rule was unfollowable for peer runtimes while this
// listed only local ones — the case where a caller cannot simply know.
func TestRuntimesIncludesPeersAndMarksUnconfirmedOnes(t *testing.T) {
	svc := New("testbox")
	if err := svc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterPeerDriver("otherbox", &stub.Driver{DeadlineMs: 2000}); err != nil {
		t.Fatal(err)
	}
	col, err := svc.ListRuntimes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var sawPeer bool
	for _, it := range col.Items() {
		if it.Machine == "otherbox" {
			sawPeer = true
		}
	}
	if !sawPeer {
		t.Fatal("peer runtimes absent; a client cannot consult what is not listed")
	}
	var peerSrc *fleet.SourceStatus
	for i := range col.Sources() {
		if col.Sources()[i].Machine == "otherbox" {
			peerSrc = &col.Sources()[i]
		}
	}
	if peerSrc == nil {
		t.Fatal("peer contributed no SourceStatus")
	}
}

// TestMachinesIncludesSelfBuild proves muster #121's acceptance test:
// a caller can read what code this service itself is running from the same
// listing it already polls for peer status, without sending anything that
// would exercise a guard it wants to confirm is live.
func TestMachinesIncludesSelfBuild(t *testing.T) {
	_, srv := newTestServer(t)

	req := authedRequest(t, http.MethodGet, srv.URL+"/v1/machines", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	var body struct {
		Items []fleet.MachineInfo `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}

	var sawSelf bool
	for _, it := range body.Items {
		if !it.Self {
			continue
		}
		sawSelf = true
		if it.Build.Go == "" {
			t.Error("self entry's build carries no Go toolchain version; the field was never wired to /v1/machines")
		}
	}
	if !sawSelf {
		t.Fatal("no self entry in /v1/machines")
	}
}

// peerBuildDriver is a peer whose Build() is scripted directly — the
// smallest fake that proves ListMachines reads driver.BuildReporter without
// standing up a real remote.Driver and HTTP peer.
type peerBuildDriver struct {
	stub.Driver
	build fleet.Build
}

func (p *peerBuildDriver) Build() fleet.Build { return p.build }

var _ driver.BuildReporter = (*peerBuildDriver)(nil)

// TestMachinesIncludesPeerBuildWhenDriverReportsIt proves muster #121's
// core ask: skew between two peers is visible in the same read that already
// tells a caller each peer's status, not just in this service's own
// /v1/health.
func TestMachinesIncludesPeerBuildWhenDriverReportsIt(t *testing.T) {
	svc := New("testbox")
	want := fleet.Build{Known: true, Revision: "abc123def456"}
	if err := svc.RegisterPeerDriver("otherbox", &peerBuildDriver{
		Driver: stub.Driver{DeadlineMs: 500},
		build:  want,
	}); err != nil {
		t.Fatal(err)
	}

	col, err := svc.ListMachines(context.Background(), fleet.Request{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var sawPeer bool
	for _, it := range col.Items() {
		if it.Machine != "otherbox" {
			continue
		}
		sawPeer = true
		if got := it.Build; got != want {
			t.Errorf("peer build = %+v, want %+v", got, want)
		}
	}
	if !sawPeer {
		t.Fatal("no otherbox entry in /v1/machines")
	}
}

// TestMachinesReportsUnknownBuildForAPeerThatNeverAnswered proves the other
// half of #121's constraint: a peer driver that cannot report a build (never
// probed, or a driver type that has nothing to say) must read as unknown —
// Known: false — never as a zero value that looks like a plausible answer.
func TestMachinesReportsUnknownBuildForAPeerThatNeverAnswered(t *testing.T) {
	svc := New("testbox")
	if err := svc.RegisterPeerDriver("otherbox", &stub.Driver{DeadlineMs: 500}); err != nil {
		t.Fatal(err)
	}

	col, err := svc.ListMachines(context.Background(), fleet.Request{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var sawPeer bool
	for _, it := range col.Items() {
		if it.Machine != "otherbox" {
			continue
		}
		sawPeer = true
		if it.Build.Known {
			t.Errorf("peer build reported Known: true with nothing behind it: %+v", it.Build)
		}
	}
	if !sawPeer {
		t.Fatal("no otherbox entry in /v1/machines")
	}
}

// peerCapsDriver is a peer whose Capabilities() and Runtime() are scripted
// directly, so ListRuntimes's fallback-row decision (muster #67) can be
// exercised without standing up a real remote.Driver and HTTP peer.
type peerCapsDriver struct {
	stub.Driver
	caps    fleet.DriverCapabilities
	runtime fleet.RuntimeId
}

func (p *peerCapsDriver) Capabilities() fleet.DriverCapabilities { return p.caps }
func (p *peerCapsDriver) Runtime() fleet.RuntimeId               { return p.runtime }

// muster #67: the fallback row for a peer nobody has heard from —
// `source: assumed`, no runtime learned yet — used to be reported anyway
// under an empty runtime id, which is the one option that misleads a client
// keying its capability table by (machine, runtime): it reads as a runtime
// literally named "" on that machine rather than as "nothing known here
// yet". It must not appear as an item row; the peer still contributes a
// degraded SourceStatus, so a caller polling this endpoint can see it exists.
func TestRuntimesOmitsTheEmptyRuntimeFallbackRow(t *testing.T) {
	svc := New("testbox")
	if err := svc.RegisterPeerDriver("otherbox", &peerCapsDriver{
		caps: fleet.DriverCapabilities{DeadlineMs: 3000, Source: fleet.CapabilitiesAssumed},
	}); err != nil {
		t.Fatal(err)
	}
	col, err := svc.ListRuntimes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range col.Items() {
		if it.Machine == "otherbox" {
			t.Fatalf("an assumed peer with no runtime learned yet should not appear as an item row, got %+v", it)
		}
	}
	var peerSrc *fleet.SourceStatus
	for i := range col.Sources() {
		if col.Sources()[i].Machine == "otherbox" {
			peerSrc = &col.Sources()[i]
		}
	}
	if peerSrc == nil {
		t.Fatal("peer contributed no SourceStatus; a caller polling this endpoint should still see it exists")
	}
	if peerSrc.Status != fleet.SourceDegraded {
		t.Errorf("status = %v, want degraded", peerSrc.Status)
	}
}

// The omission above is specific to the unconfirmed+unnamed combination. A
// peer that has genuinely answered and happens to report no runtime name is
// a different, real case this endpoint has no basis to hide.
func TestRuntimesKeepsAnObservedRowEvenWithNoRuntimeName(t *testing.T) {
	svc := New("testbox")
	if err := svc.RegisterPeerDriver("otherbox", &peerCapsDriver{
		caps: fleet.DriverCapabilities{DeadlineMs: 3000, Source: fleet.CapabilitiesObserved},
	}); err != nil {
		t.Fatal(err)
	}
	col, err := svc.ListRuntimes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var saw bool
	for _, it := range col.Items() {
		if it.Machine == "otherbox" {
			saw = true
		}
	}
	if !saw {
		t.Fatal("a peer that genuinely answered should not be hidden merely for naming no runtime")
	}
}

// api-http.md §3.3 says a single-session read returns cwd, agent, model and
// startedAt. It returned only id and state — and startedAt is what a caller
// quotes back to make a destroy corroborable (§5.4), so the strong guarantee
// was unreachable through the endpoint a caller reads before destroying.
func TestSingleSessionReadReturnsAWholeSession(t *testing.T) {
	svc := New("testbox")
	if err := svc.RegisterLocalDriver("fake", &sessionDriver{}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true}))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/machines/testbox/sessions/s1", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var got fleet.Session
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Cwd == "" {
		t.Error("cwd missing")
	}
	if got.StartedAt == nil {
		t.Error("startedAt missing — §5.4's corroboration cannot be invoked without it")
	}
}

// terminal path v2 / D7: "route" is a closed set of one value. An
// unrecognised non-empty value must be rejected before any driver is ever
// resolved — the same "caller error about the request's own shape" pattern
// TestSendInput_OverLongTextIs400 above already proves for `text`.
func TestSendInput_UnrecognisedRouteIs400(t *testing.T) {
	_, srv := newTestServer(t)

	body, _ := json.Marshal(map[string]interface{}{
		"text":  "hello",
		"route": "carrier-pigeon",
	})
	req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions/some-id/input", body)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for an unrecognised route value", resp.StatusCode)
	}
	env := decodeError(t, resp)
	if env.Error.Kind != fleet.ErrorInvalid {
		t.Fatalf("error kind = %q, want %q", env.Error.Kind, fleet.ErrorInvalid)
	}
	if !strings.Contains(env.Error.Message, "route") || !strings.Contains(env.Error.Message, "terminal") {
		t.Fatalf("message = %q, want it to name the field and the accepted value", env.Error.Message)
	}
}

// The empty value is accepted with no further condition; "terminal" is
// accepted once a `from` label is present (#180 review fix, below — a
// caller with no principal table configured here at all, the shape this
// test's own newTestServer sets up, is not a human relay either) — proven by
// their NOT getting a 400 for this reason (the stub driver still returns 501
// for ErrUnsupported once resolution proceeds, which is a different, already
// -covered failure mode, not this one).
func TestSendInput_RouteTerminalAndEmptyAreAccepted(t *testing.T) {
	_, srv := newTestServer(t)
	bodies := []map[string]interface{}{
		{"text": "hello", "route": ""},
		{"text": "hello", "route": "terminal", "from": map[string]interface{}{"agent": "alex"}},
	}
	for _, b := range bodies {
		body, _ := json.Marshal(b)
		req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions/some-id/input", body)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusBadRequest {
			t.Errorf("route %q (from=%v) was rejected with 400; it must be accepted", b["route"], b["from"])
		}
	}
}

// TestSendInput_RouteTerminalWithoutFromOrHumanRelayGrantIsNotA400: route
// "terminal" from a caller that is neither a human relay nor carries a `from`
// label was a 400 (#180 review fix). Since #257 it is labelled with the
// authenticated principal instead (see route_test.go's
// TestSendInput_ForcedTerminalUnlabelledIsLabelled), so the request shape is no
// longer rejected: the stub driver here simply cannot send (501).
func TestSendInput_RouteTerminalWithoutFromOrHumanRelayGrantIsNotA400(t *testing.T) {
	_, srv := newTestServer(t)
	body, _ := json.Marshal(map[string]interface{}{"text": "hello", "route": "terminal"})
	req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions/some-id/input", body)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadRequest {
		t.Fatalf("status = 400: an unlabelled terminal route is labelled with its principal now, not refused (#257)")
	}
}

// TestSendInput_RouteTerminalHumanRelayPrincipalNeedsNoFrom pins the other
// half: a principal explicitly configured with GrantHumanRelay may set
// route:"terminal" with no `from` at all — its own channel is the
// human-identifying fact.
func TestSendInput_RouteTerminalHumanRelayPrincipalNeedsNoFrom(t *testing.T) {
	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 200}); err != nil {
		t.Fatalf("RegisterLocalDriver: %v", err)
	}
	mux := NewMux(svc, Config{
		AllowLocalMutations: true,
		Principals: []Principal{
			{Name: "human-relay", Token: testToken, Grants: []Grant{GrantSend, GrantHumanRelay}},
		},
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	body, _ := json.Marshal(map[string]interface{}{"text": "hello", "route": "terminal"})
	req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions/some-id/input", body)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadRequest {
		env := decodeError(t, resp)
		t.Fatalf("a human-relay principal's route:terminal with no from was rejected: %s", env.Error.Message)
	}
}

// muster #776: with the state directory gone both documents are behind, and
// health names both. It answers while a store is held by a write that has not
// returned: what health reads is not behind that lock.
func TestHealth_NamesBothStateDocumentsBehindAndDoesNotWaitForAWrite(t *testing.T) {
	dir, svc, srv := durableServer(t)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, raw := create(t, srv, testToken, map[string]string{"job": "a"}); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, raw)
	}

	svc.history.mu.Lock()
	defer svc.history.mu.Unlock()
	svc.labels.mu.Lock()
	defer svc.labels.mu.Unlock()
	answered := make(chan map[string]time.Time, 1)
	go func() { answered <- stateBehindSince(t, srv) }()
	select {
	case got := <-answered:
		if len(got) != 2 || got["labels"].IsZero() || got["session-history"].IsZero() {
			t.Errorf("stateBehind = %v, want labels and session-history, each with a time", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GET /v1/health waited for a store's lock")
	}
}
