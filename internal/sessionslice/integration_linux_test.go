//go:build linux

package sessionslice

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/sessionslice/slicetest"
)

// muster #706, against this host's own user systemd manager
// (FLEET_SLICE_INTEGRATION=1).

func TestRealSlice_AWrappedCommandIsTheSameCommandInTheSlice(t *testing.T) {
	name := slicetest.Real(t)
	l := New(name, WithLogf(t.Logf))
	if err := l.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	const literal = "a$$b${HOME}c%h"
	cmd := exec.Command("sh", "-c", `echo $$; printf '%s\n' "$1"; pwd; env; cat /proc/self/cgroup`, "sh", literal)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	if !l.Wrap(cmd, "muster test") {
		t.Fatal("Wrap declined")
	}
	var out strings.Builder
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(out.String(), "\n")
	if pid := strconv.Itoa(cmd.Process.Pid); lines[0] != pid {
		t.Errorf("the command's pid is %s and the started one %s: not exec in place", lines[0], pid)
	}
	if lines[1] != literal {
		t.Errorf("argument = %q, want %q", lines[1], literal)
	}
	if lines[2] != cmd.Dir {
		t.Errorf("working directory = %q, want %q", lines[2], cmd.Dir)
	}
	for _, k := range []string{envRuntimeDir, envBus, envInvocation} {
		if strings.Contains(out.String(), "\n"+k+"=") {
			t.Errorf("the command was given %s", k)
		}
	}
	if !inSlice(out.String(), name) {
		t.Errorf("not in the slice:\n%s", out.String())
	}
}

// The slice file takes effect, and an edited one applies to the running slice on
// daemon-reload.
func TestRealSlice_TheUnitFilesWeightAppliesAndAReloadAppliesAnEdit(t *testing.T) {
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
	reload := func() {
		if out, err := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
			t.Fatalf("daemon-reload: %v: %s", err, out)
		}
	}
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "--user", "stop", name).Run()
		_ = os.Remove(path)
		reload()
	})
	write := func(weight int) {
		body := "[Slice]\nCPUWeight=" + strconv.Itoa(weight) + "\nIOWeight=" + strconv.Itoa(weight) + "\n"
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		reload()
	}
	write(20)
	l := New(name)
	if err := l.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	group, err := exec.Command("systemctl", "--user", "show", "--value", "-p", "ControlGroup", name).Output()
	if err != nil {
		t.Fatal(err)
	}
	weight := func() string {
		raw, err := os.ReadFile("/sys/fs/cgroup" + strings.TrimSpace(string(group)) + "/cpu.weight")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}
	if got := weight(); got != "20" {
		t.Fatalf("cpu.weight = %s, want 20", got)
	}
	// A file edited and not yet read is what the doctor row warns about.
	if err := os.WriteFile(path, []byte("[Slice]\nCPUWeight=35\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stale, err := exec.Command("systemctl", "--user", "show", "--value", "-p", "NeedDaemonReload", name).Output()
	if err != nil || strings.TrimSpace(string(stale)) != "yes" {
		t.Errorf("NeedDaemonReload = %q (%v) for an edited slice file, want yes", stale, err)
	}
	write(35)
	time.Sleep(200 * time.Millisecond)
	if got := weight(); got != "35" {
		t.Fatalf("after an edit and a reload cpu.weight = %s, want 35", got)
	}
	t.Logf("cpu.weight 20, then 35 after daemon-reload, in %s", strings.TrimSpace(string(group)))
}
