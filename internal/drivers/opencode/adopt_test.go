//go:build unix

package opencode

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #576: an engine survives a service restart and the next start adopts it.

// adoptDriver is newStateDriver with adoption on and a log to read.
func adoptDriver(t *testing.T, state string, extra ...Option) (*Driver, *parkLog) {
	t.Helper()
	sink := &parkLog{}
	d := newStateDriver(t, state, append([]Option{WithAdoption(true), WithLogf(sink.logf)}, extra...)...)
	return d, sink
}

// leakGuard kills a process group the test left running, whatever happens.
func leakGuard(t *testing.T, pid int) {
	t.Helper()
	t.Cleanup(func() { killGroupOf(pid) })
}

// noFileHolds fails when any file under dir holds secret.
func noFileHolds(t *testing.T, dir, secret string) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if raw, _ := os.ReadFile(p); strings.Contains(string(raw), secret) {
				t.Errorf("%s holds the server credential", p)
			}
		}
		return nil
	})
}

func TestAdopt_ACleanRestartLeavesTheEngineRunningAndTheNextStartAdoptsIt(t *testing.T) {
	state := t.TempDir()
	d1, _ := adoptDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "keeper"})
	before := inside(t, d1, sess.ID)
	k1, _ := d1.wasSeen(sess.ID)
	secret := k1.srv.password
	leakGuard(t, before.Pid)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if !alive(before.Pid) {
		t.Fatal("the engine was stopped by a clean stop of the service")
	}
	if _, err := os.Stat(before.vars()["XDG_DATA_HOME"]); err != nil {
		t.Fatalf("the session's directory did not survive the stop: %v", err)
	}

	d2, log := adoptDriver(t, state)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok {
		t.Fatal("the session is not listed after the restart")
	}
	if got.State.Status != fleet.StatusIdle || got.Name != "keeper" {
		t.Errorf("listed as %+v (%s); want the same session, idle", got.State.Status, got.State.Evidence)
	}
	if after := inside(t, d2, sess.ID); after.Pid != before.Pid {
		t.Errorf("pid %d after the restart, %d before: the engine was started again instead of adopted", after.Pid, before.Pid)
	}
	if k2, _ := d2.wasSeen(sess.ID); k2.srv == nil || k2.srv.password != secret {
		t.Error("the adopted server does not carry the credential the engine was started with")
	}
	if !log.has("adopted the runtime of session "+sess.ID) || log.has(secret) {
		t.Errorf("log %v: want one adoption line and never the credential", log.lines)
	}
	noFileHolds(t, state, secret)
	if _, err := d2.Send(context.Background(), testReq, got.SessionRef, "hello", driver.SendOptions{Submit: true}); err != nil {
		t.Errorf("Send to an adopted session: %v", err)
	}

	// Closing the adopted session stops the engine it adopted.
	if _, err := d2.Close(context.Background(), testReq, got.SessionRef); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitGone(t, "the adopted engine after the session was closed", before.Pid)
	settleRemovals(t, state)
}

func TestAdopt_AnAdoptedEngineThatEndsReadsAsGone(t *testing.T) {
	old := adoptPoll
	adoptPoll = 20 * time.Millisecond
	t.Cleanup(func() { adoptPoll = old })
	state := t.TempDir()
	d1, _ := adoptDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{})
	pid := inside(t, d1, sess.ID).Pid
	leakGuard(t, pid)
	_ = d1.Shutdown()
	d2, _ := adoptDriver(t, state)
	t.Cleanup(func() { _ = d2.Shutdown() })
	k, _ := d2.wasSeen(sess.ID)
	if k.srv == nil || k.srv.proc == nil || k.srv.proc.adopted == nil {
		t.Fatal("the session was not adopted")
	}
	killGroupOf(pid)
	select {
	case <-k.srv.proc.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the adopted process's end was not noticed")
	}
	if got := k.srv.proc.exitSummary(); !strings.Contains(got, "not observable") {
		t.Errorf("exit summary %q; want it to say the status cannot be observed", got)
	}
}

func TestAdopt_ARunningEngineIsRelaunchedWhenItCannotBeAdopted(t *testing.T) {
	cases := []struct {
		name   string
		reader func(real func(int, string, string) (serverProc, string, string, error)) func(int, string, string) (serverProc, string, string, error)
		why    string
		// reaped: the old engine is stopped by the start
	}{
		{"another user's process", func(func(int, string, string) (serverProc, string, string, error)) func(int, string, string) (serverProc, string, string, error) {
			return func(int, string, string) (serverProc, string, string, error) {
				return serverProc{}, "", "", errOtherUser
			}
		}, "another user"},
		{"environment unreadable", func(func(int, string, string) (serverProc, string, string, error)) func(int, string, string) (serverProc, string, string, error) {
			return func(int, string, string) (serverProc, string, string, error) {
				return serverProc{}, "", "", errEnvUnreadable
			}
		}, "environment cannot be read"},
		{"no credential in the environment", func(func(int, string, string) (serverProc, string, string, error)) func(int, string, string) (serverProc, string, string, error) {
			return func(int, string, string) (serverProc, string, string, error) {
				return serverProc{}, "", "", errNoCredential
			}
		}, "no server credential"},
		{"credential refused", func(real func(int, string, string) (serverProc, string, string, error)) func(int, string, string) (serverProc, string, string, error) {
			return func(pid int, root, bin string) (serverProc, string, string, error) {
				p, u, _, err := real(pid, root, bin)
				return p, u, strings.Repeat("0", 64), err
			}
		}, "refused the credential"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state := t.TempDir()
			d1, _ := adoptDriver(t, state)
			sess := mustCreate(t, d1, "k1", fleet.SessionSpec{})
			oldPid := inside(t, d1, sess.ID).Pid
			k1, _ := d1.wasSeen(sess.ID)
			secret := k1.srv.password
			leakGuard(t, oldPid)
			_ = d1.Shutdown()

			d2, log := adoptDriver(t, state, func(d *Driver) { d.engineReader = c.reader(readEngine) })
			t.Cleanup(func() { _ = d2.Shutdown() })
			waitGone(t, "the engine that was not adopted", oldPid)
			got := listed(t, d2)[sess.ID]
			if got.State.Status != fleet.StatusIdle {
				t.Errorf("status %q (%s); want the session relaunched and idle", got.State.Status, got.State.Evidence)
			}
			if after := inside(t, d2, sess.ID).Pid; after == oldPid {
				t.Error("the session is on the engine that was refused")
			}
			if !log.has("is not adopted") || !log.has(c.why) {
				t.Errorf("log %v; want the refusal and its reason (%q)", log.lines, c.why)
			}
			if log.has(secret) || log.has(strings.Repeat("0", 64)) {
				t.Errorf("log %v holds a credential", log.lines)
			}
			noFileHolds(t, state, secret)
		})
	}
}

func TestAdopt_AServerNoRecordNamesIsStillStopped(t *testing.T) {
	state := t.TempDir()
	d1, _ := adoptDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{})
	pid := inside(t, d1, sess.ID).Pid
	leakGuard(t, pid)
	_ = d1.Shutdown()
	// The record now names another process: the running server is nobody's.
	rec := d1.store.load(sess.ID)
	rec.Pid = os.Getpid()
	if err := d1.store.write(rec); err != nil {
		t.Fatal(err)
	}
	d2, log := adoptDriver(t, state)
	t.Cleanup(func() { _ = d2.Shutdown() })
	waitGone(t, "the server no record names", pid)
	if !alive(os.Getpid()) {
		t.Fatal("the record's pid was a process of its own and was signalled")
	}
	if log.has("adopted the runtime") {
		t.Errorf("log %v: a server the record does not name was adopted", log.lines)
	}
	if got := listed(t, d2)[sess.ID].State.Status; got != fleet.StatusIdle {
		t.Errorf("status %q; want the session relaunched", got)
	}
}

func TestAdopt_ACrashedEngineIsRelaunchedWithoutNoise(t *testing.T) {
	state := t.TempDir()
	d1, _ := adoptDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{})
	pid := inside(t, d1, sess.ID).Pid
	_ = d1.Shutdown()
	killGroupOf(pid)
	waitGone(t, "the engine", pid)
	d2, log := adoptDriver(t, state)
	t.Cleanup(func() { _ = d2.Shutdown() })
	if log.has("is not adopted") {
		t.Errorf("log %v: an engine that is simply gone is not a refusal", log.lines)
	}
	if got := listed(t, d2)[sess.ID].State.Status; got != fleet.StatusIdle {
		t.Errorf("status %q; want the session relaunched", got)
	}
}

func TestAdopt_ASessionCreatedWithCallerEnvironmentIsAdopted(t *testing.T) {
	state := t.TempDir()
	d1, _ := adoptDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Env: map[string]string{"MODEL_KEY": "sekrit-value-0123"}})
	pid := inside(t, d1, sess.ID).Pid
	leakGuard(t, pid)
	_ = d1.Shutdown()
	d2, _ := adoptDriver(t, state)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got := listed(t, d2)[sess.ID]
	if got.State.Status != fleet.StatusIdle {
		t.Fatalf("status %q (%s); want the running engine adopted, not listed as needing re-creation", got.State.Status, got.State.Evidence)
	}
	if after := inside(t, d2, sess.ID); after.Pid != pid || after.vars()["MODEL_KEY"] != "sekrit-value-0123" {
		t.Errorf("pid %d, MODEL_KEY %q; want the same engine with its environment", after.Pid, after.vars()["MODEL_KEY"])
	}
}

// The restart is paced by the one pace a relaunch has: a wait after each runtime taken,
// and the slots bound how many are taken at once.
func TestAdopt_AdoptionIsPacedLikeARelaunch(t *testing.T) {
	state := t.TempDir()
	d1, _ := adoptDriver(t, state)
	pids := map[string]int{}
	for _, k := range []string{"p1", "p2", "p3"} {
		s := mustCreate(t, d1, k, fleet.SessionSpec{Name: k})
		pids[s.ID] = inside(t, d1, s.ID).Pid
		leakGuard(t, pids[s.ID])
	}
	_ = d1.Shutdown()

	var mu sync.Mutex
	var waits []time.Duration
	d2, _ := adoptDriver(t, state, WithResumePacing(1, 3*time.Second), func(d *Driver) {
		d.resumeSleep = func(_ context.Context, gap time.Duration) {
			mu.Lock()
			waits = append(waits, gap)
			mu.Unlock()
		}
	})
	t.Cleanup(func() { _ = d2.Shutdown() })
	mu.Lock()
	if len(waits) != 3 {
		t.Errorf("waited %d times (%v); want once after each of the 3 engines taken", len(waits), waits)
	}
	mu.Unlock()
	for id, pid := range pids {
		if after := inside(t, d2, id).Pid; after != pid {
			t.Errorf("session %s: pid %d, want the adopted %d", id, after, pid)
		}
	}
}

// A shutdown without adoption stops the engine, as before.
func TestAdopt_WithoutAdoptionAShutdownStillStopsTheEngine(t *testing.T) {
	state := t.TempDir()
	d1 := newStateDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{})
	pid := inside(t, d1, sess.ID).Pid
	leakGuard(t, pid)
	_ = d1.Shutdown()
	waitGone(t, "the engine", pid)
}

func TestAdopt_ReadEngineRefusesWhatIsNotAServer(t *testing.T) {
	if _, _, _, err := readEngine(os.Getpid(), t.TempDir(), ""); !errors.Is(err, errNotAServer) {
		t.Errorf("readEngine of the test process: %v; want errNotAServer", err)
	}
	if _, _, _, err := readEngine(1<<22+7, t.TempDir(), ""); !errors.Is(err, errNotAServer) {
		t.Errorf("readEngine of no process: %v; want errNotAServer", err)
	}
}

// The start-up sweep of processes a session left behind (muster #405) looks at every
// scoped directory, the engine's own process included; the directories of the engines
// the start leaves for adoption are not swept.
func TestAdopt_TheStraySweepLeavesAnAdoptableEngineAlone(t *testing.T) {
	state := t.TempDir()
	d1, _ := adoptDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{})
	pid := inside(t, d1, sess.ID).Pid
	leakGuard(t, pid)
	_ = d1.Shutdown()
	d2, log := adoptDriver(t, state, withStraySweep())
	t.Cleanup(func() { _ = d2.Shutdown() })
	if !alive(pid) {
		t.Fatalf("the engine was stopped by the start-up sweeps; log %v", log.lines)
	}
	if after := inside(t, d2, sess.ID).Pid; after != pid {
		t.Errorf("pid %d, want the adopted %d", after, pid)
	}
}
