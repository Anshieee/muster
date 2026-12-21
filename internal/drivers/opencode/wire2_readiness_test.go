package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/driver"
)

// markerConfig is the session configuration writeSessionConfig would have left,
// read back for assertions.
func markerConfig(t *testing.T, dir string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, permissionConfigRel))
	if err != nil {
		t.Fatalf("reading the config: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("config is not JSON: %v", err)
	}
	return cfg
}

// writeBaseConfig writes a session config at the path the marker step reads.
func writeBaseConfig(t *testing.T, dir, body string) {
	t.Helper()
	p := filepath.Join(dir, permissionConfigRel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func TestWire2ReadinessToken_IsStartUnique(t *testing.T) {
	a, err := wire2ReadinessToken()
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	b, err := wire2ReadinessToken()
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	if len(a) != 32 {
		t.Errorf("token %q has length %d, want 32 hex chars", a, len(a))
	}
	if a == b {
		t.Errorf("two starts got the same token %q", a)
	}
}

func TestWire2ReadinessMarker_AddsAnInertDenyRuleAndKeepsTheRest(t *testing.T) {
	dir := t.TempDir()
	writeBaseConfig(t, dir, `{"agent":{"build":{"model":"m"}},"permission":{"external_directory":{"/kept/*":"allow"}}}`)

	token, err := writeWire2ReadinessMarker(dir)
	if err != nil {
		t.Fatalf("writeWire2ReadinessMarker: %v", err)
	}

	cfg := markerConfig(t, dir)
	// The config the driver wrote is otherwise untouched.
	agent, _ := cfg["agent"].(map[string]any)
	build, _ := agent["build"].(map[string]any)
	if build["model"] != "m" {
		t.Errorf("the existing agent block changed: %v", cfg["agent"])
	}
	perm, _ := cfg["permission"].(map[string]any)
	ext, _ := perm["external_directory"].(map[string]any)
	if ext["/kept/*"] != "allow" {
		t.Errorf("the existing rule was lost: %v", ext)
	}
	if got := ext[wire2MarkerPattern(token)]; got != "deny" {
		t.Errorf("marker rule = %v, want deny (block=%v)", got, ext)
	}
	// The pattern matches no real path: it is a literal directory no path has.
	if p := wire2MarkerPattern(token); p == "/*" || p[len(p)-2:] != "/*" {
		t.Errorf("marker pattern %q is not scoped to a directory", p)
	}
}

func TestWire2ReadinessMarker_CreatesTheBlocksWhenAbsent(t *testing.T) {
	dir := t.TempDir()
	writeBaseConfig(t, dir, `{}`)

	token, err := writeWire2ReadinessMarker(dir)
	if err != nil {
		t.Fatalf("writeWire2ReadinessMarker: %v", err)
	}

	cfg := markerConfig(t, dir)
	perm, _ := cfg["permission"].(map[string]any)
	ext, _ := perm["external_directory"].(map[string]any)
	if ext[wire2MarkerPattern(token)] != "deny" {
		t.Errorf("marker rule was not created: %v", cfg)
	}
}

func TestWire2ReadinessMarker_RefusesAConfigItDidNotWrite(t *testing.T) {
	dir := t.TempDir()
	writeBaseConfig(t, dir, `this is not json`)

	if _, err := writeWire2ReadinessMarker(dir); err == nil {
		t.Fatal("writeWire2ReadinessMarker accepted an unparseable config")
	}
}

func TestWire2ReadinessMarker_RefusesAMissingConfig(t *testing.T) {
	dir := t.TempDir()
	if _, err := writeWire2ReadinessMarker(dir); err == nil {
		t.Fatal("writeWire2ReadinessMarker accepted a missing config")
	}
}

// The marker step must add one rule without re-serializing the file: in a
// permission map the order is the meaning (the runtime lets the last match win),
// so a decode-into-map round trip would sort an operator's rules and turn a
// written deny into an allow. muster #696 round 3.

// memberValue is the raw value of key in the JSON object raw.
func memberValue(t *testing.T, raw []byte, key string) json.RawMessage {
	t.Helper()
	ms, err := decodeObject(raw)
	if err != nil {
		t.Fatalf("reading %q: %v", key, err)
	}
	for _, m := range ms {
		if m.key == key {
			return m.value
		}
	}
	t.Fatalf("%q not found in %s", key, raw)
	return nil
}

// memberKeys are the keys of the JSON object raw, in the order written.
func memberKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	ms, err := decodeObject(raw)
	if err != nil {
		t.Fatalf("reading object: %v", err)
	}
	keys := make([]string, len(ms))
	for i, m := range ms {
		keys[i] = m.key
	}
	return keys
}

// markerTestConfig is a session config whose agent rules and external_directory
// list are both written in an order a map round trip would reverse: "git push *"
// before "*" (alphabetically "*" comes first).
const markerTestConfig = `{"agent":{"build":{"permission":{"bash":{"git push *":"allow","*":"deny"}}}},"permission":{"external_directory":{"/kept/*":"allow","*":"deny"}}}`

func TestWire2ReadinessMarker_KeepsTheOrderOfEveryRule(t *testing.T) {
	dir := t.TempDir()
	writeBaseConfig(t, dir, markerTestConfig)

	token, err := writeWire2ReadinessMarker(dir)
	if err != nil {
		t.Fatalf("writeWire2ReadinessMarker: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, permissionConfigRel))
	if err != nil {
		t.Fatalf("reading the config: %v", err)
	}

	// The agent's own rules keep the order and the text the operator wrote: this
	// is the deny the defect flipped into an allow.
	bash := memberValue(t, memberValue(t, memberValue(t, memberValue(t, raw, "agent"), "build"), "permission"), "bash")
	if got, want := memberKeys(t, bash), []string{"git push *", "*"}; !slices.Equal(got, want) {
		t.Errorf("the agent's bash rules are %v, want %v — a re-encode would sort them", got, want)
	}
	// The external_directory list keeps its order too, with the marker appended.
	ext := memberValue(t, memberValue(t, raw, "permission"), "external_directory")
	if got, want := memberKeys(t, ext), []string{"/kept/*", "*", wire2MarkerPattern(token)}; !slices.Equal(got, want) {
		t.Errorf("external_directory = %v, want %v", got, want)
	}
	if v := string(memberValue(t, ext, wire2MarkerPattern(token))); v != `"deny"` {
		t.Errorf("marker value = %s, want \"deny\"", v)
	}
}

func TestWire2ReadinessMarker_NoExternalDirectoryKeepsTheRulesBeforeIt(t *testing.T) {
	dir := t.TempDir()
	writeBaseConfig(t, dir, `{"permission":{"bash":{"git push *":"allow","*":"deny"}}}`)

	token, err := writeWire2ReadinessMarker(dir)
	if err != nil {
		t.Fatalf("writeWire2ReadinessMarker: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, permissionConfigRel))
	if err != nil {
		t.Fatalf("reading the config: %v", err)
	}

	perm := memberValue(t, raw, "permission")
	// The block is created after the members already there, and its rules are the
	// marker alone.
	if got, want := memberKeys(t, perm), []string{"bash", "external_directory"}; !slices.Equal(got, want) {
		t.Fatalf("permission members = %v, want %v", got, want)
	}
	if got, want := memberKeys(t, memberValue(t, perm, "bash")), []string{"git push *", "*"}; !slices.Equal(got, want) {
		t.Errorf("bash rules = %v, want %v", got, want)
	}
	if got, want := memberKeys(t, memberValue(t, perm, "external_directory")), []string{wire2MarkerPattern(token)}; !slices.Equal(got, want) {
		t.Errorf("external_directory = %v, want only the marker", got)
	}
}

func TestWire2ReadinessMarker_NoPermissionBlockKeepsTheAgentRules(t *testing.T) {
	dir := t.TempDir()
	writeBaseConfig(t, dir, `{"agent":{"build":{"permission":{"bash":{"git push *":"allow","*":"deny"}}}}}`)

	token, err := writeWire2ReadinessMarker(dir)
	if err != nil {
		t.Fatalf("writeWire2ReadinessMarker: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, permissionConfigRel))
	if err != nil {
		t.Fatalf("reading the config: %v", err)
	}

	// The permission block is created, and the agent's rules are untouched.
	perm := memberValue(t, raw, "permission")
	if got, want := memberKeys(t, perm), []string{"external_directory"}; !slices.Equal(got, want) {
		t.Errorf("permission members = %v, want %v", got, want)
	}
	if got, want := memberKeys(t, memberValue(t, perm, "external_directory")), []string{wire2MarkerPattern(token)}; !slices.Equal(got, want) {
		t.Errorf("external_directory = %v, want only the marker", got)
	}
	bash := memberValue(t, memberValue(t, memberValue(t, raw, "agent"), "build"), "permission")
	if got, want := memberKeys(t, bash), []string{"bash"}; !slices.Equal(got, want) {
		t.Errorf("the agent's permission members = %v, want %v", got, want)
	}
	if got, want := memberKeys(t, memberValue(t, bash, "bash")), []string{"git push *", "*"}; !slices.Equal(got, want) {
		t.Errorf("the agent's bash rules = %v, want %v", got, want)
	}
}

// The configuration wait, against a stand-in 2.x server (no binary needed): it
// ends the instant the runtime reports the start's token, and otherwise on the
// child's exit or the config step's budget — never by running with a
// configuration that did not load. muster #696.

func agentServer(t *testing.T, body string, status int) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire2AgentRoute {
			t.Errorf("the wait asked %q, want %q", r.URL.Path, wire2AgentRoute)
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestWaitWire2ConfigLoaded_EndsWhenTheTokenAppears(t *testing.T) {
	const token = "deadbeefdeadbeef"
	ts := agentServer(t, `{"data":[{"permissions":[{"pattern":"muster-readiness-`+token+`/*","action":"deny"}]}]}`, http.StatusOK)
	srv := &server{baseURL: ts.URL, username: "opencode", password: "pw"}

	if err := waitForConfigLoaded(context.Background(), srv, token, make(chan struct{})); err != nil {
		t.Fatalf("wait = %v, want nil", err)
	}
}

func TestWaitWire2ConfigLoaded_EndsWhenTheChildExits(t *testing.T) {
	ts := agentServer(t, `{"data":[{"permissions":[]}]}`, http.StatusOK)
	srv := &server{baseURL: ts.URL, username: "opencode", password: "pw"}
	exited := make(chan struct{})
	close(exited)

	if err := waitForConfigLoaded(context.Background(), srv, "token", exited); !errors.Is(err, errExitedBeforeReady) {
		t.Fatalf("wait = %v, want errExitedBeforeReady", err)
	}
}

func TestWaitWire2ConfigLoaded_TimesOutAtTheConfigStep(t *testing.T) {
	shortenReady(t, 200*time.Millisecond)
	ts := agentServer(t, `{"data":[{"permissions":[]}]}`, http.StatusOK)
	srv := &server{baseURL: ts.URL, username: "opencode", password: "pw"}

	err := waitForConfigLoaded(context.Background(), srv, "token", make(chan struct{}))
	var st *driver.StepTimeout
	if !errors.As(err, &st) || st.Step != stepConfig {
		t.Fatalf("wait = %v, want a StepTimeout at %q", err, stepConfig)
	}
}

func TestWaitWire2ConfigLoaded_APageThatNeverCarriesTheTokenTimesOut(t *testing.T) {
	shortenReady(t, 200*time.Millisecond)
	// A 200 that is not the agent list (a redirect page, or an old server) must
	// not be mistaken for the signal: it is polled, and the budget ends the wait.
	ts := agentServer(t, `<html>not the agent list</html>`, http.StatusOK)
	srv := &server{baseURL: ts.URL, username: "opencode", password: "pw"}

	if err := waitForConfigLoaded(context.Background(), srv, "token", make(chan struct{})); err == nil {
		t.Fatal("wait returned nil for a body that never carried the token")
	}
}
