//go:build unix

package opencode

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// reapStale stops a server the PREVIOUS service left running, so a relaunch
// does not put two processes on one session database. A recorded pid is only
// acted on when the process answering to it is demonstrably the same server —
// the recorded binary serving the recorded port — because a pid alone may now
// belong to anything. Returns whether it stopped one.
func reapStale(r *sessionRecord) bool {
	if r.Pid <= 1 || r.Port == 0 {
		return false
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(r.Pid), "-o", "command=").Output()
	if err != nil {
		return false
	}
	cmdline := string(out)
	if !strings.Contains(cmdline, " serve ") || !strings.Contains(cmdline, "--port "+strconv.Itoa(r.Port)) {
		return false
	}
	if r.Bin != "" && !strings.Contains(cmdline, r.Bin) {
		return false
	}
	stopGroups([]int{r.Pid})
	return true
}

// stopGroups stops the process group led by each pid: all of them are asked to
// end at once and given one shared grace period, then every group is killed —
// also one whose leader already exited, because a tool the session ran can
// outlive the server it ran under (muster #280). Killing a group that has no
// member left is not an error: a group id is not reused while it has members, so
// the signal reaches our group or nothing.
//
// After the kill it waits for the groups to leave the process table, up to
// killGrace, and reports only the pids still there. A killed process leaves the
// table when its parent reaps it, and a process whose parent is already gone
// (a re-parented engine) is reaped by the system, which takes a moment: an
// immediate look called a dead process alive — the false leak muster #704's
// rework 3 measured on macOS, where 19 engines that had in fact stopped were
// reported still running. What is still there after the grace is reported, never
// waited for, the same rule stopStrays follows.
func stopGroups(pids []int) (survivors []int) {
	for _, pid := range pids {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
	waitGroupGone(pids, termGrace)
	for _, pid := range pids {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	return waitGroupGone(pids, killGrace)
}

// termGrace is how long stopGroups gives a process group to end after the polite
// signal, and killGrace how long after the kill it waits for the groups to leave
// the process table. killGrace is longer than the wait stopStrays gives a stray:
// here the process may be someone's child, reaped by the system rather than by us.
const termGrace = 3 * time.Second

// killGrace bounds the wait after SIGKILL. It leaves early: a group that is
// already gone is not waited for at all.
const killGrace = 2 * time.Second

// stopPoll is how often a stopGroups wait looks at the process table again.
const stopPoll = 50 * time.Millisecond

// stillRunning reports whether pid is still in the process table — it answers
// signal 0. It is a variable so waitGroupGone can be tested without a process.
var stillRunning = func(pid int) bool { return syscall.Kill(pid, 0) == nil }

// waitGroupGone reads the process table until none of pids is still running or
// grace has passed, and returns the pids still there at the last read. An empty
// answer ends the wait at once.
func waitGroupGone(pids []int, grace time.Duration) (survivors []int) {
	deadline := time.Now().Add(grace)
	for {
		var left []int
		for _, pid := range pids {
			if stillRunning(pid) {
				left = append(left, pid)
			}
		}
		if len(left) == 0 || !time.Now().Before(deadline) {
			return left
		}
		time.Sleep(stopPoll)
	}
}

// scanServers finds the opencode servers running under root: the processes
// that are the leader of their own process group, run `serve --port N
// --hostname 127.0.0.1`, and carry a TMPDIR inside a scoped directory directly
// under root (orphans.go says why that is the identity). uninspected counts
// processes of the state directory's owner that run the same command but could
// not be read — gone unreadable since the command was read — which a caller must
// not mistake for "none". A process owned by another user is skipped, not
// counted: it cannot hold a scoped directory under our state root, so it is not
// a server of root and not a reason to hold back the removal of one (muster
// #678).
//
// Where the platform has no way to read another process's environment the answer
// is ErrScanUnsupported, not an empty list.
func scanServers(root string) (found []serverProc, uninspected int, err error) {
	switch runtime.GOOS {
	case "darwin":
		return scanWithPS(root)
	case "linux":
		return scanProc(root)
	}
	return nil, 0, ErrScanUnsupported
}

// ownerUIDOfRoot is the uid that owns the state directory — the user whose
// sessions this is. Processes of any other uid are not servers of root, whatever
// their command line. It is a variable so a test can stand in another owner
// without a second account. When the directory does not exist yet (a first start)
// the current user is the owner it will have. Any other stat error is returned;
// in particular the state directory is mode 0700, so a doctor run by another user
// gets "permission denied", not "does not exist" — falling back to the caller's
// own uid there would skip every server of the real owner and turn a warning into
// a silent pass (muster #678). The error carries no path: a doctor row names none.
var ownerUIDOfRoot = func(root string) (int, error) {
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return os.Getuid(), nil
		}
		return 0, fmt.Errorf("the state directory's owner could not be read: %w", statCause(err))
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), nil
	}
	return os.Getuid(), nil
}

// statCause drops the path a *os.PathError carries, keeping the underlying reason
// so a row can say why without naming a directory.
func statCause(err error) error {
	if cause := errors.Unwrap(err); cause != nil {
		return cause
	}
	return err
}

// inspectServer reads one process again and reports it when it is a server of
// root, so the identity is checked a second time right before a signal.
func inspectServer(pid int, root string) (serverProc, bool) {
	switch runtime.GOOS {
	case "darwin":
		p, ok, _ := inspectWithPS(pid, 0, root)
		return p, ok
	case "linux":
		return inspectProc(pid, root)
	}
	return serverProc{}, false
}

// ---- macOS: ps -E ---------------------------------------------------------

// scanWithPS lists the machine's processes without their environment first —
// that listing is cheap and holds no secrets — and reads the environment of the
// few that run a server's command line, one `ps -E` each.
func scanWithPS(root string) ([]serverProc, int, error) {
	owner, err := ownerUIDOfRoot(root)
	if err != nil {
		return nil, 0, err
	}
	out, err := exec.Command("ps", "-axww", "-o", "pid=,pgid=,uid=,command=").Output()
	if err != nil {
		return nil, 0, err
	}
	var found []serverProc
	uninspected := 0
	for _, line := range strings.Split(string(out), "\n") {
		pid, pgid, uid, cmd, ok := splitPSLine(line)
		if !ok {
			continue
		}
		if _, isServe := servePort(cmd); !isServe {
			continue
		}
		if uid != owner {
			continue
		}
		p, ok, hidden := inspectWithPS(pid, pgid, root)
		switch {
		case ok:
			found = append(found, p)
		case hidden:
			uninspected++
		}
	}
	return found, uninspected, nil
}

// inspectWithPS reads pid's command line and environment with `ps -E` and
// returns it when it is a server of root leading its own group. pgid 0 asks ps
// for the group too. hidden is set when ps printed no environment at all: macOS
// does not show the environment of a protected process, and a server whose
// environment cannot be read is not one the caller may call "none".
func inspectWithPS(pid, pgid int, root string) (p serverProc, ok, hidden bool) {
	if pgid == 0 {
		out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "pgid=").Output()
		if err != nil {
			return serverProc{}, false, false
		}
		pgid, err = strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			return serverProc{}, false, false
		}
	}
	if pgid != pid {
		return serverProc{}, false, false
	}
	out, err := exec.Command("ps", "-ww", "-E", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		return serverProc{}, false, false
	}
	line := strings.TrimSpace(string(out))
	p, ok = serverFromLine(line, pid, pgid, root)
	return p, ok, !ok && envHidden(line)
}

// envHidden reports whether a `ps -E` line carries no environment: every server
// this driver starts has PATH and HOME, so a line with neither was printed
// without one.
func envHidden(line string) bool {
	return !strings.Contains(line, " PATH=") && !strings.Contains(line, " HOME=")
}

// splitPSLine splits one line of `ps -o pid=,pgid=,uid=,command=`.
func splitPSLine(line string) (pid, pgid, uid int, cmd string, ok bool) {
	rest := strings.TrimLeft(line, " \t")
	var nums [3]int
	for i := range nums {
		field, after, found := strings.Cut(rest, " ")
		if !found {
			return 0, 0, 0, "", false
		}
		n, err := strconv.Atoi(field)
		if err != nil {
			return 0, 0, 0, "", false
		}
		nums[i] = n
		rest = strings.TrimLeft(after, " ")
	}
	if rest == "" {
		return 0, 0, 0, "", false
	}
	return nums[0], nums[1], nums[2], rest, true
}

// ---- Linux: /proc -----------------------------------------------------------

func scanProc(root string) ([]serverProc, int, error) {
	owner, err := ownerUIDOfRoot(root)
	if err != nil {
		return nil, 0, err
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, 0, err
	}
	var found []serverProc
	uninspected := 0
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		cmd, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		if _, isServe := servePort(nulToSpace(cmd)); !isServe {
			continue
		}
		if info, err := os.Stat(filepath.Join("/proc", e.Name())); err != nil {
			continue
		} else if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != owner {
			continue
		}
		if p, ok := inspectProc(pid, root); ok {
			found = append(found, p)
		} else if _, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ")); err != nil && !os.IsNotExist(err) {
			uninspected++
		}
	}
	return found, uninspected, nil
}

func inspectProc(pid int, root string) (serverProc, bool) {
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return serverProc{}, false
	}
	// "pid (comm) state ppid pgrp ...": comm may hold spaces and parentheses, so the
	// fields are counted from the LAST closing parenthesis.
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return serverProc{}, false
	}
	fields := strings.Fields(string(stat[i+1:]))
	if len(fields) < 3 {
		return serverProc{}, false
	}
	pgid, err := strconv.Atoi(fields[2])
	if err != nil || pgid != pid {
		return serverProc{}, false
	}
	cmd, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil {
		return serverProc{}, false
	}
	env, err := os.ReadFile(filepath.Join(dir, "environ"))
	if err != nil {
		return serverProc{}, false
	}
	return serverFromLine(nulToSpace(cmd)+" "+nulToSpace(env), pid, pgid, root)
}

// nulToSpace turns the NUL separators of /proc's files into the spaces `ps`
// prints, so one matcher reads both.
func nulToSpace(b []byte) string { return string(bytes.ReplaceAll(b, []byte{0}, []byte{' '})) }

// serverFromLine builds the result from a command line followed by the
// environment. Only the port and the scoped directory's name leave it.
func serverFromLine(line string, pid, pgid int, root string) (serverProc, bool) {
	port, ok := servePort(line)
	if !ok {
		return serverProc{}, false
	}
	dir, ok := scopedDirIn(line, root)
	if !ok {
		return serverProc{}, false
	}
	return serverProc{pid: pid, pgid: pgid, port: port, dir: dir}, true
}

// ---- processes that left their group (muster #405) -------------------------

// strayGrace bounds each of the two waits in stopStrays: after the polite signal,
// and after the kill. A process in uninterruptible sleep outlives a SIGKILL by a
// few seconds (measured on the headless browsers this was written for), so the
// wait is a bound and what is still there after it is reported, never waited for.
const strayGrace = 2 * time.Second

// strayPoll is how often the process table is read again while waiting.
const strayPoll = 100 * time.Millisecond

// stopStrays stops every process, in any process group, that belongs to a scoped
// directory under root (strays.go says what that means); only, when non-empty,
// narrows it to the directory of that name. The processes are asked to end, given
// one grace period, and the ones still matching are killed. A process is signalled
// by its own pid and never by its group: the group of a stray can hold a process
// that is not one.
//
// A process is looked at again right before each signal, so a pid reused since the
// scan is not signalled; the service's own process and its ancestors are never
// signalled, whatever they carry (a service started from inside a session's tool
// shell would otherwise stop itself). Whether a process is gone is read from the
// process table again, not from signal 0, which a zombie still answers.
//
// err is the first scan's: ErrScanUnsupported where the platform cannot list
// processes with their command lines and environments. left holds what was still
// matching at the end.
func stopStrays(root, only string) (stopped, left []strayProc, err error) {
	return stopStraysSkipping(root, only, nil)
}

// stopStraysSkipping is stopStrays leaving alone every process of the scoped
// directories named in skip: the directories of engines the start-up adopts instead of
// stopping (muster #576), whose own processes belong to a session that is still going.
func stopStraysSkipping(root, only string, skip map[string]bool) (stopped, left []strayProc, err error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return nil, nil, ErrScanUnsupported
	}
	notSkipped := func(procs []strayProc) []strayProc {
		if len(skip) == 0 {
			return procs
		}
		var out []strayProc
		for _, p := range procs {
			if !skip[p.dir] {
				out = append(out, p)
			}
		}
		return out
	}
	found, err := scanStrays(root, only)
	found = notSkipped(found)
	if err != nil {
		return nil, nil, err
	}
	if len(found) == 0 {
		return nil, nil, nil
	}
	protected := selfAndAncestors()
	scan := func() ([]strayProc, error) {
		all, err := scanStrays(root, only)
		return withoutPids(notSkipped(all), protected), err
	}
	remaining := withoutPids(found, protected)
	seen := map[int]strayProc{}
	for _, step := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if len(remaining) == 0 {
			break
		}
		for _, p := range remaining {
			seen[p.pid] = p
			// Looked at again right before the signal.
			if again, ok := inspectStray(p.pid, root, only); ok && again.dir == p.dir {
				_ = syscall.Kill(p.pid, step)
			}
		}
		remaining = waitStraysGone(scan, remaining)
	}
	still := map[int]bool{}
	for _, p := range remaining {
		still[p.pid] = true
	}
	for _, p := range seen {
		if !still[p.pid] {
			stopped = append(stopped, p)
		}
	}
	sortStrays(stopped)
	sortStrays(remaining)
	return stopped, remaining, nil
}

// waitStraysGone reads the process table until nothing matches or strayGrace has
// passed, and returns what still matched at the last read. A read that fails
// leaves the answer as it was: it is not evidence that anything stopped.
func waitStraysGone(scan func() ([]strayProc, error), prev []strayProc) []strayProc {
	deadline := time.Now().Add(strayGrace)
	for {
		time.Sleep(strayPoll)
		now, err := scan()
		if err != nil {
			return prev
		}
		if len(now) == 0 || !time.Now().Before(deadline) {
			return now
		}
		prev = now
	}
}

func withoutPids(procs []strayProc, skip map[int]bool) []strayProc {
	var out []strayProc
	for _, p := range procs {
		if !skip[p.pid] {
			out = append(out, p)
		}
	}
	return out
}

func sortStrays(procs []strayProc) {
	sort.Slice(procs, func(i, j int) bool { return procs[i].pid < procs[j].pid })
}

// selfAndAncestors returns this process's pid and those of its parents, up to the
// first one that cannot be read.
func selfAndAncestors() map[int]bool {
	m := map[int]bool{}
	for pid := os.Getpid(); pid > 1 && !m[pid] && len(m) < 64; pid = parentOf(pid) {
		m[pid] = true
	}
	return m
}

func parentOf(pid int) int {
	out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	ppid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0
	}
	return ppid
}

// scanStrays lists the processes of the service user that belong to a scoped
// directory under root, whatever process group they are in.
func scanStrays(root, only string) ([]strayProc, error) {
	switch runtime.GOOS {
	case "darwin":
		return scanStraysPS(root, only)
	case "linux":
		return scanStraysProc(root, only)
	}
	return nil, ErrScanUnsupported
}

// inspectStray reads one process again and reports it when it still belongs to a
// scoped directory under root.
func inspectStray(pid int, root, only string) (strayProc, bool) {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("ps", "-ww", "-E", "-p", strconv.Itoa(pid), "-o", "pid=,ppid=,uid=,command=").Output()
		if err != nil {
			return strayProc{}, false
		}
		return strayFromPSLine(strings.TrimSpace(string(out)), newStrayMatcher(root), only)
	case "linux":
		return inspectStrayProc(newStrayMatcher(root), pid, only)
	}
	return strayProc{}, false
}

// scanStraysPS reads the whole process table once, with each process's
// environment after its command line: one `ps` is what keeps the scan cheap enough
// to run on every close. Only the service user's own processes are looked at (ps
// shows no one else's environment), and a line is matched in memory and dropped.
// A protected system binary prints no environment, which here only means the
// environment fact cannot be used for it.
func scanStraysPS(root, only string) ([]strayProc, error) {
	out, err := exec.Command("ps", "-axwwE", "-o", "pid=,ppid=,uid=,command=").Output()
	if err != nil {
		return nil, err
	}
	m := newStrayMatcher(root)
	var found []strayProc
	for _, line := range strings.Split(string(out), "\n") {
		if p, ok := strayFromPSLine(line, m, only); ok {
			found = append(found, p)
		}
	}
	return found, nil
}

// strayFromPSLine matches one line of `ps -o pid=,ppid=,uid=,command=` (the
// second number is the parent, not the group).
func strayFromPSLine(line string, m *strayMatcher, only string) (strayProc, bool) {
	pid, _, uid, cmd, ok := splitPSLine(line)
	if !ok || pid <= 1 || uid != os.Getuid() {
		return strayProc{}, false
	}
	return m.strayFromLine(cmd, pid, only)
}

func scanStraysProc(root, only string) ([]strayProc, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	m := newStrayMatcher(root)
	var found []strayProc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		if p, ok := inspectStrayProc(m, pid, only); ok {
			found = append(found, p)
		}
	}
	return found, nil
}

// inspectStrayProc reads one /proc entry: the command line first (it settles the
// executable and the profile), the environment only when that did not.
func inspectStrayProc(m *strayMatcher, pid int, only string) (strayProc, bool) {
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	info, err := os.Stat(dir)
	if err != nil {
		return strayProc{}, false
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return strayProc{}, false
	}
	cmd, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil || len(cmd) == 0 {
		return strayProc{}, false
	}
	line := nulToSpace(cmd)
	if p, ok := m.strayFromLine(line, pid, only); ok {
		return p, true
	}
	env, err := os.ReadFile(filepath.Join(dir, "environ"))
	if err != nil {
		return strayProc{}, false
	}
	return m.strayFromLine(line+" "+nulToSpace(env), pid, only)
}
