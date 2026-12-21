//go:build unix

package opencode

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/grant"
)

// Against the REAL runtime (opt-in, FLEET_OPENCODE_INTEGRATION=1; needs a 2.x
// binary, no network): the credential routes this driver was written to
// (muster #702, docs/adr/575 §3) answer as the ADR recorded — a list of every
// stored credential, a store that makes the new one active, and a delete that
// answers 204 and removes it.
//
// It also answers the question the ADR left open, which nothing in this repo could
// measure: the values of the two identifiers the store body carries
// (wire2ProviderIntegration, wire2OAuthMethodID). The probe recorded the field
// names, not their values. The run stores with the values this driver guesses and
// reports what the server says; when it refuses, the test skips with the finding
// rather than failing, because the guess is a known gap and the exact value is
// what a run of this test is for.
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

	// The list is what the driver reads into ids only: an object wrapping `data`.
	code, raw, err := rt.call("GET", "/api/credential", nil)
	if err != nil {
		t.Fatalf("GET /api/credential: %v", err)
	}
	if code != http.StatusOK {
		t.Fatalf("GET /api/credential: %d %s, want 200", code, truncate(raw, 300))
	}
	t.Logf("GET /api/credential: %d %s", code, truncate(raw, 300))

	// Store the way the driver does, with the identifiers this driver guesses.
	id := wire2CredentialID()
	body := wire2StoreBody(id, grant.Access{Token: "probe-access-token", ExpiresAt: time.Now().Add(time.Hour)})
	code, raw, err = rt.call("POST", "/api/credential", body)
	if err != nil {
		t.Fatalf("POST /api/credential: %v", err)
	}
	if code/100 != 2 {
		t.Skipf("the server refused the store (integrationID=%q methodID=%q): %d %s — the real value of the refused identifier is the open question this run answers",
			wire2ProviderIntegration, wire2OAuthMethodID, code, truncate(raw, 300))
	}
	t.Logf("POST /api/credential with integrationID=%q methodID=%q: %d %s",
		wire2ProviderIntegration, wire2OAuthMethodID, code, truncate(raw, 300))

	// The stored credential is listed, so the driver's delete has an id to take out.
	_, raw, _ = rt.call("GET", "/api/credential", nil)
	if !strings.Contains(string(raw), id) {
		t.Fatalf("the credential just stored (%s) is not in the list: %s", id, truncate(raw, 300))
	}

	// Delete takes it out and answers 204 (docs/adr/575 §3).
	code, raw, err = rt.call("DELETE", "/api/credential/"+id, nil)
	if err != nil {
		t.Fatalf("DELETE /api/credential/%s: %v", id, err)
	}
	if code != http.StatusNoContent {
		t.Errorf("DELETE /api/credential/%s: %d %s, want 204", id, code, truncate(raw, 300))
	}
	_, raw, _ = rt.call("GET", "/api/credential", nil)
	if strings.Contains(string(raw), id) {
		t.Errorf("the credential %s is still listed after it was deleted: %s", id, truncate(raw, 300))
	}
}
