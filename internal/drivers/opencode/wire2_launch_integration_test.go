//go:build unix

package opencode

import (
	"context"
	"errors"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #696: the LAUNCH path against a REAL 2.x server — the 2.x argv, the
// `/api/info` readiness wait, the `opencode` user name, and the configuration
// window the start must clear before anything is created on it. The driver's own
// rig (wire2_rig_integration_test.go) reads a session back through the seam; this
// one drives the start itself (startSessionServer).
//
// A full `Create` is deliberately NOT exercised: a 2.x create also reads the
// model catalog (`GET /config/providers`), which the plan on #575 places in a
// separate part (#696 is the start/gate/adopt/read-back part). The start is the
// part #696 changes, so the start is what this drives.
//
// It is opt-in and skips cleanly, exactly as the probe does:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
func TestWire2Launch_StartsAReal2xServerAndClearsItsConfigWindow(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	d, err := New(ctx, "test-machine",
		WithBinary(bin), WithSessionRoot(t.TempDir()),
		WithProviders([]string{builtinProvider}),
		withoutStraySweep(), withoutCatalogRefresh(), withStatusTTL(0, 0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })
	// The seam the service never sets: without it this start is refused (the
	// test below proves that against the same real binary).
	d.allowWire2 = true

	spec := fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir()), Name: "wire2 launch"}
	srv, err := d.startSessionServer(ctx, spec)
	if err != nil {
		t.Fatalf("startSessionServer against a real 2.x server: %v", err)
	}

	if srv.wire != wire2 {
		t.Errorf("server wire = %v, want wire2", srv.wire)
	}
	// 2.x authenticates as `opencode`, always, whatever it was started with
	// (docs/adr/575 §2); the driver must present the same name it started under.
	if srv.username != wire2Username {
		t.Errorf("server user = %q, want %q", srv.username, wire2Username)
	}
	if srv.wireToken == "" {
		t.Fatal("the launch recorded no readiness marker for the 2.x start")
	}
	// startSessionServer returned only because afterStart waited for the marker
	// (waitWire2ConfigLoaded), so the window is already cleared. Ask the runtime
	// the same fact a second time, by hand, so a green here is not just the
	// launch's own claim: the marker rule this start wrote must be present in
	// what the server reports its agents hold.
	if err := waitWire2ConfigLoaded(ctx, srv, srv.wireToken, srv.proc.done); err != nil {
		t.Fatalf("the launch returned but the marker it wrote is not in what the runtime reports: %v", err)
	}
}

// The other half of the gate, against the real artifact: without the seam, the
// very binary the test above starts is refused — the service keeps refusing 2.x
// (muster #696), and the seam is what parts the two.
func TestWire2Launch_TheServiceStillRefusesTheReal2xBinary(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	d, err := New(ctx, "test-machine",
		WithBinary(bin), WithSessionRoot(t.TempDir()),
		withoutStraySweep(), withoutCatalogRefresh(), withStatusTTL(0, 0))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })

	err = d.requireSupportedRuntime(ctx)
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("a real 2.x runtime was not refused by the service: %v", err)
	}
}
