//go:build unix

package opencode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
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

// guardPlugin denies any shell command that mentions FORBIDDEN.
const guardPlugin = `export default async () => ({
  "tool.execute.before": async (input, output) => {
    if (input.tool === "bash" && String(output.args.command).includes("FORBIDDEN"))
      throw new Error("GUARD-DENIED-9b2c")
  },
})
`

// guardDenies starts a session naming the guard, has the model run one command
// the guard allows and one it denies, and checks both on disk and on the wire.
func guardDenies(t *testing.T, ctx context.Context, d *Driver, rec *v2BodyRecorder, stub *v2Stub, sandbox *fleet.SandboxSpec) {
	t.Helper()
	cwd := t.TempDir()
	sess, err := d.Create(ctx, testReq, "k-guard", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(cwd), Model: "stub/m", Env: v2StubEnv(t, stub, true), Sandbox: sandbox,
		Prompt:    "TOOL:bash touch allowed.txt",
		AgentSpec: &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _, _ = d.Close(ctx, testReq, sess.SessionRef) }()
	waitForFile := func(name string) {
		t.Helper()
		deadline := time.Now().Add(90 * time.Second)
		for !fileExists(filepath.Join(cwd, name)) {
			if time.Now().After(deadline) {
				t.Fatalf("the allowed command never ran: no %s", name)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	// The control: without it, a shell that never runs would read as a guard.
	waitForFile("allowed.txt")
	time.Sleep(2 * time.Second)
	if _, err := d.Send(ctx, testReq, sess.SessionRef, "TOOL:bash touch FORBIDDEN.txt", driver.SendOptions{Submit: true}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	waitForRequest(t, rec, "GUARD-DENIED-9b2c")
	if fileExists(filepath.Join(cwd, "FORBIDDEN.txt")) {
		t.Error("the denied command ran")
	}
}

func guardDriverOptions(t *testing.T) []Option {
	t.Helper()
	return []Option{withGuard(t, pluginFile(t, "guard.js", guardPlugin)), WithDeadline(180_000)}
}

func TestIntegration_ANamedGuardPluginDeniesAToolCall(t *testing.T) {
	v1, _ := integrationRuntimes(t)
	if v1 == "" {
		t.Skip("no 1.x binary")
	}
	stub, rec := v2RecordingStub(t)
	d, _ := integrationDriver(t, v1, guardDriverOptions(t)...)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	guardDenies(t, ctx, d, rec, stub, nil)
}

func TestIntegration_APluginThatDoesNotLoadRefusesTheCreate(t *testing.T) {
	v1, _ := integrationRuntimes(t)
	if v1 == "" {
		t.Skip("no 1.x binary")
	}
	for _, c := range []struct{ name, body string }{
		{"a syntax error", "export default async () => ({\n"},
		{"an init that throws", "export default async () => { throw new Error(\"boom\") }\n"},
		{"two functions", "export const a = async () => ({})\nexport const b = async () => ({})\n"},
		{"no function", "export default { nothing: true }\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, root := integrationDriver(t, v1, withGuard(t, pluginFile(t, "guard.js", c.body)), WithDeadline(180_000))
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			_, err := d.Create(ctx, testReq, "k-bad", fleet.SessionSpec{
				Cwd: fleet.AbsolutePath(t.TempDir()), AgentSpec: &fleet.AgentSpec{Name: "guarded", Plugins: []string{"guard"}},
			})
			if kindOfErr(err) != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "did not load") {
				t.Fatalf("Create = %v, want an unsupported refusal saying the plugin did not load", err)
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 || len(d.live) != 0 {
				t.Errorf("a refused create left %v and %d servers", entries, len(d.live))
			}
		})
	}
}
