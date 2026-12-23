package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #631: the operator's plugin files, and the one way a session gets one.

const guardSource = "export default async () => ({})\n"

// pluginFile writes a plugin file in a directory no session works in.
func pluginFile(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustParsePlugins(t *testing.T, byName map[string]string) OperatorPlugins {
	t.Helper()
	raw, err := json.Marshal(byName)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParseOperatorPlugins(raw)
	if err != nil {
		t.Fatalf("ParseOperatorPlugins(%s): %v", raw, err)
	}
	return p
}

func withGuard(t *testing.T, path string) Option {
	t.Helper()
	return WithOperatorPlugins(mustParsePlugins(t, map[string]string{"guard": path}))
}

func guarded() *fleet.AgentSpec { return &fleet.AgentSpec{Name: "r", Plugins: []string{"guard"}} }

func refusedCreate(t *testing.T, d *Driver, spec fleet.SessionSpec) error {
	t.Helper()
	if spec.Cwd == "" {
		spec.Cwd = fleet.AbsolutePath(t.TempDir())
	}
	_, err := d.Create(context.Background(), testReq, "k-refused", spec)
	if err == nil {
		t.Fatal("the create was accepted")
	}
	return err
}

func pluginListOf(cfg map[string]any) []string {
	list, _ := cfg["plugin"].([]any)
	var out []string
	for _, v := range list {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

func TestParseOperatorPlugins(t *testing.T) {
	for _, none := range []string{"", "null", "{}"} {
		p, err := ParseOperatorPlugins(json.RawMessage(none))
		if err != nil || p.Len() != 0 {
			t.Errorf("ParseOperatorPlugins(%q) = %d, %v, want none", none, p.Len(), err)
		}
	}
	abs := jsonString(filepath.Join(t.TempDir(), "guard.ts"))
	if p, err := ParseOperatorPlugins(json.RawMessage(`{"guard":` + abs + `}`)); err != nil || p.Len() != 1 {
		t.Errorf("a .ts file: %d, %v", p.Len(), err)
	}
	for _, c := range []struct{ raw, want string }{
		{`[]`, "must be an object"},
		{`{"a":` + abs + `,"a":` + abs + `}`, "appears twice"},
		{`{"a b":` + abs + `}`, "is not 1 to 64"},
		{`{"a":1}`, "must be a string"},
		{`{"a":"guard.js"}`, "must be an absolute path"},
		{`{"a":` + jsonString(filepath.Join(t.TempDir(), "guard.json")) + `}`, ".js, .mjs or .ts"},
	} {
		if _, err := ParseOperatorPlugins(json.RawMessage(c.raw)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("ParseOperatorPlugins(%s) = %v, want %q", c.raw, err, c.want)
		}
	}
}

func TestOperatorPlugins_TheSessionGetsACopyAndALoader(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	source := pluginFile(t, "guard.mjs", guardSource)
	d, _ := newIsolatedDriver(t, withGuard(t, source))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{AgentSpec: guarded()})
	dir := mustSeen(t, d, sess.ID).srv.dir
	code := filepath.Join(dir, agentSpecDirName, pluginsDirName)

	got := pluginListOf(sessionConfigOf(t, d, sess.ID))
	if want := []string{fileURL(filepath.Join(code, "01.js"))}; !reflect.DeepEqual(got, want) {
		t.Fatalf("plugin = %v, want the loader alone, %v", got, want)
	}
	if body := readText(t, filepath.Join(code, "01-plugin.mjs")); body != guardSource {
		t.Errorf("the copy holds %q", body)
	}
	loader := readText(t, filepath.Join(code, "01.js"))
	if !strings.Contains(loader, fileURL(filepath.Join(code, "01-plugin.mjs"))) || strings.Contains(loader, source) {
		t.Errorf("the loader must import the copy and never name the operator's path:\n%s", loader)
	}
	if strings.Count(loader, "\nexport ") != 1 {
		t.Errorf("the runtime calls every function a module exports; the loader must export one:\n%s", loader)
	}
	if runtimeMode, err := os.Stat(filepath.Join(code, "01-plugin.mjs")); err != nil || runtimeMode.Mode().Perm()&0o077 != 0 {
		t.Errorf("the copy is not owner-only: %v %v", runtimeMode.Mode(), err)
	}
	// The name is stored, so a build that predates the parts finds no definition.
	stored, err := loadAgentSpecDefinition(dir)
	if err != nil || !reflect.DeepEqual(stored.Plugins, []string{"guard"}) {
		t.Errorf("stored definition = %+v, %v", stored, err)
	}

	// A session whose definition names none is given none.
	plain := mustCreate(t, d, "k2", fleet.SessionSpec{AgentSpec: &fleet.AgentSpec{Name: "p", Prompt: "x"}})
	if _, has := sessionConfigOf(t, d, plain.ID)["plugin"]; has {
		t.Error("a session that named no plugin was given one")
	}
}

func TestOperatorPlugins_Refusals(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	symlink := func(t *testing.T, target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	write := func(t *testing.T, path, body string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, c := range []struct {
		name string
		// make returns the configured path and the create.
		make func(t *testing.T) (string, fleet.SessionSpec)
		want string
	}{
		{"a pre-approved session", func(t *testing.T) (string, fleet.SessionSpec) {
			return pluginFile(t, "g.js", guardSource), fleet.SessionSpec{PermissionMode: fleet.PermissionModeBypass}
		}, "--pure"},
		{"a missing file", func(t *testing.T) (string, fleet.SessionSpec) {
			return filepath.Join(t.TempDir(), "g.js"), fleet.SessionSpec{}
		}, "missing or cannot be read"},
		{"a directory", func(t *testing.T) (string, fleet.SessionSpec) {
			p := filepath.Join(t.TempDir(), "g.js")
			if err := os.Mkdir(p, 0o700); err != nil {
				t.Fatal(err)
			}
			return p, fleet.SessionSpec{}
		}, "not a regular file"},
		{"a file over the bound", func(t *testing.T) (string, fleet.SessionSpec) {
			return pluginFile(t, "g.js", strings.Repeat("/", operatorPluginMaxBytes+1)), fleet.SessionSpec{}
		}, "larger than"},
		{"a file in the working directory", func(t *testing.T) (string, fleet.SessionSpec) {
			cwd := t.TempDir()
			return write(t, filepath.Join(cwd, "g.js"), guardSource), fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a link in the working directory to a file outside it", func(t *testing.T) (string, fleet.SessionSpec) {
			cwd := t.TempDir()
			link := filepath.Join(cwd, "g.js")
			symlink(t, pluginFile(t, "g.js", guardSource), link)
			return link, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a link outside to a file in the working directory", func(t *testing.T) (string, fleet.SessionSpec) {
			cwd := t.TempDir()
			link := filepath.Join(t.TempDir(), "g.js")
			symlink(t, write(t, filepath.Join(cwd, "g.js"), guardSource), link)
			return link, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a chain that passes through the working directory", func(t *testing.T) (string, fleet.SessionSpec) {
			cwd := t.TempDir()
			middle := filepath.Join(cwd, "middle.js")
			symlink(t, pluginFile(t, "g.js", guardSource), middle)
			outer := filepath.Join(t.TempDir(), "g.js")
			symlink(t, middle, outer)
			return outer, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a directory link that lives in the working directory", func(t *testing.T) (string, fleet.SessionSpec) {
			cwd := t.TempDir()
			kept := filepath.Dir(pluginFile(t, "g.js", guardSource))
			symlink(t, kept, filepath.Join(cwd, "plugins"))
			outer := filepath.Join(t.TempDir(), "p")
			symlink(t, filepath.Join(cwd, "plugins"), outer)
			return filepath.Join(outer, "g.js"), fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a working directory named through a link", func(t *testing.T) (string, fleet.SessionSpec) {
			real := t.TempDir()
			cwd := filepath.Join(t.TempDir(), "cwd")
			symlink(t, real, cwd)
			return write(t, filepath.Join(real, "g.js"), guardSource), fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)}
		}, "can replace its file"},
		{"a file in a writable knowledge home", func(t *testing.T) (string, fleet.SessionSpec) {
			home := t.TempDir()
			index := write(t, filepath.Join(home, "MEMORY.md"), "x")
			def := guarded()
			def.Knowledge = &fleet.AgentKnowledge{Index: fleet.AbsolutePath(index), Home: fleet.AbsolutePath(home), Write: true}
			return write(t, filepath.Join(home, "g.js"), guardSource), fleet.SessionSpec{AgentSpec: def}
		}, "can replace its file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, spec := c.make(t)
			d, root := newIsolatedDriver(t, withGuard(t, path))
			if spec.AgentSpec == nil {
				spec.AgentSpec = guarded()
			}
			err := refusedCreate(t, d, spec)
			if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), `"guard"`) {
				t.Fatalf("err = %v, want unsupported naming the plugin and saying %q", err, c.want)
			}
			if strings.Contains(err.Error(), filepath.Dir(path)) {
				t.Errorf("the refusal names a path: %v", err)
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
				t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
			}
		})
	}
}

// A read-only knowledge home is not somewhere the session can write.
func TestOperatorPlugins_AReadOnlyKnowledgeHomeIsNotRefused(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	home := t.TempDir()
	index, source := filepath.Join(home, "MEMORY.md"), filepath.Join(home, "g.js")
	for p, body := range map[string]string{index: "x", source: guardSource} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d, _ := newIsolatedDriver(t, withGuard(t, source))
	def := guarded()
	def.Knowledge = &fleet.AgentKnowledge{Index: fleet.AbsolutePath(index), Home: fleet.AbsolutePath(home)}
	mustCreate(t, d, "k1", fleet.SessionSpec{AgentSpec: def})
}

func TestOperatorPlugins_TheSandboxHalfOfTheJudgement(t *testing.T) {
	d := bareDriver(OperatorToolServers{})
	kept := filepath.Dir(pluginFile(t, "g.js", guardSource))
	plugins := []startPlugin{{name: "guard", through: pathsThrough(filepath.Join(kept, "g.js"))}}
	if err := d.checkPluginsSandbox(plugins, &sandboxPlan{network: fleet.SandboxNetworkOpen, write: []string{t.TempDir()}}); err != nil {
		t.Errorf("a plugin outside every writable path was refused: %v", err)
	}
	for _, c := range []struct {
		plan *sandboxPlan
		want string
	}{
		{&sandboxPlan{network: fleet.SandboxNetworkClosed}, "loopback only"},
		{&sandboxPlan{network: fleet.SandboxNetworkOpen, write: []string{kept}}, "replace the file"},
		{&sandboxPlan{network: fleet.SandboxNetworkOpen, write: []string{filepath.Dir(kept)}}, "replace the file"},
	} {
		err := d.checkPluginsSandbox(plugins, c.plan)
		if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), c.want) {
			t.Errorf("plan %+v: err = %v, want %q", c.plan, err, c.want)
		}
	}
}

func TestOperatorPlugins_A2xRuntimeDeclaresNoPluginsAndRefuses(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	widenSupportedRuntime(t)
	source := pluginFile(t, "g.js", guardSource)
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
	d, root := newIsolatedDriver(t, withGuard(t, source))
	parts := d.Capabilities().AgentSpecParts
	if parts == nil || parts.Plugins || !parts.Commands || !parts.McpServers {
		t.Errorf("agentSpecParts on 2.x = %+v, want commands and mcpServers, no plugins", parts)
	}
	err := refusedCreate(t, d, fleet.SessionSpec{AgentSpec: guarded()})
	if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "agentSpec.plugins") {
		t.Fatalf("err = %v, want unsupported naming the part", err)
	}
	assertNoWayAroundThePlugin(t, err)
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("a refused create left %v", entries)
	}
}

// assertNoWayAroundThePlugin is that a refusal tells no client to start the
// session without its plugin: no reason to fall back on, no advice to leave
// something out.
func assertNoWayAroundThePlugin(t *testing.T, err error) {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Reason != "" || strings.Contains(fe.Message, "instead") ||
		strings.Contains(fe.Message, "send the definition") {
		t.Errorf("err = %v, want no reason and no way around the plugin", err)
	}
}

func TestOperatorPlugins_ASharedDriverRefusesAPluginWithNoWayAround(t *testing.T) {
	d := bareDriver(OperatorToolServers{})
	d.shared = &server{}
	err := d.checkAgentSpec(fleet.SessionSpec{AgentSpec: guarded()})
	if kindOfErr(err) != fleet.ErrorUnsupported {
		t.Fatalf("err = %v, want unsupported", err)
	}
	assertNoWayAroundThePlugin(t, err)
	var fe *fleet.Error
	if err := d.checkAgentSpec(fleet.SessionSpec{AgentSpec: &fleet.AgentSpec{Name: "r"}}); !errors.As(err, &fe) || fe.Reason != fleet.ReasonAgentSpecUnsupported {
		t.Errorf("a definition with no plugin lost its reason: %v", err)
	}
}

func TestOperatorPlugins_AMissingOrStaleReceiptRefusesAndStopsTheServer(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	source := pluginFile(t, "g.js", guardSource)
	for _, mode := range []string{"silent", "stale"} {
		t.Run(mode, func(t *testing.T) {
			d, root := newIsolatedDriver(t, withGuard(t, source))
			cwd := t.TempDir()
			if err := os.WriteFile(filepath.Join(cwd, ".fake-plugins"), []byte(mode), 0o600); err != nil {
				t.Fatal(err)
			}
			err := refusedCreate(t, d, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), AgentSpec: guarded()})
			if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "did not load") || !strings.Contains(err.Error(), "exactly one function") {
				t.Fatalf("err = %v, want unsupported naming the contract", err)
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
				t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
			}
		})
	}
}

// A relaunch holds only the name and the access, so the plugin is judged from the
// stored definition: the operator's setting, the runtime and the file as they are
// then, and a receipt of its own.
func TestOperatorPlugins_ARelaunchJudgesTheStoredName(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	widenSupportedRuntime(t)
	state, cwd := t.TempDir(), t.TempDir()
	source := pluginFile(t, "g.js", guardSource)
	first := newStateDriver(t, state, withGuard(t, source))
	sess := mustCreate(t, first, "k1", fleet.SessionSpec{Prompt: "go", Cwd: fleet.AbsolutePath(cwd), AgentSpec: guarded()})
	dir := mustSeen(t, first, sess.ID).srv.dir
	if err := first.Shutdown(); err != nil {
		t.Fatal(err)
	}

	refused := func(label, want string, opts ...Option) {
		t.Helper()
		d := newStateDriver(t, state, opts...)
		got, ok := listed(t, d)[sess.ID]
		if !ok || got.State.Status != fleet.StatusUnknown || !strings.Contains(got.State.Evidence, want) {
			t.Fatalf("%s: state = %+v (listed %v), want unknown saying %q", label, got.State, ok, want)
		}
		if len(d.live) != 0 {
			t.Errorf("%s: a refused relaunch left a server running", label)
		}
		if !fileExists(filepath.Join(dir, agentSpecDirName, agentSpecPartsFile)) {
			t.Errorf("%s: a refused relaunch did not keep the session's directory", label)
		}
		if err := d.Shutdown(); err != nil {
			t.Fatal(err)
		}
	}
	refused("the plugin removed from the setting", "has not configured")
	t.Run("on 2.x", func(t *testing.T) {
		t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
		refused("the runtime now on 2.x", "2.x", withGuard(t, source))
	})
	if err := os.WriteFile(filepath.Join(cwd, ".fake-plugins"), []byte("silent"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The first start's receipt is gone with its directory: this start has to earn one.
	refused("the plugin no longer loading", "did not load", withGuard(t, source))
	if err := os.Remove(filepath.Join(cwd, ".fake-plugins")); err != nil {
		t.Fatal(err)
	}

	// Repaired, it comes back, with the file as it is now.
	const changed = "export default async () => ({ changed: true })\n"
	if err := os.WriteFile(source, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	d := newStateDriver(t, state, withGuard(t, source))
	t.Cleanup(func() { _ = d.Shutdown() })
	if got, ok := listed(t, d)[sess.ID]; !ok || got.State.Status != fleet.StatusIdle {
		t.Fatalf("state = %+v (listed %v), want the session running again", got.State, ok)
	}
	if body := readText(t, filepath.Join(dir, agentSpecDirName, pluginsDirName, "01-plugin.js")); body != changed {
		t.Errorf("the relaunch kept an old copy: %q", body)
	}
}
