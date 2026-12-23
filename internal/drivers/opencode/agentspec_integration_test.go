//go:build unix

package opencode

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #631 against the REAL runtime (opt-in, FLEET_OPENCODE_INTEGRATION=1).
// The model is a stub on the loopback; nothing here needs a provider credential.
//
//	FLEET_OPENCODE_V1_BIN=<path>   a 1.19.x binary; `opencode` on PATH without it
//	FLEET_OPENCODE_V2_BIN=<path>   a 2.x binary, for the tests that run on it too
//
// CI runs none of these: it has no runtime binary.

// integrationRuntimes is the runtimes these tests were given, by line.
func integrationRuntimes(t *testing.T) (v1, v2 string) {
	t.Helper()
	if os.Getenv("FLEET_OPENCODE_INTEGRATION") != "1" {
		t.Skip("set FLEET_OPENCODE_INTEGRATION=1 to run against a real opencode server")
	}
	v1, v2 = os.Getenv(v1BinEnv), os.Getenv(v2BinEnv)
	if v1 == "" {
		v1, _ = exec.LookPath("opencode")
	}
	return v1, v2
}

// integrationDriver is an isolated driver over a real binary, with room for a
// loaded machine to start it.
func integrationDriver(t *testing.T, bin string, extra ...Option) (*Driver, string) {
	t.Helper()
	widenSupportedRuntime(t)
	opts := append([]Option{WithBinary(v2ResolveBin(t, bin))}, extra...)
	return newIsolatedDriver(t, opts...)
}

// waitForRequest is the first request body the stub received that holds want.
func waitForRequest(t *testing.T, rec *v2BodyRecorder, want string) string {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		bodies := append([][]byte(nil), rec.bodies...)
		rec.mu.Unlock()
		for _, b := range bodies {
			if strings.Contains(string(b), want) {
				return string(b)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("the model received no request holding %q", want)
	return ""
}

func TestIntegration_ACommandsTextReachesTheModel(t *testing.T) {
	v1, v2 := integrationRuntimes(t)
	for _, line := range []struct{ name, bin string }{{"1.x", v1}, {"2.x", v2}} {
		t.Run(line.name, func(t *testing.T) {
			if line.bin == "" {
				t.Skip("no binary for this line")
			}
			stub, rec := v2RecordingStub(t)
			d, _ := integrationDriver(t, line.bin, WithDeadline(90_000))
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
			defer cancel()
			const marker = "COMMAND-TEXT-MARKER-5c1e"
			sess, err := d.Create(ctx, testReq, "k-command", fleet.SessionSpec{
				Cwd: fleet.AbsolutePath(t.TempDir()), Model: "stub/m", Env: v2StubEnv(t, stub, false),
				Prompt: "/review USER-TEXT-ONE",
				AgentSpec: &fleet.AgentSpec{Name: "researcher", Commands: []fleet.AgentCommand{
					{Name: "review", Prompt: marker + " {env:HOME} !`id`"},
				}},
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			defer func() { _, _ = d.Close(ctx, testReq, sess.SessionRef) }()

			// The session's own turn: the runtime also asks for a title, with the
			// user's words and none of the instructions.
			body := waitForRequest(t, rec, marker)
			for _, want := range []string{"## /review", "/review USER-TEXT-ONE", "{env:HOME}"} {
				if !strings.Contains(body, want) {
					t.Errorf("the model's request lacks %q:\n%s", want, truncate([]byte(body), 4000))
				}
			}
		})
	}
}
