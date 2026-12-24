//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #704: a tool server that needs a few seconds to start, against the REAL
// runtimes. 1.19.6 holds its answer until the server has connected; 2.6.6 answers
// `pending` at once, so the check has to wait for it by time. Opt-in like the
// rest of the family:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
//	FLEET_OPENCODE_V1_BIN=<path>     a 1.19.x binary, for the move between lines

const slowToolServerDelay = 5 * time.Second

// slowToolServers is the `__mcp` tool server behind a shell that sleeps first.
func slowToolServers(t *testing.T) OperatorToolServers {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`sleep %d; exec "$0" "$@"`, int(slowToolServerDelay.Seconds()))
	argv, err := json.Marshal([]string{"/bin/sh", "-c", script, exe, "__mcp", t.TempDir() + "/mcp-report"})
	if err != nil {
		t.Fatal(err)
	}
	defs, err := ParseOperatorToolServers(json.RawMessage(`{"slowsrv":{"type":"local","command":` + string(argv) + `}}`))
	if err != nil {
		t.Fatalf("parsing the operator tool server: %v", err)
	}
	return defs
}

// slowToolServerSession creates a session on createBin with the slow server, stops
// the service, starts it again on relaunchBin over the same state, and requires
// the session to have come back with the server.
func slowToolServerSession(t *testing.T, createBin, relaunchBin string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	state := t.TempDir()
	open := func(bin string) *Driver {
		return newStateDriver(t, state, WithBinary(bin), WithProviders([]string{builtinProvider}),
			WithAdoption(false), WithOperatorToolServers(slowToolServers(t)))
	}
	d := open(createBin)
	started := time.Now()
	sess, err := d.Create(ctx, testReq, "slow-tool-server", fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
	if err != nil {
		_ = d.Shutdown()
		t.Fatalf("a create whose tool server needs %s was refused after %s: %v", slowToolServerDelay, time.Since(started), err)
	}
	t.Logf("create took %s", time.Since(started))
	if err := d.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	started = time.Now()
	d2 := open(relaunchBin)
	defer func() { _ = d2.Shutdown() }()
	t.Logf("relaunch took %s", time.Since(started))
	known, ok := d2.wasSeen(sess.ID)
	if !ok {
		t.Fatal("the session is not known after the restart")
	}
	if got := d2.phaseOf(known.srv); got != phaseRunning {
		t.Fatalf("phase after the restart = %d, want running%s", got, whyNotRunning(known))
	}
	if len(known.srv.toolServers) == 0 {
		t.Fatal("the relaunched session carries no tool server, so its check passed vacuously")
	}
	if _, err := d2.Close(ctx, testReq, sess.SessionRef); err != nil {
		t.Fatalf("closing the relaunched session: %v", err)
	}
}

func TestV2Wire_ASlowToolServerIsWaitedForAtCreateAndRelaunch(t *testing.T) {
	bin := requireV2Probe(t)
	slowToolServerSession(t, bin, bin)
}

func TestV2Wire_ASessionWithASlowToolServerSurvivesTheMoveFrom1x(t *testing.T) {
	bin := requireV2Probe(t)
	slowToolServerSession(t, requireV1Probe(t), bin)
}

// A server that never answers its handshake is refused, within the request's own
// deadline, and retryable: the service cannot tell it from a slow one (muster
// #764). It reads its input and ends with it, so that the test leaves no
// process behind: 2.6.6 does not end a tool server that ignores its input.
func TestV2Wire_AToolServerThatNeverAnswersIsRefused(t *testing.T) {
	bin := requireV2Probe(t)
	defs, err := ParseOperatorToolServers(json.RawMessage(
		`{"hungsrv":{"type":"local","command":["/bin/sh","-c","while read -r line; do :; done"]}}`))
	if err != nil {
		t.Fatalf("parsing the operator tool server: %v", err)
	}
	d := newStateDriver(t, t.TempDir(), WithBinary(bin), WithProviders([]string{builtinProvider}),
		WithAdoption(false), WithOperatorToolServers(defs))
	defer func() { _ = d.Shutdown() }()
	started := time.Now()
	_, err = d.Create(context.Background(), testReq, "hung-tool-server", fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
	took := time.Since(started)
	t.Logf("refused after %s: %v", took, err)
	if !isToolServerTimeout(err) || !strings.Contains(err.Error(), "hungsrv") ||
		!strings.Contains(err.Error(), "still reports it pending after waiting") {
		t.Fatalf("Create = %v, want the time-out refusal naming hungsrv as pending", err)
	}
	if took >= defaultDeadlineMs*time.Millisecond {
		t.Errorf("the refusal took %s, past the request's deadline", took)
	}
}
