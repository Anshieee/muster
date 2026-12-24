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

func TestWriteFileIfUnchangedKeepsALinkAndRefusesANewOne(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege on Windows")
	}
	dir := t.TempDir()
	target, link := filepath.Join(dir, "kept.json"), filepath.Join(dir, "state.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFileIfUnchanged(link, []byte(`{"a":1}`), before); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link is gone: %v", err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != `{"a":1}` {
		t.Fatalf("target = %s, %v", b, err)
	}

	// A file that was plain when read, and a link to another one since.
	plain, other := filepath.Join(dir, "plain.json"), filepath.Join(dir, "other.json")
	for _, p := range []string{plain, other} {
		if err := os.WriteFile(p, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read, err := os.Stat(plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(other, read.ModTime(), read.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, plain); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileIfUnchanged(plain, []byte(`{"a":1}`), read); !errors.Is(err, ErrChanged) {
		t.Errorf("err = %v, want ErrChanged", err)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != `{}` {
		t.Errorf("written through a link put there since the read: %s, %v", b, err)
	}
}
