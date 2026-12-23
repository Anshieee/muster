package opencode

import (
	"os"
	"path/filepath"
	"testing"
)

// muster #706: where a memory kill of a runtime is counted, by the group the
// runtime is in. A scope is gone once the kill has emptied it, so a runtime in a
// scope of its own is counted in the slice above it.
func TestOOMKillsAreCountedInAGroupThatOutlivesTheRuntime(t *testing.T) {
	const own = "/user.slice/app.slice/muster.service"
	for _, c := range []struct{ name, child, want string }{
		{"the service's own group", own, own},
		{"a scope under the session slice", "/user.slice/muster_sessions.slice/run-1.scope", "/user.slice/muster_sessions.slice"},
		{"a plain group beside it", "/user.slice/app.slice/other.service", "/user.slice/app.slice/other.service"},
	} {
		if got := countingGroup(own, c.child); got != c.want {
			t.Errorf("%s: counted in %q, want %q", c.name, got, c.want)
		}
	}
	// A service that is itself a scope (run by hand under one) still reads itself.
	const scope = "/user.slice/app.slice/by-hand.scope"
	if got := countingGroup(scope, scope); got != scope {
		t.Errorf("a service run in a scope is counted in %q", got)
	}
}

func TestReadOOMKills(t *testing.T) {
	root := t.TempDir()
	slice := filepath.Join(root, "muster_sessions.slice")
	if err := os.MkdirAll(slice, 0o755); err != nil {
		t.Fatal(err)
	}
	events := "low 0\nhigh 4\nmax 9\noom 2\noom_kill 3\noom_group_kill 0\n"
	if err := os.WriteFile(filepath.Join(slice, "memory.events"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}
	if n, ok := readOOMKills(slice); !ok || n != 3 {
		t.Fatalf("readOOMKills = %d, %v, want 3", n, ok)
	}
	if _, ok := readOOMKills(filepath.Join(slice, "run-1.scope")); ok {
		t.Fatal("a group that is gone read as counted")
	}
}
