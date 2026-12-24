//go:build unix

package opencode

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Opening a named pipe blocks until something writes to it, which would hold the
// start of every session in that folder.
func TestProjectInstructions_ANamedPipeDoesNotHoldTheStart(t *testing.T) {
	cwd, _ := projectTree(t)
	if err := syscall.Mkfifo(filepath.Join(cwd, "AGENTS.md"), 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	got, notices := readProject(cwd, nil)
	if len(got) != 0 || !strings.Contains(notices, "not a regular file") {
		t.Errorf("given %d files, notices %q", len(got), notices)
	}
}
