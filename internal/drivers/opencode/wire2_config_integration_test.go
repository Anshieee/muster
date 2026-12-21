//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #701: the CONFIG path against a REAL 2.x server — the model catalog
// (read from three sources, not one route), the provider policy built on it, the
// operator's tool server, and the operator's agent and instructions. These are
// the facts ADR 575 names under "the model catalog" and the `config` part of the
// plan on #575.
//
// The reads go through the driver's own call sites (readCatalog, checkProviders,
// checkToolServers), so the seam this branch registers — /config and /mcp, and
// the raw /api/provider and /api/model — is what is exercised. A raw read of the
// runtime is used as the control, so a green here is not the seam's own claim.
//
// /agent is deliberately NOT driven through the seam: the permission part (#697)
// owns that route on 2.x, and this branch registers it too. The operator-agent
// test therefore reads /api/agent raw — the fact "the operator's agent reached
// the runtime" is what it asserts, and it stays true when #697 lands.
//
// Opt-in and skip-clean, exactly as the launch suite:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
//
// None calls t.Parallel: each starts a real server, and this machine runs one test
// process at a time.

// v2ConfigTwoModelStubEnv is the stub provider environment with two models, m and
// m2, and the runtime's own default pinned to m2 (one the policy below does not
// allow). It is what the unpinned-create test needs: a catalog listing something
// the policy allows, and a runtime default it does not.
func v2ConfigTwoModelStubEnv(t *testing.T, stub *v2Stub) map[string]string {
	t.Helper()
	model := func(name string) map[string]any {
		return map[string]any{"name": name, "tool_call": true,
			"limit": map[string]any{"context": 100000, "output": 4000}}
	}
	cfg := map[string]any{
		"provider": map[string]any{"stub": map[string]any{
			"npm": "@ai-sdk/openai-compatible", "name": "stub",
			"options": map[string]any{"baseURL": stub.URL + "/v1", "apiKey": "x"},
			"models":  map[string]any{"m": model("m"), "m2": model("m2")},
		}},
		"model": "stub/m2", "small_model": "stub/m2",
	}
	raw, _ := json.Marshal(cfg)
	return map[string]string{
		"OPENCODE_CONFIG_CONTENT":     string(raw),
		"OPENCODE_DISABLE_AUTOUPDATE": "1",
	}
}

// v2ConfigSession is the common setup: a driver over the real binary, one started
// session with the stub environment, and its directory. The caller reads the
// catalog and the driver's checks; the session is torn down at cleanup.
func v2ConfigSession(t *testing.T, ctx context.Context, bin string, stub *v2Stub, extra ...Option) (*Driver, *server, string) {
	t.Helper()
	d, _ := v2LaunchDriver(t, bin, extra...)
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 config",
		Env:  v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	t.Cleanup(srv.teardown)
	if srv.wire != wire2 {
		t.Fatalf("server wire = %v, want wire2", srv.wire)
	}
	return d, srv, cwd
}

// ---- 1. the catalog names the provider the configuration defines ---------------

// 2.x has no route that lists a provider the configuration defines (ADR 575), so
// the catalog is read from the configuration document among other sources. The
// stub provider is defined only in the session's own configuration, so it is
// listed ONLY through that source — a catalog read that missed it would come back
// empty or unknown.
func TestV2Wire_CatalogReadsTheConfiguredProvider(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d, srv, _ := v2ConfigSession(t, ctx, bin, stub)

	// The control: the runtime's own configuration really names the provider, so
	// the catalog read below is not being asked for something that is not there.
	raw := v2OK(t, srv, "GET", "/api/config", nil)
	if !strings.Contains(string(raw), "stub") {
		t.Fatalf("the runtime's /api/config does not mention the configured provider, so the catalog read cannot list it: %s", truncate(raw, 300))
	}

	ans, read, err := d.readCatalog(ctx, srv)
	if err != nil {
		t.Fatalf("readCatalog: %v", err)
	}
	if read != catalogListed {
		t.Fatalf("read = %v, want catalogListed (ids %v)", read, ans.ids)
	}
	if !ans.ids.has("stub/m") {
		t.Errorf("the catalog %v does not list the configured provider's model stub/m", ans.ids)
	}
}

// ---- 2. an allowed model passes the provider policy ---------------------------

func TestV2Wire_ProviderPolicyPermitsAnAllowedModel(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d, srv, cwd := v2ConfigSession(t, ctx, bin, stub, WithProviders([]string{"stub"}))

	if err := d.checkProviders(ctx, srv, "stub/m", fleet.AbsolutePath(cwd)); err != nil {
		t.Fatalf("a model the runtime lists and the policy allows was refused: %v", err)
	}
}

// ---- 3. a model outside the catalog is refused --------------------------------

func TestV2Wire_ProviderPolicyRefusesAModelOutsideTheCatalog(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	// A short settle window: the refusal waits it out re-reading, and the stub
	// server's catalog does not change, so the outcome is the same either way.
	d, srv, cwd := v2ConfigSession(t, ctx, bin, stub,
		WithProviders([]string{"stub"}), withCatalogTiming(500*time.Millisecond, 100*time.Millisecond))

	err := d.checkProviders(ctx, srv, "stub/not-in-the-catalog", fleet.AbsolutePath(cwd))
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorInvalid {
		t.Fatalf("a model the runtime does not list was not refused as invalid: %v", err)
	}
	if !strings.Contains(fe.Message, "not in the runtime's own catalog") {
		t.Errorf("the refusal does not say the model is outside the catalog: %s", fe.Message)
	}
}

// ---- 4. an unpinned create under model rules is refused ------------------------

// The configuration defines two models and pins the runtime's own default to
// stub/m2; the policy allows only stub/m. An unpinned create must be refused
// (muster #401), because the runtime would run it on a model the operator did not
// allow. On 2.x the driver cannot learn a provider's own default (ADR 575 did not
// measure where it is reported), so the refusal is the fail-closed answer either
// way — which is exactly what this asserts.
func TestV2Wire_UnpinnedCreateUnderModelRulesIsRefused(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d, _ := v2LaunchDriver(t, bin, WithProviders([]string{"stub/m"}))
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 unpinned",
		Env:  v2ConfigTwoModelStubEnv(t, stub),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	defer srv.teardown()

	// The catalog must list something the policy allows, or this is the "no usable
	// provider" refusal and not the unpinned one.
	if err := d.checkProviders(ctx, srv, "stub/m", fleet.AbsolutePath(cwd)); err != nil {
		t.Fatalf("the allowed model was refused, so the unpinned case proves nothing: %v", err)
	}

	err = d.checkProviders(ctx, srv, "", fleet.AbsolutePath(cwd))
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("an unpinned create under a model-narrowing policy was not refused: %v", err)
	}
	if !strings.Contains(fe.Message, "no model was pinned") {
		t.Errorf("the refusal does not name the unpinned default as the reason: %s", fe.Message)
	}
}

// ---- 5. the operator's tool server holds through the seam ----------------------

// checkToolServers reads GET /mcp and decodes the 1.x map; a 2.x runtime answers
// an array. The seam reshapes it, so a connected server passes. The raw read is
// the control.
func TestV2Wire_ToolServerCheckHoldsThroughTheSeam(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "mcp-report.json")
	defs, err := ParseOperatorToolServers(json.RawMessage(fmt.Sprintf(
		`{"probesrv":{"type":"local","command":[%q,"__mcp",%q],"timeout":10000}}`, exe, report)))
	if err != nil {
		t.Fatalf("parsing the operator tool server: %v", err)
	}
	stub := newV2Stub(t)
	d, srv, cwd := v2ConfigSession(t, ctx, bin, stub, WithOperatorToolServers(defs))
	if len(srv.toolServers) == 0 {
		t.Fatal("the started session carries no tool server, so the check would pass vacuously")
	}

	// The control: the runtime itself reports the server listed and connected.
	v2Poll(t, srv, "/api/mcp", 30*time.Second,
		func(raw []byte) bool { return v2MCPStatus(raw)["probesrv"] == "connected" })

	if err := d.checkToolServers(ctx, srv, fleet.AbsolutePath(cwd)); err != nil {
		t.Fatalf("the driver's tool-server check refused a server the runtime reports connected: %v", err)
	}
}

// ---- 6. the operator's agent and instructions hold -----------------------------

// The operator's agent reaches the 2.x runtime (read raw: /agent is #697's route
// over the seam), and the operator's instruction file reaches the session's own
// configuration, naming a copy of exactly what the operator wrote.
func TestV2Wire_OperatorAgentsAndInstructionsHold(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	const instructionText = "Always answer with the operator's rules in mind.\n"
	src := filepath.Join(t.TempDir(), "rules.md")
	if err := os.WriteFile(src, []byte(instructionText), 0o600); err != nil {
		t.Fatal(err)
	}
	agents := writeAgentsFile(t, operatorAgentsFile)
	stub := newV2Stub(t)
	_, srv, _ := v2ConfigSession(t, ctx, bin, stub,
		WithOperatorAgents(agents), WithOperatorInstructions([]string{src}))

	// The operator's agent is in the runtime's own list.
	if !v2Names(v2OK(t, srv, "GET", "/api/agent", nil))["persona"] {
		t.Errorf("the operator's agent is not in the runtime's list")
	}

	// The session's own configuration names the instruction copy, and the copy
	// holds the operator's text.
	raw, err := os.ReadFile(filepath.Join(srv.dir, permissionConfigRel))
	if err != nil {
		t.Fatalf("reading the session's config: %v", err)
	}
	var cfg struct {
		Instructions []string `json:"instructions"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("the session's config is not JSON: %v", err)
	}
	if len(cfg.Instructions) == 0 {
		t.Fatalf("the session's configuration names no instruction file: %s", truncate(raw, 300))
	}
	for _, p := range cfg.Instructions {
		if !filepath.IsAbs(p) && !strings.HasPrefix(p, srv.dir) {
			t.Errorf("an instruction path %q is not the session's own copy", p)
		}
	}
	found := false
	for _, p := range cfg.Instructions {
		text, err := os.ReadFile(p)
		if err != nil {
			t.Errorf("the configuration names instruction file %q, which cannot be read: %v", p, err)
			continue
		}
		if strings.Contains(string(text), strings.TrimSpace(instructionText)) {
			found = true
		}
	}
	if !found {
		t.Errorf("no instruction file the configuration names holds the operator's text")
	}
}
