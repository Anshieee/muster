package trustseed

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestWriteFileIfUnchangedLeavesANewerFileAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"a":1,"b":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileIfUnchanged(path, []byte(`{}`), before); !errors.Is(err, ErrChanged) {
		t.Fatalf("err = %v, want ErrChanged", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != `{"a":1,"b":2}` {
		t.Errorf("file = %s, %v", b, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".trustseed-*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

func TestLockStateFileIsOneLockForTwoSpellings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege on Windows")
	}
	dir := t.TempDir()
	path, link := filepath.Join(dir, "state.json"), filepath.Join(dir, "link.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	unlock := LockStateFile(path)
	got := make(chan struct{})
	go func() {
		LockStateFile(link)()
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("the other spelling was not held")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the lock was never released")
	}
}
