package opencode

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
)

// muster #696, #704: the 2.x line is a version the driver knows how to run, and
// the SERVICE now admits one build of it — exactly 2.6.6 — on the strength of
// the gated suite (supportedRuntime, runtimeversion.go). These prove the set
// still refuses every OTHER 2.x runtime, that a test can widen the 1.x range's
// ceiling (inside a _test.go file) to exercise a start on a version outside the
// set, that a build below the floor is refused either way, and that the wire is
// read from the version the same way. The stand-in runtime
// (fakeopencode_test.go) reports whatever FAKE_OPENCODE_VERSION says, so no real
// binary is needed.

// widenSupportedRuntime raises the 1.x range's ceiling for one test so a start
// on a 2.x binary OUTSIDE the set can be exercised (muster #696 item 7): the
// service's set is unchanged and the driver still refuses such a runtime in
// production. The set is copied before it is widened, so the mutation cannot
// reach the variable the rest of the process reads, and it is restored when the
// test ends. The floor is left alone, so a below-the-floor build stays refused;
// the exact 2.6.6 entry is left alone too, so the widening does not depend on
// what is admitted by hand.
func widenSupportedRuntime(t *testing.T) {
	t.Helper()
	old := supportedRuntime
	ranges := make([]versionRange, len(supportedRuntime.ranges))
	copy(ranges, supportedRuntime.ranges)
	exact := make([]semver, len(supportedRuntime.exact))
	copy(exact, supportedRuntime.exact)
	ranges[0].below = semver{major: 3, minor: 0, patch: 0, set: true}
	supportedRuntime = supportedVersions{ranges: ranges, exact: exact}
	t.Cleanup(func() { supportedRuntime = old })
}

func newVersionDriver(t *testing.T, version string) *Driver {
	t.Helper()
	t.Setenv("FAKE_OPENCODE_VERSION", version)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(context.Background(), "test-machine",
		WithBinary(exe), WithSessionRoot(t.TempDir()),
		withoutStraySweep(), withoutCatalogRefresh(), withStatusTTL(0, 0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })
	return d
}

func TestRequireSupportedRuntime_Refuses2xUnlessTheRangeIsWidened(t *testing.T) {
	// 2.6.5 is on the 2.x line and is NOT the one build the set admits, so the
	// unchanged set refuses it; widening the ceiling lets it through.
	d := newVersionDriver(t, "2.6.5")

	err := d.requireSupportedRuntime(context.Background())
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("a 2.x runtime outside the set was not refused by the unchanged set: %v", err)
	}

	widenSupportedRuntime(t)
	if err := d.requireSupportedRuntime(context.Background()); err != nil {
		t.Fatalf("widening the range did not let the 2.x runtime through: %v", err)
	}
}

// muster #704: the one admitted 2.x build starts with no widening at all.
func TestRequireSupportedRuntime_AdmitsExactlyTheOneBuild(t *testing.T) {
	if err := newVersionDriver(t, "2.6.6").requireSupportedRuntime(context.Background()); err != nil {
		t.Fatalf("the admitted 2.6.6 runtime was refused: %v", err)
	}
	// The neighbours on the same line are not admitted by riding in on it.
	for _, v := range []string{"2.6.5", "2.6.7", "2.7.0"} {
		err := newVersionDriver(t, v).requireSupportedRuntime(context.Background())
		var fe *fleet.Error
		if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
			t.Fatalf("%s was not refused, so the admission is not exact: %v", v, err)
		}
	}
}

func TestRequireSupportedRuntime_KeepsTheRangeAndTheFloor(t *testing.T) {
	// A supported 1.x runtime starts with no widening at all.
	if err := newVersionDriver(t, "1.19.6").requireSupportedRuntime(context.Background()); err != nil {
		t.Fatalf("a supported 1.x runtime was refused: %v", err)
	}
	// Widening the ceiling turns off the 2.x refusal only: a build below the
	// floor is genuinely unsupported and stays refused.
	d := newVersionDriver(t, "1.10.0")
	widenSupportedRuntime(t)
	err := d.requireSupportedRuntime(context.Background())
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("widening the range let a below-the-floor runtime through: %v", err)
	}
}

func TestRuntimeWireFor_ReadsTheLineFromTheVersion(t *testing.T) {
	if got := newVersionDriver(t, "2.6.6").runtimeWireFor(context.Background()); got != wire2 {
		t.Errorf("2.6.6 -> %v, want wire2", got)
	}
	if got := newVersionDriver(t, "1.19.6").runtimeWireFor(context.Background()); got != wire1 {
		t.Errorf("1.19.6 -> %v, want wire1", got)
	}
}

func TestReadyRoute_IsTheLinesOwn(t *testing.T) {
	if got := readyRoute(wire2); got != "/api/info" {
		t.Errorf("2.x readiness route = %q, want /api/info", got)
	}
	if got := readyRoute(wire1); got != "/session" {
		t.Errorf("1.x readiness route = %q, want /session", got)
	}
}

// relaunchLineRefusal is one-directional (muster #696 item 3): a 2.x session is
// refused by a 1.19.x runtime, but a 1.19.x session MOVES to 2.x at its first
// relaunch there, which is the upgrade the feature exists for.
func TestRelaunchLineRefusal_OnlyRefusesTheOneDirection(t *testing.T) {
	oneX := &sessionRecord{Version: recordVersion, ID: "ses_x", Wire: wire1RecordName}
	twoX := &sessionRecord{Version: recordVersion, ID: "ses_x", Wire: wire2RecordName}
	old := &sessionRecord{Version: recordVersion, ID: "ses_x"} // from before the field existed

	cases := []struct {
		name string
		rec  *sessionRecord
		now  wireProtocol
		want bool // refused
	}{
		{"2.x session on a 1.x runtime", twoX, wire1, true},
		{"2.x session on a 2.x runtime", twoX, wire2, false},
		{"1.x session on a 1.x runtime", oneX, wire1, false},
		{"1.x session moving to 2.x", oneX, wire2, false},
		{"an old record on a 1.x runtime", old, wire1, false},
		{"an old record moving to 2.x", old, wire2, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := relaunchLineRefusal(tc.rec, tc.now)
			if tc.want {
				if err == nil || !strings.Contains(err.Error(), "not relaunched on the other line") {
					t.Fatalf("refusal = %v, want the other-line refusal", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("refusal = %v, want nil", err)
			}
		})
	}
}

func TestRelaunch_RefusesASessionFromTheOtherLine(t *testing.T) {
	// The record says this session ran on the 2.x line; this machine's runtime
	// reports 1.19.6. The relaunch must be refused before any process exists,
	// naming both lines (muster #696).
	t.Setenv("FAKE_OPENCODE_VERSION", "1.19.6")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	d, err := New(context.Background(), "test-machine",
		WithBinary(exe), WithSessionRoot(root),
		withoutStraySweep(), withoutCatalogRefresh(), withStatusTTL(0, 0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })

	dir, err := privfs.MkdirTemp(root, "muster-opencode-")
	if err != nil {
		t.Fatal(err)
	}
	rec := &sessionRecord{Version: recordVersion, ID: "ses_x", Dir: dir, Wire: wire2RecordName}
	if _, _, err := d.relaunch(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "not relaunched on the other line") {
		t.Fatalf("relaunch = %v, want the other-line refusal", err)
	}
}

// A session read back from disk (a state read, an adoption probe, a revive) must
// speak the wire its record kept, not the 1.x line by default — otherwise a
// session that ran on 2.x would be read on 1.x. muster #696.
func TestServerShellFor_KeepsTheRecordWire(t *testing.T) {
	state := t.TempDir()
	d := newStateDriver(t, state)
	t.Cleanup(func() { _ = d.Shutdown() })
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})

	rec := d.store.load(sess.ID)
	if rec == nil {
		t.Fatal("the create left no record to read back")
	}
	if rec.Wire != wire1RecordName {
		t.Errorf("a 1.x session recorded wire %q, want %q", rec.Wire, wire1RecordName)
	}
	if srv := d.serverShellFor(rec); srv == nil || srv.wire != wire1 {
		t.Fatalf("the shell for a 1.x record speaks %v, want wire1", srv)
	}

	// The same record read back on the 2.x line: the shell (and so every
	// exchange with it) must be the 2.x one.
	rec.Wire = wire2RecordName
	srv := d.serverShellFor(rec)
	if srv == nil {
		t.Fatal("the shell for a 2.x record could not be rebuilt")
	}
	if srv.wire != wire2 {
		t.Errorf("the shell for a 2.x record speaks %v, want wire2", srv.wire)
	}
	if got := usernameForWire(srv.wire, d.username); got != wire2Username {
		t.Errorf("a 2.x shell authenticates as %q, want %q", got, wire2Username)
	}
}

// muster #696 rework: the relaunch hook is for the 2.x line only. A 1.x relaunch
// has no 2.x rules to re-apply, so neither wire2 hook may run for it — otherwise
// the day #697 fills the relaunch hook, every 1.19.x relaunch would call it. The
// stand-in runtime is the 1.x line, so this runs ungated.
func TestRelaunch_OneXDoesNotCallTheWire2Hooks(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	state := t.TempDir()
	d1 := newStateDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Prompt: "one"})
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	startCalls, relaunchCalls := 0, 0
	restoreStart, restoreRelaunch := wire2StartHook, wire2RelaunchHook
	// Return nil, so the absence of a call is what the assertions test, not a
	// failure the hook happened to cause.
	wire2StartHook = func(context.Context, *Driver, *server) error {
		startCalls++
		return nil
	}
	wire2RelaunchHook = func(context.Context, *Driver, *server, *sessionRecord) error {
		relaunchCalls++
		return nil
	}
	t.Cleanup(func() { wire2StartHook, wire2RelaunchHook = restoreStart, restoreRelaunch })

	// The restart resumes and relaunches the 1.x session; the hooks must not run.
	d2 := newStateDriver(t, state)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok || got.State.Status != fleet.StatusIdle {
		t.Fatalf("the 1.x session was not relaunched, so the hooks were never given the chance: %+v (listed %v)", got.State, ok)
	}
	if startCalls != 0 || relaunchCalls != 0 {
		t.Fatalf("a wire2 hook ran on a 1.x relaunch: start %d, relaunch %d", startCalls, relaunchCalls)
	}
}
