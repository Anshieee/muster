package trustseed

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// muster #759: the seed line names the folder a create asked for, which may
// hold a line break as well as any other folder can.
func TestTheSeedLineKeepsAFolderWithALineBreakOnOneLine(t *testing.T) {
	home := tempHome(t)
	statePath := filepath.Join(home, ".claude.json")
	writeState(t, statePath, nil)
	root := filepath.Join(home, "projects")
	folder := filepath.Join(root, "a\naudit: forged")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Skipf("this filesystem takes no line break in a name: %v", err)
	}

	var cl capturedLog
	s := New(statePath, home, []string{root})
	s.logf = cl.logf
	if err := s.SeedPath(folder); err != nil {
		t.Fatal(err)
	}

	lines := cl.all()
	if len(lines) != 1 || strings.Contains(lines[0], "\n") || !strings.Contains(lines[0], `a\naudit: forged`) {
		t.Errorf("want one line with the folder escaped, got %q", lines)
	}
}
