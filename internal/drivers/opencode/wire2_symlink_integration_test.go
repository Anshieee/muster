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

// muster #704 finding 4: a create whose working directory is reached through a
// symbolic link succeeds on the admitted 2.x binary. Before the fix the driver
// asked the served process about the link, which the process resolves to the real
// directory behind it (the kernel's getcwd) — so the runtime treated the link as a
// DIFFERENT project, resolved none of the session's configuration, and the proof
// refused the create with "agent(s) … do not carry this start's readiness marker"
// (muster #697, the #575 ruling). This drives the driver's own Create against the
// REAL 2.6.6 binary, so it fails again if the directory is ever named unresolved.
//
// The seam test (wire2_create_test.go, TestWire2Create_DirectoryScopedReadsUse)
// pins the same resolution without a binary; this one is the end-to-end proof that
// the real runtime accepts it. It is opt-in and skips cleanly:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     the admitted 2.x binary (2.6.6)
func TestV2Wire_AReal2xCreateSucceedsThroughASymlinkedWorkingDirectory(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}

	d, _ := newIsolatedDriver(t, WithBinary(bin), WithProviders([]string{builtinProvider}))
	sess, err := d.Create(ctx, testReq, "symlinked-cwd", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(link), Name: "symlinked cwd",
	})
	if err != nil {
		t.Fatalf("a create through a symlinked working directory was refused: %v", err)
	}
	if sess.ID == "" {
		t.Fatal("the create returned no session id")
	}
	// What the runtime recorded for the session is the REAL directory behind the
	// link — that is the value every later directory-scoped read (park, subscribe,
	// resume) filters on and asks with. Before the fix the create was refused
	// outright; had it been let through on the link, this is the record that would
	// have named the wrong project.
	known, ok := d.wasSeen(sess.ID)
	if !ok {
		t.Fatalf("the driver does not know session %s after its create", sess.ID)
	}
	if got := string(known.cwd); got != resolved {
		t.Errorf("the runtime recorded directory %q, want the real directory %q", got, resolved)
	}
	// The caller is answered in its own terms: the path it gave, the link.
	if got := string(sess.Cwd); got != link {
		t.Errorf("the answered Cwd = %q, want the path as given %q", got, link)
	}

	// A second pass: the session now exists and is read and closed by id, the way
	// a caller would, to show nothing downstream was left keyed on the link.
	if _, err := d.Close(ctx, testReq, sess.SessionRef); err != nil {
		t.Fatalf("closing the session created through the link: %v", err)
	}
}
