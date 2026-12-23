//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #704 finding 4: a create AND a relaunch whose working directory is
// reached through a symbolic link succeed on the admitted 2.x binary. Before the
// fix the driver asked the served process about the link, which the process
// resolves to the real directory behind it (the kernel's getcwd) — so the runtime
// treated the link as a DIFFERENT project, resolved none of the session's
// configuration, and the proof refused the create with "agent(s) … do not carry
// this start's readiness marker" (muster #697, the #575 ruling). The same form is
// used for the relaunch's own directory-scoped questions, so a session that
// created through a link must also come back through one.
//
// The driver's own record and answers keep the path the CALLER gave, the link:
// only the 2.x questions sent on the wire are resolved. This drives the driver's
// real Create and its restart relaunch against the REAL 2.6.6 binary, so it fails
// again if the directory is ever named unresolved on the wire, or if the runtime's
// own directory form ever leaks into the record or an answer.
//
// The seam test (wire2_create_test.go, TestWire2Create_DirectoryScopedReadsUse and
// the symlink case) pins the same resolution without a binary; this one is the
// end-to-end proof that the real runtime accepts it. It is opt-in and skips
// cleanly:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     the admitted 2.x binary (2.6.6)
func TestV2Wire_AReal2xCreateAndRelaunchThroughASymlinkedWorkingDirectory(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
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

	// Adoption is OFF on both services, so the restart RELAUNCHES the session from
	// its record rather than picking up the engine the first service left running.
	// A relaunch is the path that asks the 2.x questions again (the agent-list proof
	// and the operator's tool-server check), which is what must work through a link.
	state := t.TempDir()
	d := newStateDriver(t, state, WithBinary(bin), WithProviders([]string{builtinProvider}), WithAdoption(false))
	sess, err := d.Create(ctx, testReq, "symlinked-cwd", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(link), Name: "symlinked cwd",
	})
	if err != nil {
		t.Fatalf("a create through a symlinked working directory was refused: %v", err)
	}
	if sess.ID == "" {
		t.Fatal("the create returned no session id")
	}
	// The caller is answered in its own terms: the path it gave, the link.
	if got := string(sess.Cwd); got != link {
		t.Errorf("the answered Cwd = %q, want the path as given %q", got, link)
	}
	known, ok := d.wasSeen(sess.ID)
	if !ok {
		t.Fatalf("the driver does not know session %s after its create", sess.ID)
	}
	// This service keeps the path the caller gave, never the runtime's real
	// directory: the resolved form travels only on the 2.x wire.
	if got := string(known.cwd); got != link {
		t.Errorf("the driver recorded directory %q, want the path as given %q (the runtime's real directory is %q)", got, link, resolved)
	}
	if rec := parkedRecordOf(t, state, sess.ID); rec.Cwd != link {
		t.Errorf("the stored record's cwd = %q, want the path as given %q", rec.Cwd, link)
	}
	if err := d.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// The service starts again over the same state. It relaunches the session from
	// its record; the record holds the link, so every 2.x directory-scoped question
	// the relaunch makes is resolved to the real directory behind it — the
	// agent-list proof, and the operator's tool servers. Before the fix the relaunch
	// asked with the link, could not prove the rules, and stopped the session (or
	// found no agents to read).
	//
	// The relaunch carries an operator tool server (the same `__mcp` self-reexec
	// TestV2Wire_ToolServerCheckHoldsThroughTheSeam uses), so the relaunch's tool-server
	// question is exercised too: asked with the link, the real 2.x runtime resolves a
	// different project and reports the server not listed, which refuses the relaunch.
	// The server is configured only on the restarting service, so this pins finding 4's
	// working-directory resolution at relaunch without racing the create's own check.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "mcp-report.json")
	defs, err := ParseOperatorToolServers(json.RawMessage(fmt.Sprintf(
		`{"probesrv":{"type":"local","command":[%q,"__mcp",%q],"timeout":10000}}`, exe, report)))
	if err != nil {
		t.Fatalf("parsing the operator tool server: %v", err)
	}
	d2 := newStateDriver(t, state, WithBinary(bin), WithProviders([]string{builtinProvider}), WithAdoption(false), WithOperatorToolServers(defs))
	defer func() { _ = d2.Shutdown() }()
	known2, ok := d2.wasSeen(sess.ID)
	if !ok {
		t.Fatal("the session is not known after the restart")
	}
	if got := d2.phaseOf(known2.srv); got != phaseRunning {
		t.Errorf("phase after the restart = %d, want running: the session was not relaunched through the linked folder", got)
	}
	// The relaunch really carried the tool server, so the line above did not pass
	// vacuously.
	if known2.srv == nil {
		t.Fatal("the relaunched session has no server, so it did not come back")
	}
	if len(known2.srv.toolServers) == 0 {
		t.Errorf("the relaunched session carries no tool server, so its check would pass vacuously")
	}
	// A read confirms the relaunched session and still answers the path as given.
	if _, err := d2.State(ctx, testReq, sess.SessionRef); err != nil {
		t.Fatalf("State after the relaunch: %v", err)
	}
	got, ok := listed(t, d2)[sess.ID]
	if !ok {
		t.Fatal("the session is not listed after the relaunch")
	}
	if string(got.Cwd) != link {
		t.Errorf("the answered Cwd after the relaunch = %q, want the path as given %q", got.Cwd, link)
	}
	// The session now exists and is closed by id, the way a caller would, to show
	// nothing downstream was left keyed on the link.
	if _, err := d2.Close(ctx, testReq, sess.SessionRef); err != nil {
		t.Fatalf("closing the session relaunched through the link: %v", err)
	}
}
