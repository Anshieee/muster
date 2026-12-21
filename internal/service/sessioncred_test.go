package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// muster #637 (per-session credentials), exercised through the HTTP surface the
// four Done-when lines name. The mints a driver would perform at Create are
// performed here directly against the same store the service holds, so the test
// is about what the SERVICE does with a credential (audit, refusal, end of life,
// restart) and nothing about tmux or opencode.

// credStoreFor opens a session-credential store over dir, the way the binary
// does at start (cmd/muster/main.go).
func credStoreFor(t *testing.T, dir string) *sessioncred.Store {
	t.Helper()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := sessioncred.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// credServer is a labelDriver fixture with per-session credentials switched on:
// the service a real machine runs, plus the store its drivers would mint into.
func sessionCredServer(t *testing.T, d driver.Driver) (*Service, *httptest.Server, *sessioncred.Store) {
	t.Helper()
	store := credStoreFor(t, t.TempDir())
	svc := New("test-machine")
	svc.SetSessionCredentials(store)
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)
	return svc, srv, store
}

// createSessionWithRuntime creates one session over HTTP and reports it with the
// runtime the machine served the create under (the Fleet-Runtime header every
// resolution sets).
func createSessionWithRuntime(t *testing.T, srv *httptest.Server) (fleet.Session, fleet.RuntimeId) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"cwd": "/work"})
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "sessioncred-create")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
	return decodeSession(t, body), fleet.RuntimeId(resp.Header.Get("Fleet-Runtime"))
}

func readTokenFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading token file %s: %v", path, err)
	}
	return string(raw)
}

// mintForSession creates a session and mints the credential a driver would have
// minted for it, returning the session, the runtime and the bearer token.
func mintForSession(t *testing.T, srv *httptest.Server, store *sessioncred.Store) (fleet.Session, fleet.RuntimeId, string) {
	t.Helper()
	sess, rt := createSessionWithRuntime(t, srv)
	p, err := store.Mint(rt)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Bind(sess.ID); err != nil {
		t.Fatal(err)
	}
	p.Keep()
	return sess, rt, readTokenFile(t, p.Path())
}

func decodeEnvelope(t *testing.T, raw []byte) fleet.ErrorEnvelope {
	t.Helper()
	var env fleet.ErrorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decoding error envelope %s: %v", raw, err)
	}
	return env
}

// recordingPeerDriver is a peer driver that remembers the caller it was told
// about — what the remote driver forwards as Fleet-On-Behalf-Of.
type recordingPeerDriver struct {
	stub.Driver
	mu     sync.Mutex
	caller fleet.Caller
}

func (d *recordingPeerDriver) Send(_ context.Context, req fleet.Request, _ fleet.SessionRef, _ string, _ driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.caller = req.Caller
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (d *recordingPeerDriver) callerPrincipal() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.caller.Principal
}

// Done-when (1), locally: a call with session A's credential is audited as A.
func TestSessionCredential_SendIsAuditedAsTheSession(t *testing.T) {
	_, srv, store := sessionCredServer(t, &doneDriver{labelDriver: newLabelDriver()})
	sess, _, token := mintForSession(t, srv, store)
	if !sessioncred.IsToken(token) {
		t.Fatalf("minted token %q is not a session credential", token)
	}

	logs := captureLog(t)
	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID+"/input", token,
		map[string]any{"text": "work for the session"}, nil)
	if code != http.StatusOK {
		t.Fatalf("send with the session's own credential = %d %s", code, raw)
	}

	want := `audit: actor="session:test-machine/` + sess.ID + `" verb=send`
	if got := logs.String(); !strings.Contains(got, want) {
		t.Fatalf("the audit line does not name the session as the actor:\nwant substring %q\ngot:\n%s", want, got)
	}
}

// Done-when (1), on a peer: when a session's call is relayed, the owning machine
// records the session as the actor and the relaying machine as the voucher. The
// owning machine sees the relaying peer's assertion, never the raw token.
func TestSessionCredential_RelayedCallIsAuditedAsTheSession(t *testing.T) {
	svc := New("owner")
	d := &sendCapturingDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantSend}},
	}}))
	t.Cleanup(srv.Close)

	logs := captureLog(t)
	resp := postInput(t, srv, "peer-token",
		map[string]string{onBehalfOfHeader: "session:entrybox/s1"},
		map[string]any{"text": "a session's message"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("relayed send = %d: %s", resp.StatusCode, decodeError(t, resp).Error.Message)
	}

	want := `audit: actor="session:entrybox/s1 via entrybox" verb=send`
	if got := logs.String(); !strings.Contains(got, want) {
		t.Fatalf("the owning machine did not record the session as the relayed actor:\nwant substring %q\ngot:\n%s", want, got)
	}
}

// Done-when (1), the entering side: a session that reaches a peer has the peer
// told the caller is the session, not the machine that minted it.
func TestSessionCredential_RelaysAsTheSessionToAPeer(t *testing.T) {
	store := credStoreFor(t, t.TempDir())
	svc := New("test-machine")
	svc.SetSessionCredentials(store)
	if err := svc.RegisterLocalDriver("fake", &doneDriver{labelDriver: newLabelDriver()}); err != nil {
		t.Fatal(err)
	}
	peer := &recordingPeerDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterPeerDriver("entrybox", peer); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true, AllowPeerRelay: true}))
	t.Cleanup(srv.Close)

	sess, _, token := mintForSession(t, srv, store)
	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/entrybox/sessions/"+sess.ID+"/input", token,
		map[string]any{"text": "work for a peer's session"}, nil)
	if code != http.StatusOK {
		t.Fatalf("session send to a peer = %d %s", code, raw)
	}
	if got, want := peer.callerPrincipal(), "session:test-machine/"+sess.ID; got != want {
		t.Fatalf("the peer was told the caller is %q, want the session's own name %q", got, want)
	}
}

// Done-when (2): a verb other than list and send is refused, and says why. The
// allowlist is deliberately tiny; everything not on it fails by default, so a
// route added later is refused without anyone remembering to add it here.
func TestSessionCredential_EveryOtherRouteIsRefused(t *testing.T) {
	_, srv, store := sessionCredServer(t, &doneDriver{labelDriver: newLabelDriver()})
	sess, _, token := mintForSession(t, srv, store)
	id := sess.ID

	// Positive controls: the two routes a session credential exists for.
	if code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/sessions?scope=local", token, nil, nil); code != http.StatusOK {
		t.Fatalf("the session credential cannot list: %d %s", code, raw)
	}
	if code, _, raw := sendInput(t, srv, token, id); code != http.StatusOK {
		t.Fatalf("the session credential cannot send: %d %s", code, raw)
	}

	cases := []struct {
		name, method, path string
	}{
		{"list machines", http.MethodGet, "/v1/machines"},
		{"list runtimes", http.MethodGet, "/v1/runtimes"},
		{"read one session", http.MethodGet, "/v1/machines/test-machine/sessions/" + id},
		{"read the record", http.MethodGet, "/v1/machines/test-machine/sessions/" + id + "/record"},
		{"read turns", http.MethodGet, "/v1/machines/test-machine/sessions/" + id + "/turns"},
		{"read input audit", http.MethodGet, "/v1/machines/test-machine/input-audit"},
		{"create a session", http.MethodPost, "/v1/machines/test-machine/sessions"},
		{"interrupt", http.MethodPost, "/v1/machines/test-machine/sessions/" + id + "/interrupt"},
		{"respond", http.MethodPost, "/v1/machines/test-machine/sessions/" + id + "/respond"},
		{"rename", http.MethodPost, "/v1/machines/test-machine/sessions/" + id + "/rename"},
		{"close", http.MethodDelete, "/v1/machines/test-machine/sessions/" + id},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, raw := labelCall(t, tc.method, srv.URL+tc.path, token, nil, nil)
			if code != http.StatusUnauthorized {
				t.Fatalf("%s %s = %d %s, want 401", tc.method, tc.path, code, raw)
			}
			env := decodeEnvelope(t, raw)
			if env.Error.Kind != fleet.ErrorUnauthorized || env.Error.Reason != fleet.ReasonSessionCredential {
				t.Fatalf("refusal = %+v, want unauthorized with reason %q", env.Error, fleet.ReasonSessionCredential)
			}
		})
	}
}

// Done-when (3): a session's credential answers 401 once the session closes.
func TestSessionCredential_EndsWithTheSession(t *testing.T) {
	_, srv, store := sessionCredServer(t, newLabelDriver())
	sess, _, token := mintForSession(t, srv, store)

	if _, ok := store.Lookup(token); !ok {
		t.Fatal("the minted credential was not live before the close")
	}

	code, raw := labelCall(t, http.MethodDelete, srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID, testToken, nil, nil)
	if code != http.StatusAccepted {
		t.Fatalf("close = %d %s", code, raw)
	}
	if _, ok := store.Lookup(token); ok {
		t.Fatal("the credential is still live after the session closed")
	}
	code, raw = labelCall(t, http.MethodGet, srv.URL+"/v1/whoami", token, nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("closing the session did not retire its credential: whoami = %d %s", code, raw)
	}
}

// Done-when (4): the credential survives a service restart and a relaunch of the
// same session: a new process over the same state directory accepts it, hands the
// session its own token file again, and reports what it is.
func TestSessionCredential_SurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	store1 := credStoreFor(t, dir)
	svc1 := New("test-machine")
	svc1.SetSessionCredentials(store1)
	if err := svc1.RegisterLocalDriver("fake", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	srv1 := httptest.NewServer(NewMux(svc1, tokenCfg()))
	t.Cleanup(srv1.Close)
	sess, rt, token := mintForSession(t, srv1, store1)
	path := store1.PathFor(rt, sess.ID)
	if path == "" {
		t.Fatal("PathFor found no credential for the minted session")
	}

	// The process stops; a new one opens the same directory.
	store2 := credStoreFor(t, dir)
	if _, ok := store2.Lookup(token); !ok {
		t.Fatal("the credential did not survive reopening the state directory")
	}
	if got := store2.PathFor(rt, sess.ID); got != path {
		t.Fatalf("PathFor = %q, want the same file %q — a relaunched session is handed its own credential again", got, path)
	}

	svc2 := New("test-machine")
	svc2.SetSessionCredentials(store2)
	if err := svc2.RegisterLocalDriver("fake", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	srv2 := httptest.NewServer(NewMux(svc2, tokenCfg()))
	t.Cleanup(srv2.Close)

	code, raw := labelCall(t, http.MethodGet, srv2.URL+"/v1/whoami", token, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("whoami after restart = %d %s", code, raw)
	}
	var report fleet.GrantReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decoding whoami %s: %v", raw, err)
	}
	if want := "session:test-machine/" + sess.ID; report.Principal != want {
		t.Fatalf("whoami principal = %q, want %q", report.Principal, want)
	}
	if report.Session == nil || report.Session.ID != sess.ID || report.Session.Machine != "test-machine" {
		t.Fatalf("whoami reported session %+v, want the minted session on this machine", report.Session)
	}
}

// The reserved variable is refused in a caller-supplied environment, so a session
// can never be told to read another session's token file. Refused whether or not
// the feature is on, because it is a name this service owns either way.
func TestCreateRefusesTheReservedCredentialVariable(t *testing.T) {
	_, srv, _ := sessionCredServer(t, newLabelDriver())
	code, raw := labelCall(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", testToken,
		map[string]any{"cwd": "/work", "env": map[string]string{sessioncred.EnvName: "/somewhere/else"}},
		map[string]string{"Idempotency-Key": "reserved-env"})
	if code != http.StatusBadRequest {
		t.Fatalf("create with a reserved variable = %d %s, want 400", code, raw)
	}
	env := decodeEnvelope(t, raw)
	if env.Error.Kind != fleet.ErrorInvalid || !strings.Contains(env.Error.Message, sessioncred.EnvName) {
		t.Fatalf("refusal = %+v, want invalid naming %s", env.Error, sessioncred.EnvName)
	}
}

// Decision 2, single-token mode: with no principal table to consult, the
// credential is bounded by the same flags that bound the shared token — read
// always, send only with AllowLocalMutations, relay only with AllowPeerRelay.
// Read is the positive control in both cases, so a refusal cannot be explained
// away by the credential being rejected outright.
func TestSessionCredential_SingleTokenModeIsBoundedByTheFlags(t *testing.T) {
	// The operator's own token cannot create a session without
	// AllowLocalMutations either, so the credential is minted the way a driver
	// would mint it, straight against the store; only the SESSION's request is
	// under test here.
	mintBare := func(t *testing.T, store *sessioncred.Store, id string) string {
		t.Helper()
		p, err := store.Mint("fake")
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Bind(id); err != nil {
			t.Fatal(err)
		}
		p.Keep()
		return readTokenFile(t, p.Path())
	}

	t.Run("no local mutations means no send", func(t *testing.T) {
		store := credStoreFor(t, t.TempDir())
		svc := New("test-machine")
		svc.SetSessionCredentials(store)
		if err := svc.RegisterLocalDriver("fake", &doneDriver{labelDriver: newLabelDriver()}); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: false}))
		t.Cleanup(srv.Close)

		token := mintBare(t, store, "s1")
		if code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/sessions?scope=local", token, nil, nil); code != http.StatusOK {
			t.Fatalf("read must always be allowed: %d %s", code, raw)
		}
		if code, _, raw := sendInput(t, srv, token, "s1"); code != http.StatusUnauthorized {
			t.Fatalf("send without AllowLocalMutations = %d %s, want 401", code, raw)
		}
	})

	t.Run("no peer relay means no relay", func(t *testing.T) {
		store := credStoreFor(t, t.TempDir())
		svc := New("test-machine")
		svc.SetSessionCredentials(store)
		if err := svc.RegisterLocalDriver("fake", &doneDriver{labelDriver: newLabelDriver()}); err != nil {
			t.Fatal(err)
		}
		if err := svc.RegisterPeerDriver("entrybox", &recordingPeerDriver{Driver: stub.Driver{DeadlineMs: 500}}); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true}))
		t.Cleanup(srv.Close)

		token := mintBare(t, store, "s1")
		code, raw := labelCall(t, http.MethodPost,
			srv.URL+"/v1/machines/entrybox/sessions/s1/input", token,
			map[string]any{"text": "work for a peer's session"}, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("relay without AllowPeerRelay = %d %s, want 401", code, raw)
		}
	})
}
