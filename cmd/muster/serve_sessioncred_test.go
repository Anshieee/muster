package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// muster #637, through the real start: a run that had per-session credentials on
// leaves records and token files behind, and the sessions holding them may still
// be alive. The next start with the feature OFF must end every one of them — a
// session from the previous run that kept reading the fleet as itself is exactly
// what the operator switched off. The purge runs before the service listens, so
// reaching "listening on" is enough to know it has happened.
func TestServeWithTheCredentialFeatureOffPurgesWhatItLeft(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := sessioncred.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Mint(fleet.RuntimeId("claude-code-tmux"))
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := p.Bind("ses_leftover"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	tokenPath := p.Path()
	if _, err := os.Stat(tokenPath); err != nil {
		t.Fatalf("the leftover token file was not written: %v", err)
	}

	// A plain start: no config, the feature off, over the state directory that
	// still holds what the previous run left.
	_, lines := serveOnStateDir(t, dir)
	deadline := time.After(20 * time.Second)
wait:
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("the service exited before it listened")
			}
			if listeningRe.MatchString(l) {
				break wait
			}
		case <-deadline:
			t.Fatal("the service did not start listening")
		}
	}

	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("the leftover token file survived a start with the feature off (stat err = %v)", err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "session-tokens"))
	if err == nil && len(entries) != 0 {
		t.Fatalf("the session-tokens directory still holds %d entries", len(entries))
	}
	raw, err := os.ReadFile(filepath.Join(dir, "session-credentials.json"))
	if err != nil {
		t.Fatalf("reading the credential document: %v", err)
	}
	if got := strings.TrimSpace(string(raw)); got != "[]" {
		t.Fatalf("the credential document = %q, want no records", got)
	}
}
