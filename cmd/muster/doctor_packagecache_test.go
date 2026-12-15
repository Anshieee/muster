package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #499: the packagecache.policy row judges the operator's default seeds.

func seedWith(t *testing.T, managers ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, m := range managers {
		if err := os.Mkdir(filepath.Join(dir, m), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func cacheRuleAt(seed string, scope sessionenv.Scope, ms ...fleet.PackageManager) createpolicy.Rule {
	return createpolicy.Rule{AppliesTo: scope, PackageCache: &createpolicy.PackageCacheRule{Seed: fleet.AbsolutePath(seed), Managers: ms}}
}

func TestCheckPackageCachePolicy(t *testing.T) {
	both := []fleet.RuntimeId{tmux.DefaultRuntime, opencode.DefaultRuntime}
	neverMeasured := func() *sandbox.HostReport {
		t.Fatal("a machine with no packageCache rule measured the host")
		return nil
	}
	good := seedWith(t, "go", "npm")
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	oc := sessionenv.Scope{Runtimes: []string{string(opencode.DefaultRuntime)}}
	for _, tc := range []struct {
		name    string
		policy  createpolicy.Policy
		enabled []fleet.RuntimeId
		host    func() *sandbox.HostReport
		want    rowStatus
		summary []string
		detail  []string
		absent  []string
	}{
		{name: "no rule passes without measuring the host", enabled: both, host: neverMeasured,
			want: statusPass, summary: []string{"no default package cache"}},
		{name: "a sandbox-only policy is no cache policy", enabled: both, host: neverMeasured,
			policy: createpolicy.Policy{sandboxRuleOf(createpolicy.SandboxDefault, sessionenv.Scope{})},
			want:   statusPass, summary: []string{"no default package cache"}},
		{name: "a usable seed on a runtime that can start from it passes", enabled: both, host: hostThatOffers,
			policy: createpolicy.Policy{cacheRuleAt(good, oc, fleet.PackageManagerGo, fleet.PackageManagerNpm)},
			want:   statusPass, summary: []string{"1 default package-cache rule", "usable"},
			detail: []string{good, "go, npm", "no `sandbox` rule"}},
		{name: "a sandbox rule beside it drops the coverage note", enabled: both, host: hostThatOffers,
			policy: createpolicy.Policy{sandboxRuleOf(createpolicy.SandboxDefault, sessionenv.Scope{}), cacheRuleAt(good, oc, fleet.PackageManagerGo)},
			want:   statusPass, absent: []string{"no `sandbox` rule"}},
		{name: "a seed that does not exist fails", enabled: both, host: hostThatOffers,
			policy: createpolicy.Policy{cacheRuleAt(filepath.Join(good, "missing"), oc, fleet.PackageManagerGo)},
			want:   statusFail, summary: []string{"cannot be used", "not a directory that exists"}},
		{name: "a seed that is a file fails", enabled: both, host: hostThatOffers,
			policy: createpolicy.Policy{cacheRuleAt(file, oc, fleet.PackageManagerGo)},
			want:   statusFail, summary: []string{"not a directory that exists"}},
		{name: "a manager the seed lacks fails and is named", enabled: both, host: hostThatOffers,
			policy: createpolicy.Policy{cacheRuleAt(good, oc, fleet.PackageManagerGo, fleet.PackageManagerCargo)},
			want:   statusFail, summary: []string{"serve cargo", "no cargo/ directory"}},
		{name: "the multiplexer runtime starts from no cache, so a rule reaching it warns", enabled: both, host: hostThatOffers,
			policy: createpolicy.Policy{cacheRuleAt(good, sessionenv.Scope{}, fleet.PackageManagerGo)},
			want:   statusWarn, summary: []string{string(tmux.DefaultRuntime), "not applied"}},
		{name: "a host that refuses the sandbox warns on opencode", enabled: both, host: hostThatRefuses,
			policy: createpolicy.Policy{cacheRuleAt(good, oc, fleet.PackageManagerGo)},
			want:   statusWarn, summary: []string{string(opencode.DefaultRuntime), "Landlock"}},
		{name: "a rule for a runtime this machine does not enable is not judged", enabled: []fleet.RuntimeId{tmux.DefaultRuntime}, host: hostThatRefuses,
			policy: createpolicy.Policy{cacheRuleAt(good, oc, fleet.PackageManagerGo)},
			want:   statusPass, detail: []string{"reaches no runtime this machine enables"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := checkPackageCachePolicy(tc.policy, tc.enabled, tc.host)
			if row.ID != "packagecache.policy" || row.Status != tc.want {
				t.Fatalf("row = %+v, want status %s", row, tc.want)
			}
			for _, s := range tc.summary {
				if !strings.Contains(row.Summary, s) {
					t.Errorf("summary %q lacks %q", row.Summary, s)
				}
			}
			for _, s := range tc.detail {
				if !strings.Contains(row.Detail, s) {
					t.Errorf("detail %q lacks %q", row.Detail, s)
				}
			}
			for _, s := range tc.absent {
				if strings.Contains(row.Detail, s) {
					t.Errorf("detail %q has %q", row.Detail, s)
				}
			}
		})
	}
}

// The row is part of the doctor's report, decided from the file the machine loads.
func TestDoctor_ReportsThePackageCachePolicyRow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a seed is a POSIX path, and no sandbox mechanism exists there (windows, #303)")
	}
	prev := doctorSandboxHost
	doctorSandboxHost = func() *sandbox.HostReport { return hostThatOffers() }
	t.Cleanup(func() { doctorSandboxHost = prev })

	missing := filepath.Join(t.TempDir(), "nope")
	_, env := policyCfg(t, []any{map[string]any{"packageCache": map[string]any{"seed": missing, "managers": []any{"go"}}}})
	row := rowByID(t, runChecks(context.Background(), testDoctorEnv(env)), "packagecache.policy")
	if row.Status != statusFail || !strings.Contains(row.Summary, "not a directory that exists") {
		t.Fatalf("packagecache.policy = %+v, want a fail for a seed that does not exist", row)
	}

	// A file that does not load makes the policy undecidable, not a pass.
	bad := filepath.Join(t.TempDir(), "fleet.json")
	putCfg(t, bad, startupDoc(map[string]any{"createPolicy": []any{map[string]any{"packageCache": map[string]any{"seed": "rel", "managers": []any{"go"}}}}}))
	row = rowByID(t, runChecks(context.Background(), testDoctorEnv(map[string]string{"FLEET_CONFIG": bad, "FLEET_RUNTIME": "none"})), "packagecache.policy")
	if row.Status != statusSkip || !strings.Contains(row.Summary, "config.load") {
		t.Fatalf("packagecache.policy with a refused file = %+v, want undecidable", row)
	}
}
