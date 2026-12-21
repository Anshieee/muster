//go:build unix

package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// quietMultiplexer is a terminal multiplexer stand-in that answers every call at
// once with nothing running. Unlike fakeMultiplexer, its first pane listing does
// not block, so the only thing in these tests that can keep the port closed is
// the trust-seed pass itself.
func quietMultiplexer(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "mux")
	script := `#!/bin/sh
case "$1" in
-V) echo "tmux 3.7a" ;;
esac
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// muster #679, through the real start: the trust-seed pass a start owes a
// worktree that existed before it runs after the listeners bind, so a pass that
// is slow cannot keep the port closed. The pass is made slow deterministically —
// its state file is a named pipe with no writer yet, so opening it for reading
// blocks for good — and /v1/health has to answer anyway (#508's bound).
//
// Before the change the pass ran before the listeners, so this test fails
// waiting for "listening on"; the FIFO never yields and the port never opens.
func TestServeAnswersWhileTrustSeedPending(t *testing.T) {
	bin := quietMultiplexer(t)

	// A repository root under the configured trust root: the ".git" entry makes
	// it an island, so the pass has something to seed and reaches its state file.
	root := filepath.Join(t.TempDir(), "roots")
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The state file is a FIFO with no writer: opening it for reading blocks,
	// and it stays blocked until this test connects a writer below.
	fifo := filepath.Join(t.TempDir(), "state.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}

	_, sc := startServe(t,
		"FLEET_RUNTIME=tmux", "FLEET_TMUX_BIN="+bin, "FLEET_TMUX_SANDBOX=off",
		"FLEET_TOKEN=secret", "FLEET_MACHINE=testbox", "FLEET_ADDR=127.0.0.1:0",
		"FLEET_LOG_FILE=", "FLEET_STATE_DIR="+filepath.Join(t.TempDir(), "state"),
		"FLEET_RECORD_ROOT=", "FLEET_PROCESS_SESSIONS_ROOT=", "FLEET_CREDENTIAL_PATH=",
		"FLEET_TRUST_ROOTS="+root, "FLEET_TRUST_STATE_PATH="+fifo,
		// Whatever this machine's own environment sets must not reach the child.
		"FLEET_RUNTIME_OPENCODE=", "FLEET_CONFIG=", "FLEET_PEERS=", "FLEET_EXTRA_DIR=",
		"FLEET_DEFAULT_RUNTIME=")
	lines := scanLines(sc)

	var log []string
	collect := func(until string) string {
		t.Helper()
		timeout := time.After(30 * time.Second)
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatalf("the service exited before %q; it said %q", until, log)
				}
				log = append(log, l)
				if strings.Contains(l, until) {
					return l
				}
			case <-timeout:
				t.Fatalf("no %q within 30s; it said %q", until, log)
			}
		}
	}

	// The port opens although the seed pass is blocked on the FIFO.
	l := collect("listening on")
	m := listeningRe.FindStringSubmatch(l)
	if m == nil {
		t.Fatalf("could not read the address from %q", l)
	}
	req, err := http.NewRequest("GET", "http://"+m[1]+"/v1/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("GET /v1/health while the seed pass was pending: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("GET /v1/health while the seed pass was pending = %d, want 200", resp.StatusCode)
	}

	// The pass really is pending, not merely configured: it has not reported a
	// startup pass, and the state file it opened is still the FIFO.
	for _, l := range log {
		if strings.Contains(l, "trust-seed: startup pass") {
			t.Fatalf("the seed pass finished before it was released: %q", log)
		}
	}
	if fi, err := os.Stat(fifo); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("the seed state file was already replaced: mode=%v err=%v", fi, err)
	}

	// Release the pass. Opening the FIFO for writing only connects once the
	// seeder is blocked reading it, so this also proves the pass reached the
	// state file while the port was already answering.
	connected := make(chan struct{})
	go func() {
		w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err != nil {
			close(connected)
			return
		}
		close(connected)
		_, _ = w.Write([]byte("{}"))
		_ = w.Close()
	}()
	select {
	case <-connected:
	case <-time.After(30 * time.Second):
		t.Fatal("the seed pass never reached its state file")
	}
	collect("trust-seed: startup pass")

	t.Logf("startup log:\n%s", strings.Join(log, "\n"))
}
