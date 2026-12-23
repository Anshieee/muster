package opencode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #631: the plugin judgement through a real sandbox plan.

func TestOperatorPlugins_ASandboxedSessionIsGivenNoReadGrant(t *testing.T) {
	source := pluginFile(t, "g.js", guardSource)
	d, _ := linuxSandboxDriver(t, withGuard(t, source))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Sandbox: &fleet.SandboxSpec{}, AgentSpec: guarded()})
	sb := mustSeen(t, d, sess.ID).srv.sandbox
	if sb == nil {
		t.Fatal("the session is not sandboxed")
	}
	for _, p := range append(append([]fleet.AbsolutePath(nil), sb.ReadPaths...), sb.WritePaths...) {
		if string(p) == source || string(p) == filepath.Dir(source) {
			t.Errorf("the sandbox was widened to the operator's plugin: %s", p)
		}
	}
}

func TestOperatorPlugins_AFileTheSandboxLetsTheSessionWriteRefuses(t *testing.T) {
	for _, c := range []struct {
		name string
		spec func(kept string) *fleet.SandboxSpec
		want string
	}{
		{"a write path", func(kept string) *fleet.SandboxSpec {
			return &fleet.SandboxSpec{WritePaths: []fleet.AbsolutePath{fleet.AbsolutePath(kept)}}
		}, "replace the file"},
		{"a shared package cache", func(kept string) *fleet.SandboxSpec {
			return &fleet.SandboxSpec{PackageCache: &fleet.SandboxPackageCache{Path: fleet.AbsolutePath(kept), Mode: fleet.PackageCacheShared}}
		}, "replace the file"},
		{"loopback only", func(string) *fleet.SandboxSpec {
			return &fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed}
		}, "loopback only"},
	} {
		t.Run(c.name, func(t *testing.T) {
			source := pluginFile(t, "g.js", guardSource)
			d, root := linuxSandboxDriver(t, withGuard(t, source))
			err := refusedCreate(t, d, fleet.SessionSpec{Sandbox: c.spec(filepath.Dir(source)), AgentSpec: guarded()})
			if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want unsupported saying %q", err, c.want)
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
				t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
			}
		})
	}
}

func TestIntegration_ASandboxedGuardPluginDeniesAToolCall(t *testing.T) {
	v1, _ := integrationRuntimes(t)
	if v1 == "" {
		t.Skip("no 1.x binary")
	}
	stub, rec := v2RecordingStub(t)
	widenSupportedRuntime(t)
	d, _ := linuxSandboxDriver(t, append(guardDriverOptions(t), WithBinary(v2ResolveBin(t, v1)))...)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	guardDenies(t, ctx, d, rec, stub, &fleet.SandboxSpec{})
}
