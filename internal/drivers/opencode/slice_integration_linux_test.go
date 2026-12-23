//go:build linux

package opencode

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/sessionslice/slicetest"
)

// muster #706, against this host's own user systemd manager
// (FLEET_SLICE_INTEGRATION=1). The runtime is the stand-in this test binary is;
// the scopes, the slice and the kernel's memory kills are real.

// shIn runs a command as a tool of the session would be run: by the runtime.
func shIn(t *testing.T, srv *server, command string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"cmd": command})
	req, _ := http.NewRequest(http.MethodPost, srv.baseURL+"/__test/sh", bytes.NewReader(body))
	req.SetBasicAuth(srv.username, srv.password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("running a tool in the session: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Out string `json:"out"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Out
}

// zeros is an endless run of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// scopeOf is the unit name of the scope pid runs in.
func scopeOf(t *testing.T, pid int) string {
	t.Helper()
	group := slicetest.GroupOf(t, strconv.Itoa(pid))
	return group[strings.LastIndexByte(group, '/')+1:]
}

func limitScope(t *testing.T, scope, max string) {
	t.Helper()
	out, err := exec.Command("systemctl", "--user", "set-property", "--runtime", scope, "MemoryMax="+max, "MemorySwapMax=0").CombinedOutput()
	if err != nil {
		t.Fatalf("limiting %s: %v: %s", scope, err, out)
	}
}

func TestRealSlice_TheRuntimeAndWhatItStartsAreInTheSliceAndARestartAdoptsIt(t *testing.T) {
	name := slicetest.Real(t)
	launcher := sessionslice.New(name, sessionslice.WithLogf(t.Logf))
	state := t.TempDir()
	d1, _ := adoptDriver(t, state, WithSessionSlice(launcher))
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "placed"})
	known, _ := d1.wasSeen(sess.ID)
	pid := known.srv.proc.pid()
	leakGuard(t, pid)

	in := "/" + name + "/"
	own := slicetest.GroupOf(t, "self")
	t.Logf("this process: %s", own)
	group := slicetest.GroupOf(t, strconv.Itoa(pid))
	t.Logf("the runtime:  %s", group)
	if !strings.Contains(group, in) {
		t.Fatalf("the runtime is not in the slice")
	}
	// A CPU-heavy process a tool starts later, as a build is.
	heavy := shIn(t, known.srv, `sh -c 'while :; do :; done' >/dev/null 2>&1 & p=$!; sleep 0.3; cat /proc/$p/cgroup; kill $p`)
	t.Logf("its busy child: %s", slicetest.Group(heavy))
	if !strings.Contains(slicetest.Group(heavy), in) {
		t.Fatalf("a process the session started is not in the slice: %q", heavy)
	}

	_ = d1.Shutdown()
	d2, _ := adoptDriver(t, state, WithSessionSlice(launcher))
	t.Cleanup(func() { _ = d2.Shutdown() })
	again, ok := d2.wasSeen(sess.ID)
	if !ok || again.srv == nil || again.srv.proc.pid() != pid {
		t.Fatalf("after the restart the runtime %d was not adopted", pid)
	}
	if got := slicetest.GroupOf(t, strconv.Itoa(pid)); got != group {
		t.Fatalf("the adopted runtime moved: %s", got)
	}
	t.Logf("adopted pid %d, still in the slice", pid)
	if _, err := d2.Close(t.Context(), testReq, sess.SessionRef); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitGone(t, "the runtime", pid)
}

func TestRealSlice_AnOOMKillOfTheRuntimeIsAStopForMemory(t *testing.T) {
	name := slicetest.Real(t)
	state := t.TempDir()
	sink := &parkLog{}
	d := newStateDriver(t, state, WithLogf(sink.logf), WithSessionSlice(sessionslice.New(name)))
	t.Cleanup(func() { _ = d.Shutdown() })
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "victim"})
	known, _ := d.wasSeen(sess.ID)
	srv := known.srv

	limitScope(t, scopeOf(t, srv.proc.pid()), "200M")
	// The runtime itself has to be what grows: a limit lowered under what it
	// already holds kills nothing until it next allocates. It reads this whole
	// body into memory.
	go func() {
		req, _ := http.NewRequest(http.MethodPost, srv.baseURL+"/__test/log", io.LimitReader(zeros{}, 600<<20))
		req.SetBasicAuth(srv.username, srv.password)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	waitPhase(t, d, srv, phaseParked)
	st := parkState(t, d, sess.SessionRef)
	t.Logf("evidence: %s", st.Evidence)
	if !strings.Contains(st.Evidence, "killed the session's runtime process for memory") {
		t.Fatalf("an OOM kill inside a scope read as something else: %q", st.Evidence)
	}
	if rec := parkedRecordOf(t, state, sess.ID); rec.Parked == nil || rec.Parked.Cause != causeOOMKill {
		t.Fatalf("record Parked = %+v, want oom-kill", rec.Parked)
	}
}

func TestRealSlice_AnOOMKillOfAToolLeavesTheRuntimeUp(t *testing.T) {
	name := slicetest.Real(t)
	d := newStateDriver(t, t.TempDir(), WithSessionSlice(sessionslice.New(name)))
	t.Cleanup(func() { _ = d.Shutdown() })
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "survivor"})
	known, _ := d.wasSeen(sess.ID)
	srv := known.srv
	pid := srv.proc.pid()

	limitScope(t, scopeOf(t, pid), "200M")
	// tail keeps what it has read until a newline comes, which /dev/zero never
	// sends.
	out := shIn(t, srv, `head -c 600000000 /dev/zero | tail; echo "tool status $?"`)
	t.Logf("the tool: %s", strings.TrimSpace(out))
	dir, _ := oomCountDir(pid)
	n, ok := readOOMKills(dir)
	t.Logf("oom_kill in %s: %d (%v)", dir, n, ok)
	if !ok || n == 0 {
		t.Fatalf("the kernel killed nothing, so this measured nothing")
	}
	time.Sleep(time.Second) // the scope's policy has had its chance to act
	if srv.proc.exited() || d.phaseOf(srv) != phaseRunning {
		t.Fatalf("one tool's OOM kill ended the runtime (phase %d)", d.phaseOf(srv))
	}
	if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); err != nil {
		t.Fatal("the runtime is gone")
	}
}
