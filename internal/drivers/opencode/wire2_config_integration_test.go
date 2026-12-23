//go:build unix

package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
// owns that route on 2.x, and this branch does not register it. The operator-agent
// test therefore reads /api/agent raw — the fact "the operator's agent reached the
// runtime, and a project agent of the same name meets it" is what it asserts, and
// it stays true when #697 lands.
//
// Opt-in and skip-clean, exactly as the launch suite:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
//
// None calls t.Parallel: each starts a real server, and this machine runs one test
// process at a time.

// v2ConfigTwoModelStubEnv is the stub provider environment with two models, m and
// m2, and the runtime's own default pinned to def (one the policy in an unpinned
// test may or may not allow). It is what the unpinned-default test needs: a
// catalog listing something a policy allows, and a runtime default to judge.
func v2ConfigTwoModelStubEnv(t *testing.T, stub *v2Stub, def string) map[string]string {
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
		"model": def, "small_model": def,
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
	return v2ConfigSessionAt(t, ctx, bin, "", stub, extra...)
}

// v2ConfigSessionAt is v2ConfigSession with the session's directory named by the
// caller: a test that needs a project (a git worktree with a .opencode directory,
// say) starts the session there rather than in a fresh temporary directory.
func v2ConfigSessionAt(t *testing.T, ctx context.Context, bin, cwd string, stub *v2Stub, extra ...Option) (*Driver, *server, string) {
	t.Helper()
	d, _ := v2LaunchDriver(t, bin, extra...)
	if cwd == "" {
		cwd = t.TempDir()
	}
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
func TestV2Wire_CatalogListsAConfiguredProvider(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d, srv, _ := v2ConfigSession(t, ctx, bin, stub)

	// The configuration source on its own, through the seam the catalog uses and
	// parsed the way its reader parses it: it must name the configured provider's
	// model. Asserted separately, because the provider and model routes list the
	// provider too once a turn has loaded it, and they must not be able to hide a
	// configuration read that is broken.
	var doc json.RawMessage
	if err := d.do(ctx, srv, "GET", "/config", nil, &doc); err != nil {
		t.Fatalf("GET /config through the seam: %v", err)
	}
	ps, ok := wire2ConfigProviders(doc)
	if !ok {
		t.Fatalf("the configuration document is not the shape the catalog reads: %s", truncate(doc, 300))
	}
	if _, ok := ps["stub"]["m"]; !ok {
		t.Fatalf("the configuration source names no model of the configured provider: %v", ps)
	}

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

// ---- 2. a provider the policy does not allow is refused -----------------------

// The runtime lists the configured provider; the policy allows only another, so
// nothing it lists is usable and the create is refused. The refusal names the
// providers the runtime did list, so an operator can see what was skipped.
func TestV2Wire_ADisallowedProviderIsRefused(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d, srv, cwd := v2ConfigSession(t, ctx, bin, stub, WithProviders([]string{"some-other-provider"}))

	_, err := d.checkProviders(ctx, srv, "stub/m", "", fleet.AbsolutePath(cwd))
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("a model on a provider the policy does not allow was not refused: %v", err)
	}
	if !strings.Contains(fe.Message, "no model provider is usable") {
		t.Errorf("the refusal does not say no provider is usable: %s", fe.Message)
	}
	if !strings.Contains(fe.Message, "some-other-provider") {
		t.Errorf("the refusal does not name the policy it judged against: %s", fe.Message)
	}
	if !strings.Contains(fe.Message, "stub") {
		t.Errorf("the refusal does not name the provider the runtime listed: %s", fe.Message)
	}
}

// ---- 3. an unpinned default is judged, both ways -------------------------------

// The configuration defines two models and pins the runtime's own default; the
// policy allows only stub/m. An unpinned create must be judged against that
// default (muster #401): accepted when the default is allowed, refused with a
// reason naming it when it is not. On 2.x the driver reads the default from the
// configuration document's `model` (ADR 575), so both directions prove that read
// and its translation to `provider/model` work.
func TestV2Wire_UnpinnedDefaultIsJudged(t *testing.T) {
	bin := requireV2Probe(t)

	// start is the shared setup: a driver allowing only stub/m, and a server whose
	// configuration pins the runtime default to def.
	start := func(t *testing.T, ctx context.Context, stub *v2Stub, def string) (*Driver, *server, string) {
		t.Helper()
		d, _ := v2LaunchDriver(t, bin, WithProviders([]string{"stub/m"}))
		cwd := t.TempDir()
		srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
			Cwd:  fleet.AbsolutePath(cwd),
			Name: "wire2 unpinned",
			Env:  v2ConfigTwoModelStubEnv(t, stub, def),
		})
		if err != nil {
			t.Fatalf("startSessionServer: %v", err)
		}
		t.Cleanup(srv.teardown)
		return d, srv, cwd
	}

	t.Run("a default the policy allows is accepted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()

		stub := newV2Stub(t)
		d, srv, cwd := start(t, ctx, stub, "stub/m")
		// The catalog must list something the policy allows, or this is the "no
		// usable provider" refusal and not the unpinned judgement.
		if _, err := d.checkProviders(ctx, srv, "stub/m", "", fleet.AbsolutePath(cwd)); err != nil {
			t.Fatalf("the allowed model was refused, so the unpinned case proves nothing: %v", err)
		}
		// The configured default is stub/m, which the policy allows: accepted.
		if _, err := d.checkProviders(ctx, srv, "", "", fleet.AbsolutePath(cwd)); err != nil {
			t.Fatalf("an unpinned create on a default the policy allows was refused: %v", err)
		}
	})

	t.Run("a default the policy does not allow is refused, naming it", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()

		stub := newV2Stub(t)
		d, srv, cwd := start(t, ctx, stub, "stub/m2")
		if _, err := d.checkProviders(ctx, srv, "stub/m", "", fleet.AbsolutePath(cwd)); err != nil {
			t.Fatalf("the allowed model was refused, so the unpinned case proves nothing: %v", err)
		}
		_, err := d.checkProviders(ctx, srv, "", "", fleet.AbsolutePath(cwd))
		var fe *fleet.Error
		if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
			t.Fatalf("an unpinned create on a default the policy does not allow was not refused: %v", err)
		}
		if !strings.Contains(fe.Message, "no model was pinned") {
			t.Errorf("the refusal does not say no model was pinned: %s", fe.Message)
		}
		if !strings.Contains(fe.Message, "stub/m2") {
			t.Errorf("the refusal does not name the default model it judged: %s", fe.Message)
		}
	})
}

// ---- 4. the operator's agent meets a project agent of the same name ------------

// The operator's agent reaches the 2.x runtime, and a project agent of the same
// name merges with it FIELD BY FIELD: the project wins where it sets a field, the
// operator's stays where the project says nothing. That is how opencode merges its
// configuration, so only the real binary can witness it; the same test runs against
// 1.19.x (integration_test.go, TestIntegration_OperatorAgentsMeetAProjectAgentOfTheSameName),
// and this is the 2.x half. Read raw: /agent is #697's route over the seam.
func TestV2Wire_OperatorAgentsMeetAProjectAgent(t *testing.T) {
	bin := requireV2Probe(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on PATH: the runtime reads a project's agents from a git worktree")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// The project: a git worktree whose .opencode names an agent of the same name
	// the operator defines, setting only a description and a prompt.
	// muster #704 finding 4: this test speaks the runtime's raw route, not the
	// driver's seam, so it must name the folder in the runtime's OWN form — the real
	// directory behind any symbolic link a temp dir may be. The runtime keys its
	// project by the kernel's getcwd, so the ask is made against that form; the
	// driver's seam resolves this for its own requests, this test does it by hand.
	// rework 3: a linked folder is not a different project — measured on 2.6.6 it
	// gets the configuration, only late (configuration loads per folder on first
	// use; an unrelated real folder behaves the same). Resolving here just names the
	// same folder the runtime resolves to.
	cwd := resolvePath(t.TempDir())
	if out, err := exec.Command("git", "-C", cwd, "init", "-q", ".").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	agentsDir := filepath.Join(cwd, ".opencode", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "persona.md"),
		[]byte("---\ndescription: the project's description\n---\nthe project's prompt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agents := writeAgentsFile(t, `{"agent": {
  "persona": {"description": "the operator's description", "mode": "primary", "prompt": "the operator's prompt",
              "model": "anthropic/claude-x", "temperature": 0.2},
  "operator-only": {"description": "defined by the operator alone", "mode": "primary"}
}}`)

	stub := newV2Stub(t)
	_, srv, _ := v2ConfigSessionAt(t, ctx, bin, cwd, stub, WithOperatorAgents(agents))

	raw := v2OK(t, srv, "GET", "/api/agent?location[directory]="+url.QueryEscape(cwd), nil)

	// The operator's own agent is listed, in a project that knows nothing of it.
	if !v2Names(raw)["operator-only"] {
		t.Errorf("the operator's agent operator-only is not in the runtime's list: %s", truncate(raw, 300))
	}

	persona, ok := v2AgentNamed(raw, "persona")
	if !ok {
		t.Fatalf("the runtime does not list persona: %s", truncate(raw, 400))
	}
	if got, _ := persona["description"].(string); !strings.Contains(got, "project") {
		t.Errorf("persona description = %q, want the project's, which wins where it sets a field", got)
	}
	if got := v2AgentPrompt(persona); !strings.Contains(got, "project") {
		t.Errorf("persona prompt = %q, want the project's, which wins where it sets a field", got)
	}
	if !v2AgentModelIs(persona["model"], "anthropic", "claude-x") {
		t.Errorf("persona model = %v; want the operator's anthropic/claude-x, which stays where the project says nothing", persona["model"])
	}
	if temp, ok := v2AgentTemperature(persona); !ok || temp != 0.2 {
		t.Errorf("persona temperature = %v; want the operator's 0.2, which stays where the project says nothing", temp)
	}
}

// v2AgentNamed is the element of a GET /api/agent answer whose name is name,
// whichever of its two shapes the answer has.
func v2AgentNamed(raw []byte, name string) (map[string]any, bool) {
	for _, e := range v2Array(raw) {
		if m, ok := e.(map[string]any); ok && m["name"] == name {
			return m, true
		}
	}
	return nil, false
}

// v2AgentModelIs reports whether an agent's `model` field names provider/model,
// whichever spelling the runtime uses: the "provider/model" string the 1.x shape
// carries, or an object with providerID/provider and modelID/model/id.
func v2AgentModelIs(raw any, provider, id string) bool {
	switch v := raw.(type) {
	case string:
		return v == provider+"/"+id
	case map[string]any:
		p, _ := v["providerID"].(string)
		if p == "" {
			p, _ = v["provider"].(string)
		}
		m, _ := v["modelID"].(string)
		if m == "" {
			m, _ = v["model"].(string)
		}
		if m == "" {
			m, _ = v["id"].(string)
		}
		return p == provider && m == id
	}
	return false
}

// v2AgentPrompt is an agent's system prompt. 2.6.6 carries it as `system` (measured
// against the real binary, ADR 575); the 1.x spelling `prompt` is accepted too, so
// the reader is never the reason a run fails on a shape the ADR has not pinned.
func v2AgentPrompt(agent map[string]any) string {
	if s, _ := agent["system"].(string); s != "" {
		return s
	}
	s, _ := agent["prompt"].(string)
	return s
}

// v2AgentTemperature is an agent's temperature. 2.6.6 carries it under
// `request.body.temperature` (measured against the real binary, ADR 575); a
// top-level `temperature` is accepted too, for the same reason as v2AgentPrompt.
func v2AgentTemperature(agent map[string]any) (float64, bool) {
	if req, ok := agent["request"].(map[string]any); ok {
		if body, ok := req["body"].(map[string]any); ok {
			if temp, ok := body["temperature"].(float64); ok {
				return temp, true
			}
		}
	}
	temp, ok := agent["temperature"].(float64)
	return temp, ok
}

// ---- 5. the operator's instructions reach the model ---------------------------

// v2BodyRecorder keeps the request bodies a stub server received, so a test can ask
// what the runtime really sent (the operator's instruction text, say) rather than
// what it was configured with.
type v2BodyRecorder struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (b *v2BodyRecorder) add(raw []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bodies = append(b.bodies, raw)
}

func (b *v2BodyRecorder) bodyContains(sub string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, raw := range b.bodies {
		if bytes.Contains(raw, []byte(sub)) {
			return true
		}
	}
	return false
}

// v2RecordingStub is a v2 stub with its handler wrapped so every request body is
// kept. The wrapper lives here rather than on v2Stub in v2probe_integration_test.go
// (which the launch and probe suites share): the sign-in part (#702) edits that type
// too, so keeping this file's need to itself leaves the branches to merge cleanly.
// httptest.NewUnstartedServer sets the handler before Start, which is the supported
// order for rearranging a test server.
func v2RecordingStub(t *testing.T) (*v2Stub, *v2BodyRecorder) {
	t.Helper()
	stub := &v2Stub{}
	rec := &v2BodyRecorder{}
	inner := http.HandlerFunc(stub.handle)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		rec.add(raw)
		inner.ServeHTTP(w, r)
	}))
	ts.Start()
	stub.Server = ts
	t.Cleanup(ts.Close)
	return stub, rec
}

// The operator's instruction file is copied into the session's own configuration
// (writeSessionConfig, muster #504) and the runtime reads it into the model's
// context. What is asserted is the request the stub provider RECEIVES, not the
// file the driver wrote: the text being on the wire is the fact that matters, and
// the control below keeps a missing marker from reading as the driver not having
// written the copy at all.
func TestV2Wire_InstructionsReachTheModel(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	const marker = "OPERATOR-INSTRUCTION-MARKER-7f3a"
	src := filepath.Join(t.TempDir(), "rules.md")
	if err := os.WriteFile(src, []byte("Follow the operator's rules: "+marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stub, rec := v2RecordingStub(t)
	_, srv, cwd := v2ConfigSession(t, ctx, bin, stub, WithOperatorInstructions([]string{src}))

	// The control: the session's own configuration really names the instruction
	// copy, so a missing marker is the runtime not reading it, not the driver not
	// writing it.
	raw, err := os.ReadFile(filepath.Join(srv.dir, permissionConfigRel))
	if err != nil {
		t.Fatalf("reading the session's config: %v", err)
	}
	if !strings.Contains(string(raw), "instructions") {
		t.Fatalf("the session's configuration names no instruction file: %s", truncate(raw, 300))
	}

	id := v2Create2x(t, srv, cwd)
	v2Prompt2x(t, srv, id, "please answer")
	v2WaitIdle2x(t, srv, id, 60*time.Second)

	if !rec.bodyContains(marker) {
		t.Errorf("the operator's instruction text never reached the model provider")
	}
}

// ---- 6. a tool server that fails refuses the start ----------------------------

// A tool server the runtime cannot keep up is reported `failed` (ADR 575), and the
// driver's check must refuse the create rather than start a session whose agent
// silently lacks the tool. The control polls the runtime until it reports `failed`,
// so the refusal is the status check's own doing and not a server that had not
// started yet.
func TestV2Wire_AToolServerThatFailsRefusesTheStart(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	defs, err := ParseOperatorToolServers(json.RawMessage(
		`{"badsrv":{"type":"local","command":["/bin/sh","-c","exit 1"],"timeout":10000}}`))
	if err != nil {
		t.Fatalf("parsing the operator tool server: %v", err)
	}
	stub := newV2Stub(t)
	d, srv, cwd := v2ConfigSession(t, ctx, bin, stub, WithOperatorToolServers(defs))
	if len(srv.toolServers) == 0 {
		t.Fatal("the started session carries no tool server, so the check would pass vacuously")
	}

	// The control: the runtime itself reports the server listed and failed.
	v2Poll(t, srv, "/api/mcp", 30*time.Second,
		func(raw []byte) bool { return v2MCPStatus(raw)["badsrv"] == "failed" })

	err = d.checkToolServers(ctx, srv, fleet.AbsolutePath(cwd))
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("a tool server the runtime reports failed was not refused: %v", err)
	}
	if !strings.Contains(fe.Message, "badsrv") {
		t.Errorf("the refusal does not name the failed server: %s", fe.Message)
	}
	if !strings.Contains(fe.Message, "failed") {
		t.Errorf("the refusal does not name the status the runtime reported: %s", fe.Message)
	}
}

// ---- extras the plan's names do not cover --------------------------------------

// An allowed model passes the provider policy: the positive control the refusal
// tests are read against.
func TestV2Wire_ProviderPolicyPermitsAnAllowedModel(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d, srv, cwd := v2ConfigSession(t, ctx, bin, stub, WithProviders([]string{"stub"}))

	if _, err := d.checkProviders(ctx, srv, "stub/m", "", fleet.AbsolutePath(cwd)); err != nil {
		t.Fatalf("a model the runtime lists and the policy allows was refused: %v", err)
	}
}

// A model the runtime does not list at all is refused as invalid: a different
// outcome from a provider the policy does not allow, and the one the existing
// test covered.
func TestV2Wire_ProviderPolicyRefusesAModelOutsideTheCatalog(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	// A short settle window: the refusal waits it out re-reading, and the stub
	// server's catalog does not change, so the outcome is the same either way.
	d, srv, cwd := v2ConfigSession(t, ctx, bin, stub,
		WithProviders([]string{"stub"}), withCatalogTiming(500*time.Millisecond, 100*time.Millisecond))

	_, err := d.checkProviders(ctx, srv, "stub/not-in-the-catalog", "", fleet.AbsolutePath(cwd))
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorInvalid {
		t.Fatalf("a model the runtime does not list was not refused as invalid: %v", err)
	}
	if !strings.Contains(fe.Message, "not in the runtime's own catalog") {
		t.Errorf("the refusal does not say the model is outside the catalog: %s", fe.Message)
	}
}

// checkToolServers reads GET /mcp and decodes the 1.x map; a 2.x runtime answers
// an array. The seam reshapes it, so a connected server passes. The raw read is
// the control. Kept alongside the failing case: the connected server is the one
// the failure is contrasted with.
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

// ---- the tolerant readers, pinned without a runtime ----------------------------

// The agent test reads /api/agent raw and decodes it through the readers below,
// which accept both the 1.x spelling and the 2.6.6 element shape (ADR 575 records
// that shape: the prompt is `system`, the model is an `{id, providerID}` object, and
// the temperature is under `request.body`). They run everywhere, so a spelling they
// get wrong is caught here even when no 2.x binary is present to run the test above.

func TestV2AgentModelIsSpellings(t *testing.T) {
	cases := []struct {
		name string
		raw  any
		want bool
	}{
		{"1.x string", "anthropic/claude-x", true},
		{"another string", "openai/gpt", false},
		{"2.x providerID+model", map[string]any{"providerID": "anthropic", "model": "claude-x"}, true},
		{"provider+id", map[string]any{"provider": "anthropic", "id": "claude-x"}, true},
		{"modelID spelling", map[string]any{"providerID": "anthropic", "modelID": "claude-x"}, true},
		{"wrong provider", map[string]any{"providerID": "openai", "model": "claude-x"}, false},
		{"no model", map[string]any{"providerID": "anthropic"}, false},
		{"null", nil, false},
	}
	for _, c := range cases {
		if got := v2AgentModelIs(c.raw, "anthropic", "claude-x"); got != c.want {
			t.Errorf("%s: v2AgentModelIs(%v) = %v, want %v", c.name, c.raw, got, c.want)
		}
	}
}

func TestV2AgentNamedPicksTheElement(t *testing.T) {
	raw := []byte(`[{"name":"a","description":"x"},{"name":"b","model":"p/m"}]`)
	got, ok := v2AgentNamed(raw, "b")
	if !ok || got["model"] != "p/m" {
		t.Fatalf("v2AgentNamed picked %v (ok=%v), want the element named b", got, ok)
	}
	if _, ok := v2AgentNamed(raw, "missing"); ok {
		t.Fatalf("v2AgentNamed found an element that is not in the list")
	}
}

// The exact element 2.6.6 answers for GET /api/agent (ADR 575): the prompt is
// `system`, the model is an `{id, providerID}` object, and the temperature is under
// `request.body`. Pinned with no runtime, so the readers the gated agent test uses
// are checked even when no 2.x binary is present.
func TestV2AgentReadsTheMeasuredElement(t *testing.T) {
	raw := []byte(`[{"id":"persona","name":"persona","mode":"primary","hidden":false,
		"description":"the project's description","system":"the project's prompt",
		"model":{"id":"claude-x","providerID":"anthropic"},
		"request":{"body":{"temperature":0.2},"headers":{},"settings":{}}}]`)

	agent, ok := v2AgentNamed(raw, "persona")
	if !ok {
		t.Fatal("v2AgentNamed did not find persona in the measured element")
	}
	if got := v2AgentPrompt(agent); got != "the project's prompt" {
		t.Errorf("v2AgentPrompt = %q, want the measured `system`", got)
	}
	if temp, ok := v2AgentTemperature(agent); !ok || temp != 0.2 {
		t.Errorf("v2AgentTemperature = %v (ok=%v), want the measured request.body.temperature 0.2", temp, ok)
	}
	if !v2AgentModelIs(agent["model"], "anthropic", "claude-x") {
		t.Errorf("v2AgentModelIs(%v) = false, want the measured {id, providerID} object", agent["model"])
	}
}
