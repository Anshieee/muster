package opencode

import (
	"strings"
	"testing"
)

// muster #696: the two launch-side facts a stand-in cannot show as cheaply —
// the 2.x argv and the 2.x file-watcher variable. Both are pure decisions made
// in one place (buildServeCmdFor, buildEnvFor), so they are pinned here as unit
// tests; the launch integration test (wire2_launch_integration_test.go) drives
// the same functions against a real 2.x binary when one is present.

func TestBuildServeCmdFor_EachLineGetsTheArgumentsItAccepts(t *testing.T) {
	// 2.x (docs/adr/575): `--print-logs` is gone and the log level is lowercase
	// only — `--log-level WARN` is refused — so the 1.x argv would not even start
	// a 2.x server.
	two := buildServeCmdFor(wire2, "/bin/true", "", 1234, wire2Username, "cred", nil, nil)
	if contains(two.Args, "--print-logs") {
		t.Errorf("2.x argv = %v carries --print-logs, which 2.x does not accept", two.Args)
	}
	if v, _ := flagValue(two.Args, "--log-level"); v != "warn" {
		t.Errorf("2.x --log-level = %q, want warn (lowercase)", v)
	}
	if contains(two.Args, "--pure") {
		t.Errorf("2.x argv = %v carries --pure, which 2.x does not accept", two.Args)
	}

	// The 1.x line is unchanged: --print-logs (#288, so the bounded capture has a
	// name to read) and the uppercase level.
	one := buildServeCmdFor(wire1, "/bin/true", "", 1234, defaultUsername, "cred", nil, nil)
	if !contains(one.Args, "--print-logs") {
		t.Errorf("1.x argv = %v, want --print-logs (muster #288)", one.Args)
	}
	if v, _ := flagValue(one.Args, "--log-level"); v != "WARN" {
		t.Errorf("1.x --log-level = %q, want WARN", v)
	}
}

func TestBuildEnvFor_EachLineGetsTheWatcherVariableItReads(t *testing.T) {
	const oneX = "OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER" // 1.x (muster #682)
	const twoX = "OPENCODE_DISABLE_FILEWATCHER"              // 2.x (docs/adr/575)
	for _, name := range []string{oneX, twoX} {
		if ownedName(name) {
			t.Fatalf("%s is an owned name, so a caller could not replace it", name)
		}
	}
	d, _ := newIsolatedDriver(t)
	value := func(w wireProtocol, name string) string {
		for _, kv := range d.buildEnvFor(w, t.TempDir(), nil) {
			if k, v, ok := strings.Cut(kv, "="); ok && k == envKey(name) {
				return v
			}
		}
		return "<unset>"
	}
	if got := value(wire2, twoX); got != "1" {
		t.Errorf("2.x %s = %q, want 1", twoX, got)
	}
	if got := value(wire2, oneX); got != "<unset>" {
		// Setting the 1.x name on 2.x has no effect (docs/adr/575), so it must not
		// be set: a wrong variable is worse than none, because it reads as done.
		t.Errorf("2.x set %s = %q; the 1.x name has no effect on 2.x", oneX, got)
	}
	if got := value(wire1, oneX); got != "1" {
		t.Errorf("1.x %s = %q, want 1", oneX, got)
	}
	if got := value(wire1, twoX); got != "<unset>" {
		t.Errorf("1.x set %s = %q; the 2.x name has no effect on 1.x", twoX, got)
	}
}

// muster #722: the plugin install's npm audit was measured on 1.19.6 only, so the
// default is set on the 1.x line and the 2.x line keeps the runtime's own default
// until 2.x is measured. Pinned here so leaving 2.x out is a decision, not an
// oversight.
func TestBuildEnvFor_AuditDefaultIsSetOnOneXAlone(t *testing.T) {
	const name = "npm_config_audit"
	if ownedName(name) {
		t.Fatalf("%s is an owned name, so a caller could not replace it", name)
	}
	d, _ := newIsolatedDriver(t)
	value := func(w wireProtocol, name string) string {
		for _, kv := range d.buildEnvFor(w, t.TempDir(), nil) {
			if k, v, ok := strings.Cut(kv, "="); ok && k == envKey(name) {
				return v
			}
		}
		return "<unset>"
	}
	if got := value(wire1, name); got != "false" {
		t.Errorf("1.x %s = %q, want false (muster #722)", name, got)
	}
	if got := value(wire2, name); got != "<unset>" {
		t.Errorf("2.x %s = %q; the audit default is not measured on 2.x, so it must not be set", name, got)
	}
}
