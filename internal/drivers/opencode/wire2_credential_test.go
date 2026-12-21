package opencode

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/grant"
)

// These exercise the 2.x credential delivery (muster #702, docs/adr/575) against
// a stand-in 2.x server: the driver's 1.x-shaped calls go through the same
// exchange seam a real server does (client.go), so the paths and bodies the
// recorder sees are the ones a runtime would. No real binary is needed, the same
// reasoning the wire2_exchange tests use.

// oldCredentialID is a 32-hex id, the shape a stored credential has: long enough
// that the seam folds it as an id segment however it is used in a path (idSegment,
// client.go), so `/credential/<id>` and `/credential/:id` are one route.
const oldCredentialID = "0123456789abcdef0123456789abcdef"

// credentialRecorder is a stand-in 2.x server that records every request and
// answers from a script.
type credentialRecorder struct {
	mu    sync.Mutex
	calls []credentialCall
	reply func(method, path string) (status int, body string)
}

type credentialCall struct{ method, path, body string }

func (r *credentialRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	raw, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.calls = append(r.calls, credentialCall{method: req.Method, path: req.URL.Path, body: string(raw)})
	reply := r.reply
	r.mu.Unlock()
	status, body := 200, ""
	if reply != nil {
		status, body = reply(req.Method, req.URL.Path)
	}
	if status != 0 {
		w.WriteHeader(status)
	}
	_, _ = w.Write([]byte(body))
}

func (r *credentialRecorder) recorded() []credentialCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]credentialCall(nil), r.calls...)
}

// newCredentialRig is an isolated driver (so credentialApplies is true) reached
// through a hand-built 2.x server pointed at the recorder. The driver talks to it
// the way a start does, over d.do, without a runtime process: what these tests
// assert is what goes on the wire.
func newCredentialRig(t *testing.T, g *fakeGrants, rec *credentialRecorder, logf func(string, ...any)) (*Driver, *server) {
	t.Helper()
	ts := httptest.NewServer(rec)
	t.Cleanup(ts.Close)
	opts := []Option{WithGrant(g)}
	if logf != nil {
		opts = append(opts, WithLogf(logf))
	}
	d, root := newIsolatedDriver(t, opts...)
	srv := &server{baseURL: ts.URL, username: wire2Username, password: "pw", wire: wire2, dir: root}
	return d, srv
}

// A subscription start stores the sign-in on the running server and drops the one
// it replaces. The store is first and the delete after, so the server is never
// left without an active credential: storing a second one deactivates the first,
// and for the moment both exist the new one is the active one (docs/adr/575 §3).
func TestWire2Credential_AStartStoresTheSignInAndDropsTheOneItReplaces(t *testing.T) {
	g := newFakeGrants("ACCESS-ONE")
	rec := &credentialRecorder{reply: func(method, path string) (int, string) {
		switch {
		case method == "GET" && path == "/api/credential":
			return 200, `{"data":[{"id":"` + oldCredentialID + `","integrationID":"openai","label":"old","active":true}]}`
		case method == "POST" && path == "/api/credential":
			return 200, `{"data":{"id":"accepted","active":true}}`
		case method == "DELETE" && path == "/api/credential/"+oldCredentialID:
			return 204, ""
		}
		t.Errorf("the driver asked %s %s, which the test script does not answer", method, path)
		return 500, `{}`
	}}
	d, srv := newCredentialRig(t, g, rec, nil)
	srv.credential = fleet.CredentialSubscription

	if err := deliverWire2Credential(context.Background(), d, srv); err != nil {
		t.Fatalf("deliverWire2Credential: %v", err)
	}

	calls := rec.recorded()
	if len(calls) != 3 {
		t.Fatalf("the start made %d requests to the credential routes, want 3 (list, store, delete): %+v", len(calls), calls)
	}
	if calls[0].method != "GET" || calls[0].path != "/api/credential" {
		t.Errorf("first request = %s %s, want the list", calls[0].method, calls[0].path)
	}
	if calls[1].method != "POST" || calls[1].path != "/api/credential" {
		t.Errorf("second request = %s %s, want the store", calls[1].method, calls[1].path)
	}
	if calls[2].method != "DELETE" || calls[2].path != "/api/credential/"+oldCredentialID {
		t.Errorf("third request = %s %s, want the delete of the one it replaces", calls[2].method, calls[2].path)
	}

	var sent struct {
		ID            string `json:"id"`
		IntegrationID string `json:"integrationID"`
		Label         string `json:"label"`
		Activate      bool   `json:"activate"`
		Value         struct {
			Type     string `json:"type"`
			MethodID string `json:"methodID"`
			Refresh  string `json:"refresh"`
			Access   string `json:"access"`
			Expires  int64  `json:"expires"`
		} `json:"value"`
	}
	if err := json.Unmarshal([]byte(calls[1].body), &sent); err != nil {
		t.Fatalf("the store body is not JSON: %q (%v)", calls[1].body, err)
	}
	if len(sent.ID) != 32 {
		t.Errorf("the store body's id is %q, want the 32-hex id this driver made", sent.ID)
	}
	if _, err := hex.DecodeString(sent.ID); err != nil {
		t.Errorf("the store body's id %q is not hex: %v", sent.ID, err)
	}
	if sent.IntegrationID != wire2ProviderIntegration {
		t.Errorf("integrationID = %q, want %q", sent.IntegrationID, wire2ProviderIntegration)
	}
	if !sent.Activate {
		t.Error("the store is not activate:true, so it would not become the active credential")
	}
	if sent.Value.Type != "oauth" || sent.Value.MethodID != wire2OAuthMethodID {
		t.Errorf("value = %+v, want an oauth value with methodID %q", sent.Value, wire2OAuthMethodID)
	}
	if sent.Value.Access != "ACCESS-ONE" {
		t.Errorf("value.access = %q, want the machine's current token", sent.Value.Access)
	}
	if sent.Value.Refresh != grant.Placeholder {
		t.Errorf("value.refresh = %q, want the placeholder: a session is never handed a refresh token", sent.Value.Refresh)
	}
	if sent.Value.Expires != g.acc.ExpiresAt.UnixMilli() {
		t.Errorf("value.expires = %d, want %d", sent.Value.Expires, g.acc.ExpiresAt.UnixMilli())
	}
}

// A session not on the subscription has every sign-in for this provider removed
// from the running server, and none stored. A credential for a different
// integration is left alone: it is some other provider's, not this driver's to
// touch.
func TestWire2Credential_ASessionOffTheSubscriptionHasTheSignInRemoved(t *testing.T) {
	const otherID = "fedcba9876543210fedcba9876543210"
	const foreignID = "anthropic-credential-0000000000000000"
	g := newFakeGrants("ACCESS-ONE")
	rec := &credentialRecorder{reply: func(method, path string) (int, string) {
		switch {
		case method == "GET" && path == "/api/credential":
			return 200, `{"data":[` +
				`{"id":"` + oldCredentialID + `","integrationID":"openai","active":true},` +
				`{"id":"` + otherID + `","integrationID":"openai","active":false},` +
				`{"id":"` + foreignID + `","integrationID":"anthropic","active":true}]}`
		case method == "DELETE" && (path == "/api/credential/"+oldCredentialID || path == "/api/credential/"+otherID):
			return 204, ""
		}
		t.Errorf("the driver asked %s %s, which the test script does not answer", method, path)
		return 500, `{}`
	}}
	d, srv := newCredentialRig(t, g, rec, nil)
	srv.credential = fleet.CredentialAPIKey

	if err := deliverWire2Credential(context.Background(), d, srv); err != nil {
		t.Fatalf("deliverWire2Credential: %v", err)
	}

	calls := rec.recorded()
	for _, c := range calls {
		if c.method == "POST" {
			t.Errorf("a session off the subscription stored a credential: %s %s %s", c.method, c.path, c.body)
		}
		if strings.Contains(c.path, foreignID) {
			t.Errorf("the removal reached another integration's credential: %s %s", c.method, c.path)
		}
	}
	deleted := map[string]bool{}
	for _, c := range calls {
		if c.method == "DELETE" {
			deleted[strings.TrimPrefix(c.path, "/api/credential/")] = true
		}
	}
	for _, want := range []string{oldCredentialID, otherID} {
		if !deleted[want] {
			t.Errorf("credential %s was not removed from the running server; deletes: %v", want, deleted)
		}
	}
}

// The list, the store and the delete all pass every provider credential through
// in clear (docs/adr/575 §3). The store and the removal must each be able to run
// with the field names as the 2.x line spells them — a request the seam does not
// know is refused before it is sent, and a removal that quietly did nothing would
// leave a stale token on the server.
func TestWire2Credential_TheRoutesFoldAsTheSeamExpects(t *testing.T) {
	if wire2StartHook == nil {
		t.Fatal("the 2.x start hook is nil; this part did not fill it")
	}
	for _, tc := range []struct{ method, path, want string }{
		{"GET", "/credential", "/api/credential"},
		{"POST", "/credential", "/api/credential"},
		{"DELETE", "/credential/" + oldCredentialID, "/api/credential/" + oldCredentialID},
	} {
		sent, _, err := wire2Request(tc.method, tc.path, nil)
		if err != nil {
			t.Fatalf("%s %s was not a registered 2.x route: %v", tc.method, tc.path, err)
		}
		if sent != tc.want {
			t.Errorf("%s %s -> %q, want %q", tc.method, tc.path, sent, tc.want)
		}
	}
}

// A store that fails is the start's failure (afterStart stops the server), and the
// credential it replaced is NOT deleted: on failure the server still holds the one
// it had, which is better than holding none.
func TestWire2Credential_AFailedStoreStopsTheStart(t *testing.T) {
	g := newFakeGrants("ACCESS-ONE")
	rec := &credentialRecorder{reply: func(method, path string) (int, string) {
		switch {
		case method == "GET" && path == "/api/credential":
			return 200, `{"data":[{"id":"` + oldCredentialID + `","integrationID":"openai","active":true}]}`
		case method == "POST" && path == "/api/credential":
			return 500, `{"error":"nope"}`
		}
		t.Errorf("the driver asked %s %s, which the test script does not answer", method, path)
		return 500, `{}`
	}}
	d, srv := newCredentialRig(t, g, rec, nil)
	srv.credential = fleet.CredentialSubscription

	err := deliverWire2Credential(context.Background(), d, srv)
	if err == nil {
		t.Fatal("a failed store did not stop the start")
	}
	for _, c := range rec.recorded() {
		if c.method == "DELETE" {
			t.Errorf("the credential was deleted even though its replacement was not stored: %s", c.path)
		}
	}
}

// A removal that fails is the start's failure too: a session that must hold no
// sign-in cannot be left holding one.
func TestWire2Credential_AFailedRemovalStopsTheStart(t *testing.T) {
	g := newFakeGrants("ACCESS-ONE")
	rec := &credentialRecorder{reply: func(method, path string) (int, string) {
		switch {
		case method == "GET" && path == "/api/credential":
			return 200, `{"data":[{"id":"` + oldCredentialID + `","integrationID":"openai","active":true}]}`
		case method == "DELETE" && path == "/api/credential/"+oldCredentialID:
			return 500, `{"error":"nope"}`
		}
		t.Errorf("the driver asked %s %s, which the test script does not answer", method, path)
		return 500, `{}`
	}}
	d, srv := newCredentialRig(t, g, rec, nil)
	srv.credential = fleet.CredentialAPIKey

	if err := deliverWire2Credential(context.Background(), d, srv); err == nil {
		t.Fatal("a failed removal did not stop the start")
	}
}

// The credential list returns every stored secret in clear. This file decodes it
// into ids only, and neither the log nor the returned error may carry the access
// or the refresh token it held — a secret in a log line is a secret on a disk
// somewhere the operator never chose.
func TestWire2Credential_TheListBodyNeverReachesALogOrAnError(t *testing.T) {
	const access, refresh = "sk-SECRET-ACCESS", "rt-SECRET-REFRESH"
	var mu sync.Mutex
	var logged bytes.Buffer
	logf := func(format string, args ...any) {
		mu.Lock()
		fmt.Fprintf(&logged, format+"\n", args...)
		mu.Unlock()
	}
	g := newFakeGrants("ACCESS-ONE")
	rec := &credentialRecorder{reply: func(method, path string) (int, string) {
		switch {
		case method == "GET" && path == "/api/credential":
			return 200, `{"data":[{"id":"` + oldCredentialID + `","integrationID":"openai","active":true,` +
				`"value":{"access":"` + access + `","refresh":"` + refresh + `"}}]}`
		case method == "POST" && path == "/api/credential":
			return 500, `{"error":"nope"}` // fail AFTER the list was read and held the secrets
		}
		t.Errorf("the driver asked %s %s, which the test script does not answer", method, path)
		return 500, `{}`
	}}
	d, srv := newCredentialRig(t, g, rec, logf)
	srv.credential = fleet.CredentialSubscription

	err := deliverWire2Credential(context.Background(), d, srv)
	if err == nil {
		t.Fatal("the store did not fail, so this test proved nothing")
	}
	// The list was really read and really held the secrets.
	var sawList, sawStore bool
	for _, c := range rec.recorded() {
		if c.method == "GET" && c.path == "/api/credential" {
			sawList = true
		}
		if c.method == "POST" {
			sawStore = true
		}
	}
	if !sawList || !sawStore {
		t.Fatalf("the run did not reach the list and the store (list=%v store=%v)", sawList, sawStore)
	}
	if strings.Contains(err.Error(), access) || strings.Contains(err.Error(), refresh) {
		t.Fatalf("the returned error carries the credential list body: %v", err)
	}
	mu.Lock()
	out := logged.String()
	mu.Unlock()
	if strings.Contains(out, access) || strings.Contains(out, refresh) {
		t.Fatalf("a log line carries the credential list body:\n%s", out)
	}
}

// A driver that does not choose between credentials (shared mode, or a policy
// that does not permit the provider) makes no credential request at all.
func TestWire2Credential_NoRequestWhenTheCredentialDoesNotApply(t *testing.T) {
	var calls int
	rec := &credentialRecorder{reply: func(method, path string) (int, string) {
		calls++
		return 200, `{"data":[]}`
	}}
	d, srv := newCredentialRig(t, newFakeGrants("ACCESS-ONE"), rec, nil)
	// The operator named a different provider: a sign-in makes openai usable, it
	// never makes it allowed.
	d.providers = providerPolicy{allow: []string{"deepseek"}}
	srv.credential = fleet.CredentialSubscription

	if err := deliverWire2Credential(context.Background(), d, srv); err != nil {
		t.Fatalf("deliverWire2Credential: %v", err)
	}
	if calls != 0 {
		t.Fatalf("a session whose provider policy does not permit openai made %d credential requests", calls)
	}
}

// The hook tolerates the case a start can give it that is not a session to
// deliver to: no server at all.
func TestWire2Credential_TheHookToleratesNoServer(t *testing.T) {
	d, _ := newCredentialRig(t, newFakeGrants("ACCESS-ONE"), &credentialRecorder{}, nil)
	if err := deliverWire2Credential(context.Background(), d, nil); err != nil {
		t.Fatalf("deliverWire2Credential with no server: %v", err)
	}
}
