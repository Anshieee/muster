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

// muster #696: the 2.x line is a version the driver now knows how to run, but
// the SERVICE keeps refusing it (the supported range is unchanged). These prove
// the test seam (allowWire2) turns off only that refusal, and only for a 2.x
// version — never for a build below the floor — and that the wire is read from
// the version the same way. The stand-in runtime (fakeopencode_test.go) reports
// whatever FAKE_OPENCODE_VERSION says, so no real binary is needed.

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

func TestRequireSupportedRuntime_Refuses2xUnlessTheSeam(t *testing.T) {
	d := newVersionDriver(t, "2.6.6")

	err := d.requireSupportedRuntime(context.Background())
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("a 2.x runtime was not refused without the seam: %v", err)
	}

	d.allowWire2 = true
	if err := d.requireSupportedRuntime(context.Background()); err != nil {
		t.Fatalf("the seam did not let the 2.x runtime through: %v", err)
	}
}

func TestRequireSupportedRuntime_KeepsTheRangeAndTheFloor(t *testing.T) {
	// A supported 1.x runtime starts with no seam at all.
	if err := newVersionDriver(t, "1.19.6").requireSupportedRuntime(context.Background()); err != nil {
		t.Fatalf("a supported 1.x runtime was refused: %v", err)
	}
	// The seam turns off the 2.x refusal only: a build below the floor is still
	// genuinely unsupported and stays refused.
	d := newVersionDriver(t, "1.10.0")
	d.allowWire2 = true
	err := d.requireSupportedRuntime(context.Background())
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("the seam let a below-the-floor runtime through: %v", err)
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
