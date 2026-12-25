//go:build !windows

package tmux

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #836, on a real multiplexer: a create whose login shell is slower than
// the capture window either gives the agent its variables or does not start it,
// and says which. The create itself has answered either way.
//
// Run with FLEET_TMUX_INTEGRATION=1 and a multiplexer on PATH.
func TestASlowLoginShellStartsWithItsEnvironmentOrNotAtAllLiveLinux(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window time.Duration
		starts bool
	}{
		{"inside the window", envCaptureWindow, true},
		{"past the window", 300 * time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newServerRig(t)
			dir := t.TempDir()
			shell := filepath.Join(dir, "slowshell")
			if err := os.WriteFile(shell, []byte("#!/bin/sh\nsleep 2\nexec /bin/sh \"$@\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			ran := filepath.Join(dir, "ran")
			d := New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithLoginShell(shell),
				withEnvWindow(tc.window),
				WithCommandBuilder(func(fleet.SessionSpec, string) []string {
					return []string{"sh", "-c", `printf '%s' "$FLEET_TEST_VALUE" > ` + ran + "; exec sleep 600"}
				}))
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			s, err := d.Create(ctx, testCaller, "k1", fleet.SessionSpec{Name: "slow",
				Cwd: fleet.AbsolutePath(dir), Env: map[string]string{"FLEET_TEST_VALUE": "given"}})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			environment := func() fleet.SessionEnvironment {
				env, err := d.Environment(ctx, testCaller, s.SessionRef)
				if err != nil {
					t.Fatal(err)
				}
				return env
			}

			if tc.starts {
				if !cmdWaitFor(20*time.Second, func() bool { b, _ := os.ReadFile(ran); return string(b) == "given" }) {
					t.Fatal("the agent did not start with its environment")
				}
				if !cmdWaitFor(20*time.Second, func() bool { return environment().Known }) {
					t.Errorf("environment = %+v", environment())
				}
				return
			}

			pane := func() string {
				o, _ := r.mux("-L", r.name, "display-message", "-p", "-t", "=slow:", "#{pane_dead} #{pane_dead_status}")
				return strings.TrimSpace(o)
			}
			want := "1 " + strconv.Itoa(envRefusedStatus)
			if !cmdWaitFor(20*time.Second, func() bool { return pane() == want }) {
				t.Fatalf("pane = %q, want a dead pane with status %d", pane(), envRefusedStatus)
			}
			if _, err := os.Stat(ran); !os.IsNotExist(err) {
				t.Error("the agent ran without its environment")
			}
			screen, err := r.mux("-L", r.name, "capture-pane", "-p", "-J", "-t", "=slow:")
			if err != nil || !strings.Contains(screen, "muster: not starting") {
				t.Errorf("the pane does not say why: %q, %v", screen, err)
			}
			if env := environment(); env.Known || !strings.Contains(env.Reason, "withdrawn") {
				t.Errorf("environment = %+v, want the withdrawal", env)
			}
		})
	}
}
