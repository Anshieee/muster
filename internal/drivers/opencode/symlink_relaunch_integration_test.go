//go:build unix

package opencode

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #704 finding 1 (rework 3), the 1.x line: a session created through a
// symbolic link keeps the directory its process is really in. The 1.x runtime
// reports that directory (the kernel's getcwd of its process) and this driver has
// always trusted it, so a link repointed between the create and the relaunch
// cannot move the session. Its sibling on the 2.x line stores the runtime's
// directory in a new record field instead, keeping the caller's path for answers
// (wire2_symlink_integration_test.go).
//
// "Process folder" is what this asserts: the record's cwd and the directory a
// read reports, after a relaunch past a repointed link. The sandbox grant is the
// same value (spec().Cwd, planned from the record's own directory) and is pinned
// ungated by TestServerShellFor_PlansTheRuntimeDirectoryNotARepointedLink, so a
// host that offers no sandbox mechanism still gets the grant proof.
//
// The 1.x stand-in cannot stand in here: it echoes the directory it was asked
// for, so a removed link reads the same whether or not the fix is in. This drives
// the real 1.19.6 binary's Create and restart relaunch — the end-to-end path the
// finding asks for on the 1.x line. It is opt-in and skips cleanly:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V1_BIN=<path>     a 1.19.x binary
func TestIntegration_A1xRelaunchThroughARepointedLinkKeepsTheProcessFolder(t *testing.T) {
	bin := requireV1Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	base := t.TempDir()
	a := filepath.Join(base, "a")
	if err := os.MkdirAll(a, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(a, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	realA := realPath(t, a)

	// Adoption is OFF on both services, so the restart RELAUNCHES the session from
	// its record rather than picking up the engine the first service left running.
	state := t.TempDir()
	d := newStateDriver(t, state, WithBinary(bin), WithProviders([]string{builtinProvider}), WithAdoption(false))
	sess, err := d.Create(ctx, testReq, "repoint1x", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(link), Name: "repointed link 1x",
	})
	if err != nil {
		t.Fatalf("a 1.x create through a symlinked working directory was refused: %v", err)
	}
	known, ok := d.wasSeen(sess.ID)
	if !ok {
		t.Fatalf("the driver does not know session %s after its create", sess.ID)
	}
	// The 1.x runtime reports the real directory behind the link and this driver
	// keeps it, so the record's cwd is the folder the process is really in.
	if got := string(known.cwd); got != realA {
		t.Errorf("the driver recorded directory %q, want the runtime's own %q (the caller's link is %q)", got, realA, link)
	}
	if rec := parkedRecordOf(t, state, sess.ID); rec.Cwd != realA {
		t.Errorf("the stored record's cwd = %q, want the runtime's own directory %q", rec.Cwd, realA)
	}

	// The link is repointed at a folder the session never used.
	b := filepath.Join(base, "b")
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatal(err)
	}
	realB := realPath(t, b)
	if realB == realA {
		t.Fatal("the repointed link resolves to the same folder; the test would prove nothing")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Fatalf("repointing the link: %v", err)
	}
	if err := d.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// The service starts again over the same state and relaunches the session from
	// its record. The record holds the runtime's own directory (Cwd), so the
	// relaunched process comes back in the folder the create really used, not the
	// repointed target.
	d2 := newStateDriver(t, state, WithBinary(bin), WithProviders([]string{builtinProvider}), WithAdoption(false))
	defer func() { _ = d2.Shutdown() }()
	known2, ok := d2.wasSeen(sess.ID)
	if !ok {
		t.Fatal("the session is not known after the restart")
	}
	if got := d2.phaseOf(known2.srv); got != phaseRunning {
		t.Errorf("phase after the restart = %d, want running: the session was not relaunched in the folder the create used %q (the link now resolves to %q)%s", got, realA, realB, whyNotRunning(known2))
	}
	if known2.srv == nil {
		t.Fatal("the relaunched session has no server, so it did not come back")
	}
	if got := string(known2.cwd); got != realA {
		t.Errorf("the relaunched process's directory = %q, want the folder the create used %q (the link now resolves to %q)", got, realA, realB)
	}
	if rec := parkedRecordOf(t, state, sess.ID); rec.Cwd != realA {
		t.Errorf("after the relaunch the record's cwd = %q, want %q (not the repointed target %q)", rec.Cwd, realA, realB)
	}
	// A read still reports the folder the create used, and closing by id shows
	// nothing downstream was left keyed on the link.
	if _, err := d2.State(ctx, testReq, sess.SessionRef); err != nil {
		t.Fatalf("State after the relaunch: %v", err)
	}
	if got, ok := listed(t, d2)[sess.ID]; !ok {
		t.Fatal("the session is not listed after the relaunch")
	} else if string(got.Cwd) != realA {
		t.Errorf("the answered Cwd after the relaunch = %q, want the runtime's own directory %q", got.Cwd, realA)
	}
	if _, err := d2.Close(ctx, testReq, sess.SessionRef); err != nil {
		t.Fatalf("closing the session relaunched through the link: %v", err)
	}
}
