package kit

import (
	"net"
	"net/http"
	"net/http/httptest"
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

// TestTeardownDirsKeysByMachineAndPath is the ship review's finding 3: the
// canary root must be queued once per machine, not once per path. Two machines
// that report the same home path must both get their root, or teardown leaves
// the second machine's canary behind.
func TestTeardownDirsKeysByMachineAndPath(t *testing.T) {
	const root = "/home/user/.cache/muster-e2e/canary/20261223T000000Z-run"
	var d TeardownDirs
	if !d.Queue("machine-a", root) {
		t.Fatal("the first machine's root was not queued")
	}
	if !d.Queue("machine-b", root) {
		t.Fatal("the second machine's root was not queued: the set is keyed by path, not machine and path")
	}
	if d.Queue("machine-a", root) {
		t.Error("the same machine and path was queued twice")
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

// Fetch is the S6 control: a reachable listener reads true, anything that does
// not answer reads false, and neither is an error.
func TestHostFetchLocal(t *testing.T) {
	h := NewHost("machine-a", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	if ok, err := h.Fetch(srv.URL + "/probe"); err != nil || !ok {
		t.Fatalf("Fetch(reachable) = %v, %v; want true, nil", ok, err)
	}

	// An address nobody listens on: bind then close, so the port is free.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	if ok, err := h.Fetch("http://" + addr + "/probe"); err != nil || ok {
		t.Fatalf("Fetch(unreachable) = %v, %v; want false, nil", ok, err)
	}
}
