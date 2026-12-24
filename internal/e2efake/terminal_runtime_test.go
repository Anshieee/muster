//go:build !windows

package e2efake

// The terminal runtime: the real terminal driver over a multiplexer server of
// its own, one per case, with the stand-in as the agent program.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/state"
)

const (
	muxEnv    = "FLEET_TMUX_INTEGRATION"
	muxBinEnv = "FLEET_TMUX_BIN"
	// transcriptEvidence is how a receipt says the runtime's own record
	// confirmed the send, and not the screen.
	transcriptEvidence = "the runtime's own transcript recorded this exact text as a turn"
)

// termRuntime does not implement Parallel: it sets PATH for the driver.
type termRuntime struct{}

func init() { registerRuntime(termRuntime{}) }

func (termRuntime) Name() string { return "terminal" }

func (termRuntime) Start(t *testing.T, sc Scenario) Backend {
	t.Helper()
	if os.Getenv(muxEnv) != "1" {
		skip(t, "set "+muxEnv+"=1 to run against a real multiplexer")
	}
	bin := os.Getenv(muxBinEnv)
	if bin == "" {
		bin = "tmux"
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		skip(t, "no multiplexer: "+err.Error())
	}

	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	// The socket path must fit in a unix socket address, so its directory is not
	// under the long test directory.
	socketDir, err := os.MkdirTemp("/tmp", "e2et-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	for _, d := range []string{"bin", "home", termRecords, termSessions, termPidDir} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	b := &termBackend{t: t, root: root, scenario: sc, mux: filepath.Join(root, "mux")}
	placeFake(t, filepath.Join(root, "bin"), "claude",
		stamp{Fake: termFakeName, Runtime: "terminal", Dir: root, Scenario: sc})
	// The driver looks for the agent program on its own PATH.
	t.Setenv("PATH", filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))

	// env -i keeps the caller's own $TMUX out, and -L names a server of this
	// case's own: nothing here can reach a server that was already running.
	env := []string{
		"HOME=" + filepath.Join(root, "home"),
		"PATH=" + filepath.Join(root, "bin") + ":/usr/bin:/bin",
		"LANG=C.UTF-8",
		"GORACE=" + withoutRaceExitSleep(os.Getenv("GORACE")),
		"TMUX_TMPDIR=" + socketDir,
	}
	script := "#!/bin/sh\nexec /usr/bin/env -i"
	for _, kv := range env {
		script += " " + shellQuote(kv)
	}
	script += " " + shellQuote(bin) + " -L " + shellQuote("e2et-"+newUUID()[:8]) + " -f /dev/null \"$@\"\n"
	if err := os.WriteFile(b.mux, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	// Registered before the harness starts, so it runs after every driver was
	// stopped.
	t.Cleanup(func() {
		// The server may be gone already: closing its last session ends it.
		_ = exec.Command(b.mux, "kill-server").Run()
		b.checkStandIns()
	})
	return b
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

type termBackend struct {
	t        *testing.T
	root     string
	mux      string
	scenario Scenario
	// sends counts the messages the driver reported taken: the stand-in's turns.
	sends atomic.Int32
}

func (b *termBackend) Root() string                 { return b.root }
func (b *termBackend) RuntimeID() fleet.RuntimeId   { return tmux.DefaultRuntime }
func (b *termBackend) CreateFields() map[string]any { return nil }

func (b *termBackend) Driver(t *testing.T) (driver.Driver, func()) {
	t.Helper()
	store, err := state.Open(filepath.Join(b.root, "driver-state"))
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(b.root, "home")
	d := tmux.New(contractMachine,
		tmux.WithBinary(b.mux),
		tmux.WithBareExec(),
		tmux.WithRecordRoot(filepath.Join(b.root, termRecords)),
		tmux.WithProcessSessionsRoot(filepath.Join(b.root, termSessions)),
		tmux.WithTrustSeed(filepath.Join(home, ".claude.json"), home, []string{b.root}),
		tmux.WithState(store))
	// The session outlives a driver; the server is stopped with the case.
	return &termDriver{Driver: d, b: b}, func() {}
}

func (b *termBackend) Release(name string) {
	// A release that did not happen would read as a turn that hangs.
	if err := os.WriteFile(filepath.Join(b.root, termBarrier+name), nil, 0o600); err != nil {
		panic(err)
	}
}

// Writes is every chunk of input the stand-in read.
func (b *termBackend) Writes(t *testing.T) []string {
	return readLines(t, filepath.Join(b.root, termWrites))
}

func (b *termBackend) Answers(t *testing.T) []int {
	t.Helper()
	var out []int
	for _, l := range readLines(t, filepath.Join(b.root, termAnswers)) {
		n, err := strconv.Atoi(l)
		if err != nil {
			t.Fatalf("the engine was answered %q", l)
		}
		out = append(out, n)
	}
	return out
}

func (b *termBackend) recorded() bool {
	files, err := filepath.Glob(filepath.Join(b.root, termRecords, "*", "*.jsonl"))
	return err == nil && len(files) > 0
}

// checkStandIns waits for the stand-ins to exit, then fails for any that did
// not.
func (b *termBackend) checkStandIns() {
	entries, err := os.ReadDir(filepath.Join(b.root, termPidDir))
	if err != nil {
		b.t.Error(err)
	}
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			b.t.Error(err)
			continue
		}
		pids = append(pids, pid)
	}
	if len(pids) == 0 {
		b.t.Error("no stand-in ever ran: the case did not run over the fake")
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, pid := range pids {
		for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	checkNoProcessLeft(b.t, pids)
}

// termDriver is the real driver, with the order between the driver and the
// stand-in that the opencode stand-in has by answering a prompt only once the
// turn has run: a create returns when the interface is up, and a send when its
// turn has gone as far as it can and the screen shows it. Every other method is
// the driver's own.
type termDriver struct {
	*tmux.Driver
	b *termBackend
}

func (d *termDriver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	s, err := d.Driver.Create(ctx, req, key, spec)
	if err == nil {
		d.shows(req, s.SessionRef, fleet.StatusIdle)
	}
	return s, err
}

func (d *termDriver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	recorded := d.b.recorded()
	r, err := d.Driver.Send(ctx, req, ref, text, opts)
	if err != nil || r.Outcome != fleet.OutcomeQueued {
		return r, err
	}
	turn := int(d.b.sends.Add(1))
	// Once there is a transcript, a turn that writes the message first must be
	// confirmed from it: a silent fall back to the screen is a failure.
	echoesFirst := turn <= len(d.b.scenario.Turns) && d.b.scenario.Turns[turn-1][0].Kind == stepEcho
	if recorded && echoesFirst && !strings.Contains(r.Reason, transcriptEvidence) {
		d.b.t.Errorf("send %q was not confirmed from the transcript: %s", text, r.Reason)
	}
	n := strconv.Itoa(turn)
	if err := os.WriteFile(filepath.Join(d.b.root, termProceed+n), nil, 0o600); err != nil {
		d.b.t.Error(err)
		return r, nil
	}
	deadline := time.Now().Add(waitLimit)
	for {
		status, err := os.ReadFile(filepath.Join(d.b.root, termSettled+n))
		if err == nil {
			d.shows(req, ref, fleet.Status(status))
			return r, nil
		}
		if time.Now().After(deadline) {
			d.b.t.Errorf("turn %s of the stand-in never settled: %v", n, err)
			return r, nil
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Close also asserts that the stand-in went with its session, while the server is
// still up: the cleanup's own check runs only after the server was stopped. A
// case has one session, so every stand-in must be gone.
func (d *termDriver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	ack, err := d.Driver.Close(ctx, req, ref)
	if err == nil {
		d.b.checkStandIns()
	}
	return ack, err
}

// shows waits until the driver reads the status off the screen: the multiplexer
// takes a program's output in its own time. It runs on a request's goroutine,
// so it can fail the case and not end it.
func (d *termDriver) shows(req fleet.Request, ref fleet.SessionRef, want fleet.Status) {
	deadline := time.Now().Add(waitLimit)
	for {
		st, err := d.Driver.State(context.Background(), req, ref)
		if err == nil && st.Status == want {
			return
		}
		if time.Now().After(deadline) {
			d.b.t.Errorf("the screen reads %q (%s, %v), never %q", st.Status, st.Evidence, err, want)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
