//go:build linux

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/sessionslice/slicetest"
)

// muster #706, against this host's own user systemd manager
// (FLEET_SLICE_INTEGRATION=1): the doctor row's facts, read as `service install`
// reads them, under an environment with no PATH, HOME or runtime directory.
func TestRealSlice_DoctorReadsTheSliceFileUnderTheUnitsEnvironment(t *testing.T) {
	name := slicetest.Real(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	t.Cleanup(func() {
		reload := exec.Command(systemctl, "--user", "daemon-reload")
		reload.Env = []string{"XDG_RUNTIME_DIR=" + runtimeDir}
		_ = os.Remove(path)
		_ = reload.Run()
	})
	if err := os.WriteFile(path, []byte(renderSliceUnit("200%", "")), 0o644); err != nil {
		t.Fatal(err)
	}
	// Empty, which for these is what absent is to every reader: the unit's
	// environment has none of them.
	for _, k := range []string{"PATH", "HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		t.Setenv(k, "")
	}
	getenv := func(k string) string {
		if k == sessionslice.EnvName {
			return name
		}
		return ""
	}
	f := readSliceFacts(context.Background(), getenv, true)
	if f.Probe != nil || !f.UnitFile || f.FileQuota != "200%" {
		t.Fatalf("facts = %+v, want a placed probe and the file's quota", f)
	}
	if row := judgeSessionSlice(f, "200%", ""); row.Status != statusPass && !f.ServiceCapped {
		t.Errorf("row = %+v, want a pass", row)
	}
}
