//go:build unix

package accountfolder

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A pipe where a state file belongs must neither be read nor hold anything up:
// a read of it would never return, under the lock every create takes.
func TestAPipeForAStateFileBlocksNothing(t *testing.T) {
	e := newEnv(t)
	a, b := e.prepare("a"), e.prepare("b")
	state := filepath.Join(a, ".claude.json")
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(state, 0o600); err != nil {
		t.Skip("this host cannot make a named pipe:", err)
	}
	e.write(filepath.Join(b, ".claude.json"), `{"hasSeenTasksHint":true}`)

	done := make(chan SyncResult, 1)
	go func() {
		res, _ := e.f.Sync()
		done <- res
	}()
	select {
	case res := <-done:
		if res.Unreadable != 1 {
			t.Errorf("Sync = %+v, want the pipe counted as unreadable", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Sync is blocked on a pipe")
	}
	if e.stateOf(e.state)["hasSeenTasksHint"] != true {
		t.Error("the other folders' answers stopped travelling")
	}
	if _, err := e.f.Prepare(a); err == nil {
		t.Error("a folder with a pipe for its state file was prepared")
	}
}
