package opencode

import (
	"os"
	"path/filepath"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #704 finding 4, rework 3: a record keeps the caller's path (Cwd) for
// answers and telemetry, and the directory the runtime itself reported
// (RuntimeDir) for the relaunch's own questions and for the sandbox plan. A
// symbolic link repointed between the create and the relaunch must not move the
// session or widen what it may write. A record from before the field existed has
// no RuntimeDir and reads as the caller's path, exactly as before.

// ---- the field's meaning, without a driver ---------------------------------

func TestRecordRuntimeDir_IsTheRuntimeDirectoryWhenKeptElseTheCallersPath(t *testing.T) {
	cases := []struct {
		name string
		rec  sessionRecord
		want fleet.AbsolutePath
	}{
		{"no runtime directory", sessionRecord{Cwd: "/caller/link"}, "/caller/link"},
		{"a runtime directory kept beside the caller's path",
			sessionRecord{Cwd: "/caller/link", RuntimeDir: "/real/a"}, "/real/a"},
		{"both empty", sessionRecord{}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.rec.runtimeDir(); got != c.want {
				t.Errorf("runtimeDir() = %q, want %q", got, c.want)
			}
			// spec() is the create's request as the record kept it: the runtime's
			// directory is what a start runs in and plans the sandbox for.
			if got := c.rec.spec().Cwd; got != c.want {
				t.Errorf("spec().Cwd = %q, want %q", got, c.want)
			}
		})
	}
}

// The record's own Cwd (what answers and telemetry read) is never the runtime's
// directory, however the spec reads it.
func TestRecordRuntimeDir_DoesNotRewriteTheCallersPath(t *testing.T) {
	rec := &sessionRecord{ID: "ses_1", Cwd: "/caller/link", RuntimeDir: "/real/a"}
	_ = rec.spec()
	if rec.Cwd != "/caller/link" {
		t.Fatalf("spec() rewrote the record's Cwd to %q; the caller's path must stand", rec.Cwd)
	}
}

// ---- the shell plans the runtime's directory, not a repointed link ----------

// muster #704 finding 4, rework 3: serverShellFor (the record's shell, used by a
// state read, an adoption probe and a revive) plans the sandbox from the
// runtime's own directory. A link repointed after the create must not move the
// grant into the new target. This is the adoption path without a running engine,
// so it runs ungated.
func TestServerShellFor_PlansTheRuntimeDirectoryNotARepointedLink(t *testing.T) {
	d := newStateDriver(t, t.TempDir())
	t.Cleanup(func() { _ = d.Shutdown() })

	base := t.TempDir()
	a := filepath.Join(base, "a")
	b := filepath.Join(base, "b")
	for _, dir := range []string{a, b} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(a, link); err != nil {
		t.Skipf("this host cannot make a symbolic link: %v", err)
	}
	realA, realB := realPath(t, a), realPath(t, b)

	// A real session, so its scoped directory and environment file exist; the
	// sandbox is set on the record after, so a host that cannot enforce one here
	// still plans (the plan is made either way, what the host refuses is separate).
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(link)})
	rec := d.store.load(sess.ID)
	if rec == nil {
		t.Fatal("the create left no record")
	}
	rec.Cwd = link
	rec.RuntimeDir = realA
	rec.Sandbox = &fleet.SandboxSpec{}
	rec.Wire = wire2RecordName

	// The link is repointed between the create and the relaunch.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Skipf("this host cannot repoint a symbolic link: %v", err)
	}

	srv := d.serverShellFor(rec)
	if srv == nil {
		t.Fatal("the record's shell could not be rebuilt")
	}
	if srv.sandbox == nil {
		t.Fatal("the shell carries no sandbox plan")
	}
	got := pathsOf(srv.sandbox)
	if !hasPath(got, realA) {
		t.Errorf("the shell's grant %v does not cover the runtime's own directory %q", got, realA)
	}
	if hasPath(got, realB) {
		t.Errorf("the shell's grant %v followed the repointed link into %q", got, realB)
	}

	// A record from before the field existed reads as the caller's path: the plan
	// follows the link as it always did.
	old := d.store.load(sess.ID)
	old.Sandbox = &fleet.SandboxSpec{}
	old.Wire = wire2RecordName
	// (old.RuntimeDir is empty, as an older record's would be.)
	oldSrv := d.serverShellFor(old)
	if oldSrv == nil || oldSrv.sandbox == nil {
		t.Fatal("the shell for an older record could not be rebuilt")
	}
	if got := pathsOf(oldSrv.sandbox); !hasPath(got, realB) {
		t.Errorf("an older record's grant %v does not read the caller's path, which now resolves to %q", got, realB)
	}
}

// muster #704 finding 1, rework 3: the sandbox grant a relaunch plans is the
// record's spec().Cwd — the runtime's own directory. A link repointed after the
// create must move neither the process nor what it may write. This is the grant
// on the relaunch path, ungated: a plan is made with or without a host mechanism
// to enforce it (sandbox.go), so the check is deterministic and needs no engine.
// The 2.x record keeps the runtime's directory beside the caller's path; a 1.x
// record holds it in Cwd. Before the fix both planned the repointed link.
func TestRelaunchSandboxGrant_UsesTheRuntimeDirectoryNotARepointedLink(t *testing.T) {
	d := newStateDriver(t, t.TempDir())
	t.Cleanup(func() { _ = d.Shutdown() })

	base := t.TempDir()
	a := filepath.Join(base, "a")
	b := filepath.Join(base, "b")
	for _, dir := range []string{a, b} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(a, link); err != nil {
		t.Skipf("this host cannot make a symbolic link: %v", err)
	}
	realA, realB := realPath(t, a), realPath(t, b)

	// Repoint the link between the create and the relaunch.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Skipf("this host cannot repoint a symbolic link: %v", err)
	}

	for _, c := range []struct {
		name string
		rec  *sessionRecord
	}{
		{"the runtime's directory in RuntimeDir (2.x)", &sessionRecord{Cwd: link, RuntimeDir: realA, Sandbox: &fleet.SandboxSpec{}, Wire: wire2RecordName}},
		{"the runtime's directory in Cwd (1.x)", &sessionRecord{Cwd: realA, Sandbox: &fleet.SandboxSpec{}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			plan, err := d.planSandbox(c.rec.spec(), t.TempDir())
			if err != nil {
				t.Fatalf("planning the relaunch's sandbox: %v", err)
			}
			if plan.cwd != realA {
				t.Errorf("the grant's working directory = %q, want the runtime's own %q (not the repointed link's %q)", plan.cwd, realA, realB)
			}
			got := pathsOf(plan.state())
			if !hasPath(got, realA) {
				t.Errorf("the grant %v does not cover the runtime's own directory %q", got, realA)
			}
			if hasPath(got, realB) {
				t.Errorf("the grant %v followed the repointed link into %q", got, realB)
			}
		})
	}
}

// The pure-function part of spec()'s Cwd, called out so a change to runtimeDir()
// alone is caught without a driver.
func TestSpec_CwdIsTheRuntimeDirectory(t *testing.T) {
	rec := &sessionRecord{Version: recordVersion, Cwd: "/caller/link", RuntimeDir: "/real/a", Wire: wire2RecordName}
	got := rec.spec()
	if want := fleet.AbsolutePath("/real/a"); got.Cwd != want {
		t.Errorf("spec().Cwd = %q, want the runtime's directory %q", got.Cwd, want)
	}
	if got.Cwd == fleet.AbsolutePath(rec.Cwd) {
		t.Errorf("spec().Cwd = the caller's link %q, want the runtime's directory", rec.Cwd)
	}
}
