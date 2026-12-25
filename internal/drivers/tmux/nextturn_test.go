package tmux

// muster #749: the hooks a session is started with, and what a waiting message
// is refused for.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
)

const testHookExe = "/opt/muster it/muster"

// hookCommands is every command the settings file runs for event.
func hookCommands(t *testing.T, path, event string) []string {
	t.Helper()
	var doc struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(readAgentFile(t, path)), &doc); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	var out []string
	for _, group := range doc.Hooks[event] {
		for _, h := range group.Hooks {
			out = append(out, h.Command)
		}
	}
	return out
}

func TestNextTurn_TheHooksJoinTheOneSettingsFileAndKeepWhatIsThere(t *testing.T) {
	for _, relay := range []bool{false, true} {
		f := twoSessions()
		d, _ := relayDriver(t, f, testRelayExe, relay, WithNextTurnHook(testHookExe))
		if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
			Name: "waits", Cwd: "/work/x", PermissionMode: fleet.PermissionModeBypass,
			Settings: json.RawMessage(`{"hooks":{"Stop":[{"matcher":"Bash","hooks":[{"type":"command","command":"their-hook"}]}]}}`),
		}); err != nil {
			t.Fatalf("relay=%v: %v", relay, err)
		}
		got := settingsArgs(agentArgv(newSessionArgv(f)))
		if len(got) != 1 {
			t.Fatalf("relay=%v: --settings given %d times: %v", relay, len(got), got)
		}
		for _, event := range nextTurnHookEvents {
			cmds := hookCommands(t, got[0], event)
			if len(cmds) == 0 || !strings.Contains(cmds[len(cmds)-1], "next-turn-hook --dir") ||
				!strings.HasPrefix(cmds[len(cmds)-1], "'"+testHookExe+"'") || !strings.HasSuffix(cmds[len(cmds)-1], "; test $? -ne 10 || exit 2") {
				t.Errorf("relay=%v %s: %q", relay, event, cmds)
			}
		}
		if cmds := hookCommands(t, got[0], "Stop"); len(cmds) != 2 || cmds[0] != "their-hook" {
			t.Errorf("relay=%v: the create's own hook was not kept first: %q", relay, cmds)
		}
		if relay && readRelaySettings(t, got[0])["statusLine"] == nil {
			t.Errorf("the relay's status line is gone")
		}
	}
}

func TestNextTurn_WithoutABinaryNothingChangesAndAMessageIsRefused(t *testing.T) {
	f := twoSessions()
	d, _ := specDriver(t, f)
	if d.Capabilities().DeliversNextTurn {
		t.Fatal("declared without a binary for the hooks")
	}
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Name: "plain", Cwd: "/work/x"}); err != nil {
		t.Fatal(err)
	}
	if got := settingsArgs(agentArgv(newSessionArgv(f))); len(got) != 0 {
		t.Errorf("--settings = %v", got)
	}
	_, refusal, err := d.NextTurnCheck(context.Background(), fleet.SessionRef{ID: "beta"})
	if err != nil || refusal == "" {
		t.Errorf("check = %q %v", refusal, err)
	}
}

func TestNextTurn_OnlyASessionWhoseHooksRanTakesAMessageAndARenameKeepsIt(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	d, _ := specDriver(t, f, WithNextTurnHook(testHookExe))
	ref := func(id string) fleet.SessionRef { return fleet.SessionRef{ID: id} }

	if _, refusal, err := d.NextTurnCheck(ctx, ref("beta")); err != nil || !strings.Contains(refusal, "without the hook") {
		t.Errorf("a session this driver did not start: %q %v", refusal, err)
	}
	if _, _, err := d.NextTurnCheck(ctx, ref("nobody")); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("no such session: %v", err)
	}

	// The directory a create makes, for a session the listing has.
	dir := filepath.Join(d.nextTurnRoot(), "n-1")
	spool := nextturn.Spool{Dir: dir}
	if err := spool.Prepare(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, nextTurnSessionFile), []byte("beta"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, refusal, _ := d.NextTurnCheck(ctx, ref("beta")); !strings.Contains(refusal, "has not run") {
		t.Errorf("before any hook ran: %q", refusal)
	}
	spool.Hook(nextturn.HookInput{Event: "SessionStart"}, time.Now())
	target, refusal, err := d.NextTurnCheck(ctx, ref("beta"))
	if err != nil || refusal != "" || target.MaxChars != nextturn.MaxMessageChars || target.Instance != "n-1" {
		t.Fatalf("check = %+v %q %v", target, refusal, err)
	}

	msg := driver.NextTurnMessage{ID: "h1", Seq: 1, Instance: "n-1", Text: "[from: x]\nhello", ExpiresAt: time.Now().Add(time.Hour)}
	if err := d.StageNextTurn(ctx, ref("beta"), msg); err != nil {
		t.Fatal(err)
	}
	d.renameNextTurn("beta", "gamma")
	if len(d.nextTurnDirs("beta")) != 0 || len(d.nextTurnDirs("gamma")) != 1 {
		t.Fatal("the directory did not follow the rename")
	}
	if spool.Waiting() != 1 {
		t.Fatalf("waiting = %d", spool.Waiting())
	}
	// Nothing is taken back, or given, for a run under another name or for a
	// name that is no directory of this driver's.
	if d.WithdrawNextTurn(ref("beta"), "n-1", "h1") || d.WithdrawNextTurn(ref("gamma"), "../n-1", "h1") {
		t.Fatal("withdrawn by a name that is not this run's")
	}
	if err := d.StageNextTurn(ctx, ref("beta"), msg); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("staged for the old name: %v", err)
	}
	if !d.WithdrawNextTurn(ref("gamma"), "n-1", "h1") || spool.Waiting() != 0 {
		t.Fatal("not withdrawn")
	}
	if _, err := d.NextTurnPoll(ctx, ref("gamma"), "n-1"); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("a session the listing does not have: %v", err)
	}
	d.dropNextTurn("gamma")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the directory outlived its session: %v", err)
	}
}

// A run that ended with something still to be read is kept for the service, and
// is given nothing more.
func TestNextTurn_ADirectoryWithSomethingLeftIsRetiredNotRemoved(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	d, _ := specDriver(t, f, WithNextTurnHook(testHookExe))
	dir := filepath.Join(d.nextTurnRoot(), "n-1")
	spool := nextturn.Spool{Dir: dir}
	if err := spool.Prepare(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, nextTurnSessionFile), []byte("beta"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := spool.Stage(nextturn.Message{ID: "h1", Seq: 1, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	d.dropNextTurn("beta")
	if len(d.nextTurnDirs("beta")) != 0 || !nextTurnRetired(dir) {
		t.Fatal("not retired")
	}
	err := d.StageNextTurn(ctx, fleet.SessionRef{ID: "beta"}, driver.NextTurnMessage{ID: "h2", Instance: "n-1", Text: "y"})
	if !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("a retired run was given a message: %v", err)
	}
	if !d.WithdrawNextTurn(fleet.SessionRef{ID: "beta"}, "n-1", "h1") {
		t.Error("what it still held cannot be taken back")
	}
}

// The hook answers 2, the engine's way of handing text to the model, only for
// the status the binary keeps for that.
func TestNextTurn_OnlyTheHandoverStatusBecomesTwo(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "it's the hook")
	for status, want := range map[int]int{0: 0, 1: 0, 2: 0, 127: 0, nextturn.HandoverExit: 2} {
		if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit "+strconv.Itoa(status)+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := exec.Command("/bin/sh", "-c", nextTurnCommand(exe, "/nowhere")).Run()
		got := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			got = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("binary exit %d: hook exit %d, want %d", status, got, want)
		}
	}
}

// A sandboxed session writes the box of its own directory and nothing else of
// it: whose the directory is, and its launch settings, are the service's.
func TestNextTurn_TheSandboxGrantWritesTheBoxAlone(t *testing.T) {
	out := withNextTurnGrant(&fleet.SandboxSpec{}, "/opt/muster", "/state/nextturn/n-1")
	if !reflect.DeepEqual(out.ReadPaths, []fleet.AbsolutePath{"/opt/muster", "/state/nextturn/n-1"}) ||
		!reflect.DeepEqual(out.WritePaths, []fleet.AbsolutePath{"/state/nextturn/n-1/box"}) {
		t.Errorf("read %v, write %v", out.ReadPaths, out.WritePaths)
	}
}
