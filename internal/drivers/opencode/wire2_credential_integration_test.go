//go:build unix

package opencode

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/grant"
)

// Against the REAL runtime (opt-in, FLEET_OPENCODE_INTEGRATION=1; needs a 2.x
// binary, no network): the credential routes this driver was written to
// (muster #702, docs/adr/575 §3) answer as the ADR recorded — a list of every
// stored credential, a store that makes the new one active, and a delete that
// answers 204 and removes it — and the store TAKES EFFECT on the running server:
// openai begins serving from its codex base URL with the account header, and the
// integration view lists the method the store named.
//
// The two identifiers the store body carries (wire2ProviderIntegration,
// wire2OAuthMethodID) are the values this driver now uses, measured against a
// running server. A refusal here is a failure, not a skip: a server that will not
// accept what the driver stores is a server the driver does not work against.
//
// Nothing here prints the credential list or the store body: both carry secrets in
// clear (docs/adr/575 §3). The provider and integration views are only ever
// described by what was looked for, never dumped.
//
// It talks to the binary directly, the same way the other probes do: it starts the
// server itself, so it holds nothing about the driver that would have to change for
// it to be true. The driver's own delivery is asserted without a binary in
// wire2_credential_test.go.
func TestIntegration_The2xCredentialRoutes(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)
	rt := startV2(t, stub, v2Opts{bin: bin, env: map[string]string{"OPENCODE_DISABLE_FILEWATCHER": "1"}})
	if _, ok := rt.ready(60 * time.Second); !ok {
		t.Fatalf("the server never answered %s; log:\n%s", rt.readyPath(), readLog(rt.log))
	}
	session := url.QueryEscape(rt.work)

	// The list is what the driver reads into ids only: an object wrapping `data`.
	code, raw, err := rt.call("GET", "/api/credential", nil)
	if err != nil {
		t.Fatalf("GET /api/credential: %v", err)
	}
	if code != http.StatusOK {
		t.Fatalf("GET /api/credential: %d, want 200", code)
	}
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("GET /api/credential is not the `{data:[...]}` object the driver decodes: %v", err)
	}

	// Store the way the driver does, with a real account id: the store must be
	// accepted with these identifiers, and the account id is what becomes the
	// `chatgpt-account-id` header on every provider request (docs/adr/575 §3).
	id := wire2CredentialID()
	body := wire2StoreBody(id, grant.Access{Token: "probe-access-token", AccountID: "probe-account", ExpiresAt: time.Now().Add(time.Hour)})
	code, _, err = rt.call("POST", "/api/credential", body)
	if err != nil {
		t.Fatalf("POST /api/credential: %v", err)
	}
	if code/100 != 2 {
		t.Fatalf("the server refused the store (integrationID=%q methodID=%q): %d",
			wire2ProviderIntegration, wire2OAuthMethodID, code)
	}

	// The stored credential is listed, so the driver's delete has an id to take out.
	_, raw, _ = rt.call("GET", "/api/credential", nil)
	if !strings.Contains(string(raw), id) {
		t.Fatalf("the credential just stored (%s) is not in the list", id)
	}

	// The store took effect on the running server: openai now serves from the codex
	// base URL and carries the account header for this session's directory. Both are
	// waited for — the runtime may publish the change a moment after the store.
	const codexURL = "https://chatgpt.com/backend-api/codex"
	// `location` is an object: `?location=<dir>` is refused with
	// `400 Expected object at ["location"]`, `?location[directory]=<dir>` is the
	// form that answers 200 (measured on 2.6.6).
	providerPath := "/api/provider?location[directory]=" + session
	providerWanted := func(raw []byte) bool {
		return strings.Contains(string(raw), codexURL) && strings.Contains(string(raw), "chatgpt-account-id")
	}
	if _, ok := v2ProbePoll(t, rt, providerPath, providerWanted); !ok {
		t.Fatalf("GET %s did not show openai serving from %s with the chatgpt-account-id header after the store", providerPath, codexURL)
	}

	// And the integration view lists the method the store named.
	integPath := "/api/integration"
	methodWanted := func(raw []byte) bool {
		return strings.Contains(string(raw), grant.ProviderOpenAI) && strings.Contains(string(raw), wire2OAuthMethodID)
	}
	if _, ok := v2ProbePoll(t, rt, integPath, methodWanted); !ok {
		t.Fatalf("GET %s did not list %q among openai's methods after the store", integPath, wire2OAuthMethodID)
	}

	// Delete takes it out and answers 204 (docs/adr/575 §3).
	code, _, err = rt.call("DELETE", "/api/credential/"+id, nil)
	if err != nil {
		t.Fatalf("DELETE /api/credential/%s: %v", id, err)
	}
	if code != http.StatusNoContent {
		t.Errorf("DELETE /api/credential/%s: %d, want 204", id, code)
	}
	_, raw, _ = rt.call("GET", "/api/credential", nil)
	if strings.Contains(string(raw), id) {
		t.Errorf("the credential %s is still listed after it was deleted", id)
	}
}

// v2ProbePoll GETs path until want is true, and gives up after 30s. It returns the last
// 200 body it saw and whether want was met; the caller says what it was looking for
// rather than the helper printing a body that may carry a secret.
func v2ProbePoll(t *testing.T, rt *v2Runtime, path string, want func([]byte) bool) ([]byte, bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		code, raw, err := rt.call("GET", path, nil)
		if err == nil && code == http.StatusOK && want(raw) {
			return raw, true
		}
		if time.Now().After(deadline) {
			return nil, false
		}
		time.Sleep(100 * time.Millisecond)
	}
}
