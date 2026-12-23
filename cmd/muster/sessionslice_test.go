package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/sessionslice"
)

// muster #706: the slice file `service install` writes, and the runtime.slice
// doctor row. The service manager is the installer's fake; no unit is loaded and
// no scope is made.

func (f *svcFixture) slicePath(name string) string {
	return filepath.Join(filepath.Dir(f.p.Unit), name)
}

// setUnitVar rewrites one Environment= line of the installed unit, as an
// operator editing it would.
func (f *svcFixture) setUnitVar(t *testing.T, name, value string) {
	t.Helper()
	raw, err := os.ReadFile(f.p.Unit)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, `Environment="`+name+"=") {
			continue
		}
		if strings.HasPrefix(line, "KillMode=") {
			out = append(out, `Environment="`+systemdEscape(name+"="+value)+`"`)
		}
		out = append(out, line)
	}
	if err := os.WriteFile(f.p.Unit, []byte(strings.Join(out, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *svcFixture) mustInstall(t *testing.T, extra ...string) {
	t.Helper()
	if code := f.install(t, extra...); code != 0 {
		t.Fatalf("install exit %d\nout: %s\nerr: %s", code, f.out, f.errb)
	}
}

func readString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestServiceInstallWritesTheSliceOnce(t *testing.T) {
	f := newSvcFixture(t, "linux")
	f.mustInstall(t)
	path := f.slicePath(sessionslice.DefaultName)
	got := readString(t, path)
	if !strings.HasPrefix(got, sliceMarker+"\n") {
		t.Fatalf("the slice file does not start with the marker:\n%s", got)
	}
	for _, want := range []string{"[Slice]\n", "CPUWeight=20\n", "IOWeight=20\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("the slice file lacks %q:\n%s", want, got)
		}
	}
	for _, not := range []string{"CPUQuota", "MemoryHigh"} {
		if strings.Contains(got, not) {
			t.Errorf("the slice file sets %s, which nothing asked for:\n%s", not, got)
		}
	}
	f.mgr.reset()
	f.mustInstall(t)
	if !strings.Contains(f.out.String(), "Nothing to change") {
		t.Errorf("a second run changed something:\n%s", f.out)
	}
}

func TestASliceOnlyChangeReloadsAndDoesNotRestart(t *testing.T) {
	f := newSvcFixture(t, "linux")
	f.mustInstall(t)
	// The unit keeps its settings; only the slice file has to move.
	f.setUnitVar(t, envSessionCPUQuota, "600%")
	f.setUnitVar(t, envSessionMemoryHigh, "24G")
	f.mustInstall(t) // rewrites the unit in install's own order, which may restart
	f.mgr.reset()
	if err := os.WriteFile(f.slicePath(sessionslice.DefaultName), []byte(sliceMarker+"\nstale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.mustInstall(t)
	got := readString(t, f.slicePath(sessionslice.DefaultName))
	for _, want := range []string{"CPUQuota=600%\n", "MemoryHigh=24G\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("the slice file lacks %q:\n%s", want, got)
		}
	}
	seq := strings.Join(f.mgr.sequence(), "\n")
	if !strings.Contains(seq, "systemctl --user daemon-reload") {
		t.Errorf("a changed slice file did not reload the manager:\n%s", seq)
	}
	for _, not := range []string{"restart", "stop"} {
		for _, call := range f.mgr.sequence() {
			if strings.HasPrefix(call, "systemctl --user "+not+" ") {
				t.Errorf("a slice change made the manager %s: %s", not, call)
			}
		}
	}
}

func TestServiceInstallRefusesABadSliceLimitBeforeWriting(t *testing.T) {
	for name, v := range map[string][2]string{
		"quota without a percent": {envSessionCPUQuota, "4"},
		"quota zero":              {envSessionCPUQuota, "0%"},
		"memory with a word":      {envSessionMemoryHigh, "lots"},
		"memory over everything":  {envSessionMemoryHigh, "101%"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSvcFixture(t, "linux")
			f.mustInstall(t)
			f.setUnitVar(t, v[0], v[1])
			before := readString(t, f.slicePath(sessionslice.DefaultName))
			unit := readString(t, f.p.Unit)
			f.mgr.reset()
			code := f.install(t)
			if code != 3 {
				t.Fatalf("exit %d, want 3 (nothing changed)\nerr: %s", code, f.errb)
			}
			if !strings.Contains(f.errb.String(), v[0]) {
				t.Errorf("the refusal does not name %s: %s", v[0], f.errb)
			}
			if readString(t, f.slicePath(sessionslice.DefaultName)) != before || readString(t, f.p.Unit) != unit {
				t.Error("a refused install wrote something")
			}
		})
	}
}

func TestSliceTurnedOffOrRenamed(t *testing.T) {
	f := newSvcFixture(t, "linux")
	f.mustInstall(t)
	// A slice file an operator wrote is nobody's to remove or rewrite.
	const mine = "[Slice]\nCPUWeight=5\n"
	if err := os.WriteFile(f.slicePath("mine.slice"), []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}

	f.setUnitVar(t, sessionslice.EnvName, "work.slice")
	f.mustInstall(t)
	if _, err := os.Stat(f.slicePath(sessionslice.DefaultName)); err == nil {
		t.Error("the file of the old name is still there")
	}
	if !strings.HasPrefix(readString(t, f.slicePath("work.slice")), sliceMarker) {
		t.Error("the renamed slice has no file")
	}

	f.setUnitVar(t, sessionslice.EnvName, "mine.slice")
	f.mustInstall(t)
	if readString(t, f.slicePath("mine.slice")) != mine {
		t.Error("a file install did not write was rewritten")
	}
	if !strings.Contains(f.out.String(), "left as it is") {
		t.Errorf("install did not say it left the file alone:\n%s", f.out)
	}

	f.setUnitVar(t, sessionslice.EnvName, "")
	for range 2 { // the empty value is carried, so off stays off
		f.mustInstall(t)
		if !strings.Contains(readString(t, f.p.Unit), `Environment="FLEET_SESSION_SLICE="`) {
			t.Fatalf("the empty setting was not carried:\n%s", readString(t, f.p.Unit))
		}
		left, _ := filepath.Glob(f.slicePath("*.slice"))
		if len(left) != 1 || filepath.Base(left[0]) != "mine.slice" {
			t.Fatalf("slice files with the slice off = %v, want only the operator's", left)
		}
	}
}

func TestUninstallRemovesTheSliceFileAndNeverStopsTheSlice(t *testing.T) {
	f := newSvcFixture(t, "linux")
	f.mustInstall(t)
	f.mgr.reset()
	if code := f.run(t, "uninstall"); code != 0 {
		t.Fatalf("uninstall exit %d: %s", code, f.errb)
	}
	if _, err := os.Stat(f.slicePath(sessionslice.DefaultName)); err == nil {
		t.Error("the slice file is left")
	}
	for _, call := range f.mgr.sequence() {
		if strings.Contains(call, ".slice") {
			t.Errorf("uninstall asked the manager about a slice: %s", call)
		}
	}
}

func TestNoSliceFileOnMacOS(t *testing.T) {
	f := newSvcFixture(t, "darwin")
	f.mustInstall(t)
	if left, _ := filepath.Glob(f.slicePath("*.slice")); len(left) != 0 {
		t.Fatalf("macOS install wrote %v", left)
	}
}

func TestRuntimeSliceRow(t *testing.T) {
	ok := func() sliceFacts {
		return sliceFacts{GOOS: "linux", Name: sessionslice.DefaultName, UnitFile: true}
	}
	for name, c := range map[string]struct {
		change        func(*sliceFacts)
		quota, memory string
		want          rowStatus
		says          string
	}{
		"in place":       {func(*sliceFacts) {}, "", "", statusPass, "start in"},
		"not linux":      {func(f *sliceFacts) { f.GOOS = "darwin" }, "", "", statusSkip, "Linux only"},
		"off":            {func(f *sliceFacts) { f.Name = "" }, "", "", statusSkip, "off"},
		"bad name":       {func(f *sliceFacts) { f.Name, f.Note = "", "not a usable slice name" }, "", "", statusWarn, "usable"},
		"no systemd-run": {func(f *sliceFacts) { f.Probe = sessionslice.ErrMissing }, "", "", statusWarn, "not found"},
		"refused":        {func(f *sliceFacts) { f.Probe = sessionslice.ErrRefused }, "", "", statusWarn, "did not start a scope"},
		"timed out":      {func(f *sliceFacts) { f.Probe = sessionslice.ErrTimeout }, "", "", statusWarn, "in time"},
		"no unit file":   {func(f *sliceFacts) { f.UnitFile = false }, "", "", statusWarn, "muster service install"},
		"file not read":  {func(f *sliceFacts) { f.NeedsReload = true }, "", "", statusWarn, "daemon-reload"},
		"a capped unit":  {func(f *sliceFacts) { f.ServiceCapped = true }, "", "", statusWarn, envSessionMemoryHigh},
		"a capped unit and slice": {func(f *sliceFacts) { f.ServiceCapped, f.SliceCapped = true, true },
			"", "", statusPass, ""},
		"a quota the file lacks":  {func(*sliceFacts) {}, "600%", "", statusWarn, envSessionCPUQuota},
		"a quota the file has":    {func(f *sliceFacts) { f.FileQuota = "600%" }, "600%", "", statusPass, ""},
		"a memory the file lacks": {func(*sliceFacts) {}, "", "24G", statusWarn, envSessionMemoryHigh},
		"a bad quota":             {func(f *sliceFacts) { f.FileQuota = "six" }, "six", "", statusWarn, "percentage"},
	} {
		t.Run(name, func(t *testing.T) {
			f := ok()
			c.change(&f)
			row := judgeSessionSlice(f, c.quota, c.memory)
			if row.ID != "runtime.slice" || row.Status != c.want || !strings.Contains(row.Summary, c.says) {
				t.Errorf("row = %+v, want %s saying %q", row, c.want, c.says)
			}
		})
	}
	f := ok()
	f.Outside = 3
	if row := judgeSessionSlice(f, "", ""); row.Status != statusPass || !strings.Contains(row.Detail, "3 session runtime") {
		t.Errorf("row = %+v, want a pass counting the runtimes still in the service's group", row)
	}
}

func TestDoctorRuntimeSliceReadsNothingWhenSkipped(t *testing.T) {
	saved := doctorSessionSlice
	defer func() { doctorSessionSlice = saved }()
	asked, set := 0, false
	doctorSessionSlice = func(_ context.Context, _ func(string) string, s bool) sliceFacts {
		asked++
		set = s
		return sliceFacts{GOOS: "linux"}
	}
	env := testDoctorEnv(map[string]string{sessionslice.EnvName: ""})
	env.Offline = true
	if row := rowByID(t, runChecks(context.Background(), env), "runtime.slice"); row.Status != statusSkip || asked != 1 {
		t.Fatalf("row = %+v after %d reads", row, asked)
	}
	// Empty and unset are different settings: empty is off.
	if !set {
		t.Error("an empty FLEET_SESSION_SLICE was read as unset")
	}
	env.Skip["runtime.slice"] = true
	if row := rowByID(t, runChecks(context.Background(), env), "runtime.slice"); row.Status != statusSkip || asked != 1 {
		t.Fatalf("--skip read the facts anyway: %d reads, row %+v", asked, row)
	}
}

// `muster service install` runs doctor with the unit's variables and nothing
// else: no HOME.
func TestSliceFilePathNeedsNoHome(t *testing.T) {
	if got := sliceFilePath("/elsewhere/x.slice", "x.slice"); got != "/elsewhere/x.slice" {
		t.Errorf("the manager's answer was not used: %q", got)
	}
	if runtime.GOOS != "linux" {
		t.Skip("slices exist on Linux only")
	}
	t.Setenv("HOME", "")
	got := sliceFilePath("", "x.slice")
	if !filepath.IsAbs(got) || !strings.HasSuffix(got, "/.config/systemd/user/x.slice") {
		t.Errorf("with no HOME the file is looked for at %q", got)
	}
}

func TestRuntimesInAGroup(t *testing.T) {
	group, proc := t.TempDir(), t.TempDir()
	add := func(pid int, comm, cmdline string) {
		dir := filepath.Join(proc, strconv.Itoa(pid))
		if err := errors.Join(os.MkdirAll(dir, 0o755),
			os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644),
			os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.ReplaceAll(cmdline, " ", "\x00")), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	add(10, "muster", "muster serve")
	add(11, "tmux: client", "tmux -L muster-ab -C attach-session")
	add(12, "tmux: server", "tmux -L muster-ab new-session -d")
	add(13, "opencode", "/opt/bin/opencode serve --port 4096 --hostname 127.0.0.1 --log-level WARN")
	if err := os.WriteFile(filepath.Join(group, "cgroup.procs"), []byte("10\n11\n12\n13\n99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := runtimesIn(group, proc); n != 2 {
		t.Fatalf("runtimesIn = %d, want the server and the runtime", n)
	}
	if n := runtimesIn(filepath.Join(group, "gone"), proc); n != -1 {
		t.Fatalf("an unreadable group counted %d, want -1", n)
	}
}

func TestNewSessionSliceReadsTheSetting(t *testing.T) {
	lookup := func(v string, set bool) func(string) (string, bool) {
		return func(string) (string, bool) { return v, set }
	}
	var logged []string
	logf := func(format string, args ...any) { logged = append(logged, format) }
	if l := newSessionSlice("linux", lookup("", false), logf); l.Name() != sessionslice.DefaultName {
		t.Errorf("unset: %q", l.Name())
	}
	if l := newSessionSlice("linux", lookup("", true), logf); l != nil {
		t.Errorf("empty: %v, want none", l.Name())
	}
	if l := newSessionSlice("darwin", lookup("", false), logf); l != nil {
		t.Errorf("darwin: %v, want none", l.Name())
	}
	if len(logged) != 0 {
		t.Errorf("an ordinary setting logged %q", logged)
	}
	if l := newSessionSlice("linux", lookup("a-b.slice", true), logf); l != nil || len(logged) != 1 {
		t.Errorf("a nesting name: launcher %v, %d lines logged", l.Name(), len(logged))
	}
}
