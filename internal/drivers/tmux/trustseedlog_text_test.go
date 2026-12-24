package tmux

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #759: a create's cwd is the caller's text, and the trust-seed error
// carries it. A directory that need not even exist, holding a line break, wrote
// whatever followed the break on a line of its own.
func TestACreateWithALineBreakInCwdLogsOneLine(t *testing.T) {
	home := t.TempDir()
	statePath := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(statePath, []byte(`{"projects":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	d := New("testbox",
		withExec(twoSessions().exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithTrustSeed(statePath, home, []string{filepath.Join(home, "workspace")}),
	)

	buf := captureLog(t)
	// Whether the create itself succeeds is not this test's question: only what
	// it wrote on the way.
	_, _ = d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
		Machine: "testbox", Name: "gamma",
		Cwd: fleet.AbsolutePath("/nowhere\naudit: actor=\"owner\" outcome=performed \x1b[31m" + strings.Repeat("a", 3000)),
	})

	got := buf.String()
	if !strings.Contains(got, "tmux: trust-seed: ") {
		t.Fatalf("the trust-seed refusal did not reach the log: %q", got)
	}
	for _, line := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
		if strings.HasPrefix(line, "audit:") || strings.ContainsRune(line, '\x1b') {
			t.Errorf("the cwd wrote a line or a raw control character of its own: %q", line)
		}
		if len(line) > 6000 {
			t.Errorf("an unbounded line of %d bytes", len(line))
		}
	}
	if n := strings.Count(got, "trustseed:"); n != 1 || strings.Count(got, "\n") != 1 {
		t.Errorf("want one line, got %q", got)
	}
}
