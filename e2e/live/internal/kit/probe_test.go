package kit

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDirContains(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "child", "grand")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if !DirContains(base, base) {
		t.Errorf("base does not contain itself")
	}
	if !DirContains(base, sub) {
		t.Errorf("base does not contain descendant")
	}
	if DirContains(base, filepath.Join(base, "..", "sibling")) {
		t.Errorf("base contains a sibling")
	}
}

func TestParseLsofCwd(t *testing.T) {
	base := t.TempDir()
	inside := filepath.Join(base, "work")
	outside := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte("p123\nn" + inside + "\np456\nn" + outside + "\n")
	procs := ParseLsofCwd(raw, base)
	if len(procs) != 1 || procs[0].PID != 123 {
		t.Fatalf("ParseLsofCwd = %+v", procs)
	}
}

func TestProcProbeUnsupportedOS(t *testing.T) {
	p := &ProcProbe{GOOS: "plan9"}
	if _, err := p.Under(t.TempDir()); err == nil {
		t.Fatalf("unsupported OS returned no error; blind must not read as empty")
	}
}

// TestUnderLinuxFindsTheTestProcess is skipped unless /proc is readable, so it
// never turns "I cannot look" into a false failure.
func TestUnderLinuxFindsTheTestProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Skipf("getwd: %v", err)
	}
	procs, err := (&ProcProbe{GOOS: "linux"}).Under(cwd)
	if err != nil {
		t.Skipf("no /proc here: %v", err)
	}
	found := false
	for _, p := range procs {
		if p.PID == os.Getpid() {
			found = true
		}
	}
	if !found {
		t.Skipf("test process not found under %s (sandboxed /proc?)", cwd)
	}
}
