package kit

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"":           "''",
		"plain":      "'plain'",
		"with space": "'with space'",
		"it's":       `'it'\''s'`,
		"a$b`c\"d":   "'a$b`c\"d'",
	}
	for in, want := range cases {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRemoveGuard(t *testing.T) {
	const runID = "20261222T051234Z-abcdef"
	ok := "/scratch/" + runID + "/case/L1"
	if err := RemoveGuard(ok, runID); err != nil {
		t.Errorf("valid path refused: %v", err)
	}
	bad := []string{
		"",
		"relative/" + runID,
		"/scratch/other-dir",
		"/scratch/../" + runID,
		"/scratch/" + runID + "/../elsewhere",
	}
	for _, p := range bad {
		if err := RemoveGuard(p, runID); err == nil {
			t.Errorf("RemoveGuard(%q) accepted", p)
		}
	}
	if err := RemoveGuard("/scratch/"+runID, ""); err == nil {
		t.Errorf("guard with no run id accepted")
	}
}

func TestHostLocal(t *testing.T) {
	h := NewHost("machine-a", "")
	if h.Remote() {
		t.Fatalf("empty ssh dest read as remote")
	}
	if got := h.OS(); got != runtime.GOOS {
		t.Errorf("local OS = %q, want %q", got, runtime.GOOS)
	}
}

func TestHostRemote(t *testing.T) {
	h := NewHost("machine-b", "user@host")
	if !h.Remote() {
		t.Fatalf("ssh dest read as local")
	}
}

func TestHostExistsLocal(t *testing.T) {
	h := NewHost("machine-a", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "probe")
	if ok, err := h.Exists(path); err != nil || ok {
		t.Fatalf("Exists(missing) = %v, %v; want false, nil", ok, err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if ok, err := h.Exists(path); err != nil || !ok {
		t.Fatalf("Exists(present) = %v, %v; want true, nil", ok, err)
	}
}
