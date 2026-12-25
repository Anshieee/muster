package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #755: a session's directories belong to the command it was started
// with, not to the name it has now.

// sessionCreatedAt is when every session these tests start was made: the fixed
// clock the environment begins on.
const sessionCreatedAt = 1785760000

// start creates spec and puts the session it started on the multiplexer f, with
// the command it was started with. It returns that command.
func (e *cleanupEnv) start(f *fakeMux, key, pane string, spec fleet.SessionSpec) string {
	e.t.Helper()
	var argv []string
	e.mu.Lock()
	before := e.mux
	e.mu.Unlock()
	e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
		if slices.Contains(args, "new-session") {
			argv = args
		}
		if before != nil {
			return before(ctx, args)
		}
		return nil, nil, false
	})
	s, err := e.d.Create(context.Background(), testCaller, key, spec)
	e.setMux(before)
	if err != nil || s.ID != spec.Name {
		e.t.Fatalf("create %q = %q, %v", spec.Name, s.ID, err)
	}
	cmd := strings.Join(argv, " ")
	f.addSession(fakeSession{name: s.ID, paneID: pane, cwd: e.cwd, pid: 900, created: sessionCreatedAt,
		title: "2_1_220", startCmd: cmd}, idleFixtureFor("gamma"))
	return cmd
}

func startedRequest() fleet.Request {
	started := time.Unix(sessionCreatedAt, 0)
	req := testCaller
	req.Expect.StartedAt = &started
	return req
}

func refOf(name string) fleet.SessionRef {
	return fleet.SessionRef{Machine: "testbox", ID: name, Name: name}
}

func (e *cleanupEnv) rename(from, to string) {
	e.t.Helper()
	if _, err := e.d.Rename(context.Background(), startedRequest(), refOf(from), to); err != nil {
		e.t.Fatalf("rename %q to %q: %v", from, to, err)
	}
}

func (e *cleanupEnv) close(name string) {
	e.t.Helper()
	if _, err := e.d.Close(context.Background(), startedRequest(), refOf(name)); err != nil {
		e.t.Fatalf("close %q: %v", name, err)
	}
}

// restarted is a new service over the same state and multiplexer.
func (e *cleanupEnv) restarted() *Driver {
	return New("testbox", withExec(e.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now }),
		WithLoginShell(testShell), WithState(e.d.store), WithSandbox(SandboxOptions{Home: e.home}),
		WithRecordRoot(filepath.Join(e.cfg, agentProjectsDir)), WithStatusLineRelay("/opt/muster/muster", true))
}

// named is the directories a start command names, under every root.
func (e *cleanupEnv) named(cmd string) []string {
	e.t.Helper()
	var m dirMentions
	m.add(cmd)
	if len(m.all) != 1 {
		e.t.Fatalf("the start command names %v, want one id:\n%s", m.all, cmd)
	}
	var dirs []string
	for _, root := range e.d.dirRoots() {
		dirs = append(dirs, filepath.Join(root, m.all[0]))
	}
	return dirs
}

func assertDirs(t *testing.T, dirs []string, kept bool, why string) {
	t.Helper()
	for _, dir := range dirs {
		_, err := os.Stat(dir)
		if kept && err != nil {
			t.Errorf("%s: %s is gone: %v", why, dir, err)
		}
		if !kept && !os.IsNotExist(err) {
			t.Errorf("%s: %s is still there (%v)", why, dir, err)
		}
	}
}

// ageAll puts every session directory past the sweep's grace period.
func (e *cleanupEnv) ageAll() {
	e.t.Helper()
	e.mu.Lock()
	old := e.now.Add(-time.Hour)
	e.mu.Unlock()
	for _, root := range e.d.dirRoots() {
		entries, err := os.ReadDir(root)
		if err != nil {
			e.t.Fatal(err)
		}
		for _, entry := range entries {
			if err := os.Chtimes(filepath.Join(root, entry.Name()), old, old); err != nil {
				e.t.Fatal(err)
			}
		}
	}
}

// orphan makes a directory no session is started with.
func (e *cleanupEnv) orphan() []string {
	e.t.Helper()
	dir := filepath.Join(e.root, nameDirID("nobody"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	return []string{dir}
}

func TestARenamedSessionKeepsItsDirectoriesAndIsListedWithItsSandbox(t *testing.T) {
	e := newCleanupEnv(t)
	e.start(e.f, "k1", "%10", e.spec("gamma"))
	before := e.files("gamma")
	listed := sandboxOf(t, e.d, "gamma")
	if len(before) == 0 || listed == nil {
		t.Fatalf("setup: %d files, sandbox %+v", len(before), listed)
	}

	e.rename("gamma", "delta")
	e.ageAll()
	e.list()

	if got := e.files("gamma"); !reflect.DeepEqual(got, before) {
		t.Errorf("the renamed session's files changed:\nbefore %v\nafter  %v", before, got)
	}
	if got := sandboxOf(t, e.d, "delta"); !reflect.DeepEqual(got, listed) {
		t.Errorf("after the rename it is listed with %+v, was %+v", got, listed)
	}
	d2 := e.restarted()
	if got := sandboxOf(t, d2, "delta"); !reflect.DeepEqual(got, listed) {
		t.Errorf("after a restart it is listed with %+v, was %+v", got, listed)
	}
	assertDirs(t, e.dirs("gamma"), true, "after a restart")
}

func TestACreateUnderARenamedSessionsOldNameLeavesItsDirectoriesAlone(t *testing.T) {
	e := newCleanupEnv(t)
	first := e.start(e.f, "k1", "%10", e.spec("gamma"))
	before := e.files("gamma")
	e.rename("gamma", "delta")

	second := e.spec("gamma")
	second.Sandbox = &fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed}
	cmd := e.start(e.f, "k2", "%11", second)

	if got := e.files("gamma"); !reflect.DeepEqual(got, before) {
		t.Errorf("the renamed session's files changed:\nbefore %v\nafter  %v", before, got)
	}
	if a, b := e.named(first), e.named(cmd); slices.Equal(a, b) {
		t.Errorf("both sessions are started with %v", a)
	}
	e.ageAll()
	e.list()
	for name, network := range map[string]fleet.SandboxNetwork{"delta": fleet.SandboxNetworkOpen, "gamma": fleet.SandboxNetworkClosed} {
		if st := sandboxOf(t, e.d, name); st == nil || st.Network != network {
			t.Errorf("%q is listed with %+v, want its own sandbox with %s network", name, st, network)
		}
	}
	assertDirs(t, e.named(first), true, "the renamed session")
	assertDirs(t, e.named(cmd), true, "the new session")
}

// muster #717 clears what is left under a name; a renamed session's files are
// not left over, also for a create that keeps none of its own.
func TestAPlainCreateUnderARenamedSessionsOldNameLeavesItsDirectoriesAlone(t *testing.T) {
	e := newCleanupEnv(t)
	e.start(e.f, "k1", "%10", e.spec("gamma"))
	before := e.files("gamma")
	e.rename("gamma", "delta")

	off := false
	e.start(e.f, "k2", "%11", fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: "gamma", StatusLinePlanLimits: &off,
	})

	if got := e.files("gamma"); !reflect.DeepEqual(got, before) {
		t.Errorf("the renamed session's files changed:\nbefore %v\nafter  %v", before, got)
	}
	if st := sandboxOf(t, e.d, "gamma"); st != nil {
		t.Errorf("an unsandboxed session is listed with %+v", st)
	}
	if sandboxOf(t, e.d, "delta") == nil {
		t.Error("the renamed session is listed as not confined")
	}
}

func TestACreateThatRunsInsideACloseKeepsItsOwnDirectories(t *testing.T) {
	e := newCleanupEnv(t)
	first := e.start(e.f, "k1", "%10", e.spec("gamma"))
	var second string
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "kill-session" {
			return nil, nil, false
		}
		// The session is gone and its name free before the close is done.
		endWithoutClose(e.f, "gamma")
		e.setMux(nil)
		second = e.start(e.f, "k2", "%11", e.spec("gamma"))
		return nil, nil, true
	})
	e.close("gamma")
	if second == "" {
		t.Fatal("setup: the second create did not run")
	}
	assertDirs(t, e.named(second), true, "the session created while the close ran")
	assertDirs(t, e.named(first), false, "the closed session")
}

func TestClosingARenamedSessionRemovesItsDirectories(t *testing.T) {
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.rename("gamma", "delta")
	e.close("delta")
	assertDirs(t, e.named(cmd), false, "after Close")
}

func TestACloseThatCannotReadTheStartCommandsLeavesTheDirectoriesToTheSweep(t *testing.T) {
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.f.startReadErr = errors.New("server exited unexpectedly")
	e.close("gamma")
	endWithoutClose(e.f, "gamma")
	assertDirs(t, e.named(cmd), true, "after a close that read nothing")

	e.f.startReadErr = nil
	e.ageAll()
	e.list()
	assertDirs(t, e.named(cmd), false, "after the next sweep")
}

// Unknown is not "no": without every start command, nothing is removed.
func TestASweepThatCannotReadEveryStartCommandRemovesNothing(t *testing.T) {
	cases := map[string]func(e *cleanupEnv){
		"the read fails": func(e *cleanupEnv) { e.f.startReadErr = errors.New("server exited unexpectedly") },
		"a listed session is missing from the read": func(e *cleanupEnv) {
			e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
				if args[0] != "list-panes" || !strings.Contains(args[len(args)-1], "#{pane_start_command}") {
					return nil, nil, false
				}
				out, err := e.f.exec(ctx, "tmux", args...)
				var kept []string
				for _, row := range strings.SplitAfter(string(out), testNonce+"R\n") {
					if !strings.HasPrefix(row, "delta"+testNonce) {
						kept = append(kept, row)
					}
				}
				return []byte(strings.Join(kept, "")), err, true
			})
		},
	}
	for name, breakRead := range cases {
		t.Run(name, func(t *testing.T) {
			e := newCleanupEnv(t)
			cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
			e.rename("gamma", "delta")
			orphan := e.orphan()
			e.ageAll()
			breakRead(e)
			e.list()
			assertDirs(t, e.named(cmd), true, "the renamed session")
			assertDirs(t, orphan, true, "a directory nobody may own")

			e.f.startReadErr = nil
			e.setMux(nil)
			e.list()
			assertDirs(t, e.named(cmd), true, "the renamed session")
			assertDirs(t, orphan, false, "an orphan, once the commands are read")
		})
	}
}

// A session on the default server of a driver that has its own (muster #545).
func TestASweepReadsTheStartCommandsOfBothServers(t *testing.T) {
	def, _ := defWithMemory(t, "x")
	e := &cleanupEnv{sandboxEnv: newSandboxEnv(t, WithStatusLineRelay("/opt/muster/muster", true), liveDeadline(), WithServer("muster-x")), def: def}
	named := &fakeMux{captures: map[string]string{}}
	var defaultReadErr error
	serve := func(ctx context.Context, args []string) ([]byte, error, bool) {
		if args[0] == "-L" {
			out, err := named.exec(ctx, "tmux", args[2:]...)
			return out, err, true
		}
		if defaultReadErr != nil && args[0] == "list-panes" && strings.Contains(args[len(args)-1], "#{pane_start_command}") {
			return nil, defaultReadErr, true
		}
		return nil, nil, false
	}
	e.setMux(serve)
	// Started on the default server, as one made before the service had its own.
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.list()
	e.rename("gamma", "delta")
	orphan := e.orphan()
	e.ageAll()

	d2 := New("testbox", withExec(e.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now }),
		WithState(e.d.store), WithSandbox(SandboxOptions{Home: e.home}), WithServer("muster-x"),
		WithStatusLineRelay("/opt/muster/muster", true))
	defaultReadErr = errors.New("server exited unexpectedly")
	sweepListed(t, d2)
	assertDirs(t, e.named(cmd), true, "the default server could not be read")
	assertDirs(t, orphan, true, "the default server could not be read")

	defaultReadErr = nil
	e.advance(sandboxSweepEvery + time.Second)
	sweepListed(t, d2)
	assertDirs(t, e.named(cmd), true, "a renamed session on the default server")
	assertDirs(t, orphan, false, "an orphan, once both servers are read")
}

// The directories are written before the session exists, so no start command
// names them yet.
func TestAListingWhileASessionStartsLeavesItsDirectories(t *testing.T) {
	e := newCleanupEnv(t)
	ran := false
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "new-session" {
			return nil, nil, false
		}
		ran = true
		e.ageAll()
		e.list()
		return nil, nil, false
	})
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	if !ran {
		t.Fatal("setup: no listing ran during the start")
	}
	assertDirs(t, e.named(cmd), true, "a session that was starting")
}

// muster #838 left this: a hand-made session under an ended session's name kept
// what that one left, for as long as it lived.
func TestAHandMadeSessionDoesNotKeepAnEndedSessionsDirectories(t *testing.T) {
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	endWithoutClose(e.f, "gamma")
	e.f.addSession(fakeSession{name: "gamma", paneID: "%11", cwd: e.cwd, pid: 901, created: sessionCreatedAt,
		title: "2_1_220", startCmd: "-zsh"}, idleFixtureFor("gamma"))
	e.ageAll()
	e.list()
	assertDirs(t, e.named(cmd), false, "an ended session's leftovers")
}

func TestARenamedRelayedSessionsConversationStillRecordsTheOptIn(t *testing.T) {
	e := newCleanupEnv(t)
	on := true
	e.start(e.f, "k1", "%10", fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: "gamma", StatusLinePlanLimits: &on,
	})
	writeRecord(t, filepath.Join(e.cfg, agentProjectsDir), e.cwd, "conv-renamed", "gamma", time.Unix(sessionCreatedAt+1, 0))
	e.rename("gamma", "delta")
	if _, err := e.d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	if !e.d.statusLineOptInFor("conv-renamed") {
		t.Error("a renamed session started with the relay was not remembered")
	}
}

func TestDirMentions(t *testing.T) {
	a, b := nameDirID("a"), nameDirID("b")
	for name, c := range map[string]struct {
		command                string
		all, confined, relayed []string
	}{
		"a sandbox": {
			command: "/usr/bin/env TMPDIR=/s/sandbox/" + a + "/work/tmp sandbox-exec -f /s/sandbox/" + a + "/profile.sb agent",
			all:     []string{a}, confined: []string{a},
		},
		"a quoted path with a space": {
			command: `"env" "TMPDIR=/two words/sandbox/` + a + `/work/tmp" agent`,
			all:     []string{a}, confined: []string{a},
		},
		"the Linux launcher": {
			command: "/usr/bin/env TMPDIR=/s/sandbox/" + a + "/work/tmp muster sandbox-launch /s/sandbox/" + a + "/policy.json -- agent",
			all:     []string{a}, confined: []string{a},
		},
		"a definition as the last argument": {
			command: "agent --plugin-dir /s/agentspec/" + a,
			all:     []string{a},
		},
		"a relay is not a sandbox": {
			command: "agent --settings /s/statusline/" + b + "/settings.json --plugin-dir /s/agentspec/" + a + `"`,
			all:     []string{b, a}, relayed: []string{b},
		},
		"not an id": {
			command: "agent --x /s/" + a + "0 /s/s-short /s/s-" + strings.Repeat("z", dirIDDigits) + " " + a,
		},
	} {
		var m dirMentions
		m.add(c.command)
		if !slices.Equal(m.all, c.all) || !slices.Equal(m.confined, c.confined) || !slices.Equal(m.relayed, c.relayed) {
			t.Errorf("%s: %+v, want all %v confined %v relayed %v", name, m, c.all, c.confined, c.relayed)
		}
	}
}
