package remote

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// A create's agentSpec across a federation hop (muster #509). The rule under test
// is the mixed-version one, the mirror of sandbox_test: a peer runtime that has
// not declared it translates a definition must never be handed one, because it
// would answer 201 and start a session that follows none of it.

// specPeer serves /v1/runtimes with one row per entry of rows (runtime id →
// whether it declares supportsAgentSpec; absent from the map = an older peer that
// never heard of the field) and records the create bodies it is sent.
func specPeer(t *testing.T, rows map[fleet.RuntimeId]*bool, order ...fleet.RuntimeId) (*httptest.Server, *atomic.Int32, *string, *sync.Mutex) {
	t.Helper()
	var creates atomic.Int32
	var mu sync.Mutex
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/runtimes":
			items := make([]fleet.RuntimeInfo, 0, len(order))
			for _, id := range order {
				items = append(items, availableRuntime(id, fleet.DriverCapabilities{DeadlineMs: 5000, SupportsAgentSpec: rows[id]}, nil))
			}
			_ = json.NewEncoder(w).Encode(peerRuntimesBody(items...))
		case r.URL.Path == "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
			creates.Add(1)
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastBody = string(raw)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(fleet.Session{
				SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
				State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &creates, &lastBody, &mu
}

func tru() *bool { return fleet.Declared(true) }

var defSpec = &fleet.AgentSpec{Name: "researcher", Prompt: "be brief", Access: fleet.AgentAccessSandboxed,
	Knowledge: &fleet.AgentKnowledge{Index: "/m/MEMORY.md", Home: "/m"}}

func TestCreateForwardsAnAgentSpecToAPeerRuntimeThatTranslatesIt(t *testing.T) {
	srv, creates, lastBody, mu := specPeer(t, map[fleet.RuntimeId]*bool{"opencode": tru()}, "opencode")
	d := New("peerbox", srv.URL)
	if _, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Runtime: "opencode", Cwd: "/work", AgentSpec: defSpec}); err != nil {
		t.Fatal(err)
	}
	if creates.Load() != 1 {
		t.Fatalf("creates = %d, want 1", creates.Load())
	}
	mu.Lock()
	body := *lastBody
	mu.Unlock()
	var got struct {
		AgentSpec *fleet.AgentSpec `json:"agentSpec"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.AgentSpec == nil {
		t.Fatalf("create body %s does not carry agentSpec (%v)", body, err)
	}
	if got.AgentSpec.Name != "researcher" || got.AgentSpec.Prompt != "be brief" || got.AgentSpec.Access != fleet.AgentAccessSandboxed ||
		got.AgentSpec.Knowledge == nil || got.AgentSpec.Knowledge.Home != "/m" {
		t.Errorf("the definition changed in transit: %+v", got.AgentSpec)
	}
}

func TestCreateRefusesAnAgentSpecToAPeerThatWouldDropIt(t *testing.T) {
	cases := []struct {
		name string
		rows map[fleet.RuntimeId]*bool
	}{
		{"an older peer that never heard of the field", map[fleet.RuntimeId]*bool{"opencode": nil}},
		{"a runtime that declares it cannot", map[fleet.RuntimeId]*bool{"opencode": fleet.Declared(false)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, creates, _, _ := specPeer(t, c.rows, "opencode")
			d := New("peerbox", srv.URL)
			_, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Runtime: "opencode", Cwd: "/work", AgentSpec: defSpec})
			var fe *fleet.Error
			if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported || fe.Reason != fleet.ReasonAgentSpecUnsupported {
				t.Fatalf("err = %v, want unsupported with reason agent-spec-unsupported", err)
			}
			if creates.Load() != 0 {
				t.Fatalf("the refused create reached the peer %d time(s)", creates.Load())
			}
			// A create that carries no definition is unaffected.
			if _, err := d.Create(context.Background(), caller, "k2", fleet.SessionSpec{Runtime: "opencode", Cwd: "/work"}); err != nil {
				t.Fatalf("plain create: %v", err)
			}
		})
	}
}

func TestCreateJudgesTheRuntimeTheCreateNames(t *testing.T) {
	srv, creates, _, _ := specPeer(t, map[fleet.RuntimeId]*bool{"opencode": tru(), "claude-code-tmux": nil}, "opencode", "claude-code-tmux")
	d := New("peerbox", srv.URL)
	if _, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Runtime: "claude-code-tmux", Cwd: "/work", AgentSpec: defSpec}); kindOf(err) != fleet.ErrorUnsupported {
		t.Fatalf("a runtime that did not declare it was sent a definition: %v", err)
	}
	if creates.Load() != 0 {
		t.Fatal("the refused create reached the peer")
	}
	if _, err := d.Create(context.Background(), caller, "k2", fleet.SessionSpec{Runtime: "opencode", Cwd: "/work", AgentSpec: defSpec}); err != nil {
		t.Fatalf("the runtime that declares it was refused: %v", err)
	}
	// A create that names no runtime goes to the peer's default: the first row it listed.
	if _, err := d.Create(context.Background(), caller, "k3", fleet.SessionSpec{Cwd: "/work", AgentSpec: defSpec}); err != nil {
		t.Fatalf("the default runtime declares it and was refused: %v", err)
	}
}

func TestCreateAsksAgainBeforeRefusingOnStaleEvidence(t *testing.T) {
	// The peer is upgraded between the first read and the create: the cached row
	// says no, the fresh one says yes.
	var declared atomic.Bool
	var creates atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/runtimes":
			var flag *bool
			if declared.Load() {
				flag = tru()
			}
			_ = json.NewEncoder(w).Encode(peerRuntimesBody(availableRuntime("opencode", fleet.DriverCapabilities{DeadlineMs: 5000, SupportsAgentSpec: flag}, nil)))
		case r.URL.Path == "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024})
		case r.Method == http.MethodPost:
			creates.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(fleet.Session{SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
				State: fleet.ObservedState(fleet.StatusIdle, "fixture", nil)})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	d := New("peerbox", srv.URL)
	if err := d.RefreshCapabilities(context.Background(), caller); err != nil {
		t.Fatal(err)
	}
	declared.Store(true)
	if _, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Runtime: "opencode", Cwd: "/work", AgentSpec: defSpec}); err != nil {
		t.Fatalf("an upgraded peer was refused on stale evidence: %v", err)
	}
	if creates.Load() != 1 {
		t.Fatalf("creates = %d", creates.Load())
	}
}

func TestCreateRefusesWhenThePeerCannotBeAskedWhetherItTranslates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", http.StatusBadGateway) }))
	t.Cleanup(srv.Close)
	d := New("peerbox", srv.URL)
	if _, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Runtime: "opencode", Cwd: "/work", AgentSpec: defSpec}); err == nil {
		t.Fatal("a definition was sent to a peer that could not confirm it translates one")
	}
}

// muster #631: a peer that translates definitions and predates a part is never sent
// a create that uses it: it would answer 201 and start a session without it.
func TestCreateRefusesAPartThePeerDoesNotDeclare(t *testing.T) {
	withParts := *defSpec
	withParts.McpServers = []string{"cards"}
	withParts.Commands = []fleet.AgentCommand{{Name: "review", Prompt: "review it"}}
	withParts.Plugins = []string{"guard"}

	rows := []struct {
		name  string
		parts *fleet.AgentSpecParts
		want  []string
	}{
		{"an older peer that never heard of the parts", nil, []string{"agentSpec.commands", "agentSpec.mcpServers", "agentSpec.plugins"}},
		{"a runtime with no plugins", &fleet.AgentSpecParts{Commands: true, McpServers: true}, []string{"agentSpec.plugins"}},
		{"every part", &fleet.AgentSpecParts{Commands: true, McpServers: true, Plugins: true}, nil},
	}
	for _, c := range rows {
		t.Run(c.name, func(t *testing.T) {
			var creates atomic.Int32
			var mu sync.Mutex
			var body string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/v1/runtimes":
					_ = json.NewEncoder(w).Encode(peerRuntimesBody(availableRuntime("opencode",
						fleet.DriverCapabilities{DeadlineMs: 5000, SupportsAgentSpec: tru(), AgentSpecParts: c.parts}, nil)))
				case r.URL.Path == "/v1/health":
					_ = json.NewEncoder(w).Encode(map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024})
				case r.Method == http.MethodPost:
					creates.Add(1)
					raw, _ := io.ReadAll(r.Body)
					mu.Lock()
					body = string(raw)
					mu.Unlock()
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(fleet.Session{SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
						State: fleet.ObservedState(fleet.StatusIdle, "fixture", nil)})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			d := New("peerbox", srv.URL)
			_, err := d.Create(context.Background(), caller, "k1", fleet.SessionSpec{Runtime: "opencode", Cwd: "/work", AgentSpec: &withParts})
			if c.want == nil {
				if err != nil || creates.Load() != 1 {
					t.Fatalf("err = %v, creates = %d; want the create sent", err, creates.Load())
				}
				mu.Lock()
				defer mu.Unlock()
				for _, field := range []string{`"mcpServers":["cards"]`, `"plugins":["guard"]`, `"commands":[{"name":"review","prompt":"review it"}]`} {
					if !strings.Contains(body, field) {
						t.Errorf("the create body lacks %s: %s", field, body)
					}
				}
				return
			}
			// The definition names a plugin, so no refusal of it says to go without.
			var fe *fleet.Error
			if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported || fe.Reason != "" || strings.Contains(fe.Message, "instead") {
				t.Fatalf("err = %v, want unsupported with no reason", err)
			}
			for _, part := range c.want {
				if !strings.Contains(fe.Message, part) {
					t.Errorf("the refusal does not name %s: %s", part, fe.Message)
				}
			}
			if creates.Load() != 0 {
				t.Fatalf("the refused create reached the peer %d time(s)", creates.Load())
			}
			// The definition without its parts still goes.
			if _, err := d.Create(context.Background(), caller, "k2", fleet.SessionSpec{Runtime: "opencode", Cwd: "/work", AgentSpec: defSpec}); err != nil {
				t.Fatalf("a definition with no parts was refused: %v", err)
			}
		})
	}
}

// muster #631: what a peer's refusal says depends on whether a plugin is named,
// for a peer that translates no definition as much as for one that lacks a part.
func TestCreateRefusedForAPeerCarriesAReasonOnlyWithoutAPlugin(t *testing.T) {
	plain := *defSpec
	plain.Commands = []fleet.AgentCommand{{Name: "review", Prompt: "review it"}}
	guarded := plain
	guarded.Plugins = []string{"guard"}
	for _, c := range []struct {
		name   string
		caps   fleet.DriverCapabilities
		def    fleet.AgentSpec
		reason string
	}{
		{"no parts, none named but commands", fleet.DriverCapabilities{SupportsAgentSpec: tru()}, plain, fleet.ReasonAgentSpecUnsupported},
		{"no definitions at all", fleet.DriverCapabilities{}, plain, fleet.ReasonAgentSpecUnsupported},
		{"no definitions at all, a plugin named", fleet.DriverCapabilities{}, guarded, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			caps := c.caps
			caps.DeadlineMs = 5000
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/v1/runtimes":
					_ = json.NewEncoder(w).Encode(peerRuntimesBody(availableRuntime("opencode", caps, nil)))
				case r.Method == http.MethodPost:
					t.Error("the refused create reached the peer")
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			def := c.def
			_, err := New("peerbox", srv.URL).Create(context.Background(), caller, "k1",
				fleet.SessionSpec{Runtime: "opencode", Cwd: "/work", AgentSpec: &def})
			var fe *fleet.Error
			if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported || fe.Reason != c.reason {
				t.Fatalf("err = %v, want unsupported with reason %q", err, c.reason)
			}
			if strings.Contains(fe.Message, "instead") != (len(def.Plugins) == 0 && c.caps.SupportsAgentSpec == nil) {
				t.Errorf("the advice does not fit the definition: %s", fe.Message)
			}
		})
	}
}

// muster #631: a positive answer is cached for minutes, and a peer rolled back in
// that time would take a create naming a plugin and start the session without it.
// So a create that names one asks again; the others still use the cache.
func TestCreateNamingAPluginAsksThePeerAgain(t *testing.T) {
	var rolledBack atomic.Bool
	var asked, creates atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/runtimes":
			asked.Add(1)
			parts := &fleet.AgentSpecParts{Commands: true, McpServers: true, Plugins: true}
			if rolledBack.Load() {
				parts = nil // the older build does not know the field
			}
			_ = json.NewEncoder(w).Encode(peerRuntimesBody(availableRuntime("opencode",
				fleet.DriverCapabilities{DeadlineMs: 5000, SupportsAgentSpec: tru(), AgentSpecParts: parts}, nil)))
		case r.URL.Path == "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024})
		case r.Method == http.MethodPost:
			creates.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(fleet.Session{SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
				State: fleet.ObservedState(fleet.StatusIdle, "fixture", nil)})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	d := New("peerbox", srv.URL)
	create := func(key string, def fleet.AgentSpec) error {
		_, err := d.Create(context.Background(), caller, key, fleet.SessionSpec{Runtime: "opencode", Cwd: "/work", AgentSpec: &def})
		return err
	}
	commands, guarded := *defSpec, *defSpec
	commands.Commands = []fleet.AgentCommand{{Name: "review", Prompt: "review it"}}
	guarded.Plugins = []string{"guard"}
	if err := create("k1", guarded); err != nil {
		t.Fatal(err)
	}

	rolledBack.Store(true)
	before := asked.Load()
	if err := create("k2", commands); err != nil {
		t.Fatalf("a definition naming no plugin is still judged from the cache: %v", err)
	}
	if asked.Load() != before {
		t.Fatalf("the peer was asked again for a definition naming no plugin")
	}
	if err := create("k3", guarded); err == nil || !strings.Contains(err.Error(), "agentSpec.plugins") {
		t.Fatalf("err = %v, want the create refused on a fresh answer", err)
	}
	if asked.Load() == before || creates.Load() != 2 {
		t.Fatalf("asked %d more times, %d creates sent; want the peer asked and the third create withheld", asked.Load()-before, creates.Load())
	}
}
