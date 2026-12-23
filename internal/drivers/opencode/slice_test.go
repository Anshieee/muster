//go:build !windows

package opencode

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/sessionslice/slicetest"
)

// muster #706: a runtime is started through the session slice when it can be,
// and exactly as before when it cannot. systemd-run is a stand-in (slicetest), so
// these run wherever there is a shell and start no scope.

func stubSlice(t *testing.T, mode slicetest.Mode) (*sessionslice.Launcher, slicetest.Stub) {
	t.Helper()
	stub := slicetest.New(t, mode)
	return sessionslice.New(sessionslice.DefaultName,
		sessionslice.WithGOOS("linux"), sessionslice.WithSystemdRun(stub.Path)), stub
}

func TestASessionsRuntimeStartsThroughTheSliceAsTheProcessItWas(t *testing.T) {
	slice, stub := stubSlice(t, slicetest.OK)
	d, _ := newIsolatedDriver(t, WithSessionSlice(slice))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})

	starts := stub.Starts()
	if len(starts) != 1 || !strings.Contains(starts[0], "--slice="+sessionslice.DefaultName) || !strings.Contains(starts[0], " serve --port ") {
		t.Fatalf("starts through systemd-run = %q, want one `serve` in the slice", starts)
	}
	known, _ := d.wasSeen(sess.ID)
	view := inside(t, d, sess.ID)
	pid := known.srv.proc.pid()
	if view.Pid != pid {
		t.Fatalf("the serving process is %d and the driver recorded %d: the wrap did not exec in place", view.Pid, pid)
	}
	if pgid, err := syscall.Getpgid(pid); err != nil || pgid != pid {
		t.Fatalf("process group of %d = %d (%v), want its own", pid, pgid, err)
	}
	for _, k := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "INVOCATION_ID"} {
		if v, ok := view.vars()[k]; ok {
			t.Errorf("the runtime was given %s=%q", k, v)
		}
	}
	for _, call := range stub.Calls() {
		if strings.Contains(call, known.srv.password) {
			t.Fatal("the server's credential is in an argument")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := d.Close(ctx, testReq, sess.SessionRef); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitGone(t, "the runtime", pid)
}

// A slice that turns every start down, or answers the probe wrongly, leaves the
// command exactly as it was.
func TestARefusedSliceStartsTheRuntimeAsBefore(t *testing.T) {
	plain, _ := newIsolatedDriver(t)
	without := inside(t, plain, mustCreate(t, plain, "k1", fleet.SessionSpec{}).ID)

	for name, mode := range map[string]slicetest.Mode{"refused": slicetest.Refuse, "expands": slicetest.Expand} {
		t.Run(name, func(t *testing.T) {
			slice, stub := stubSlice(t, mode)
			d, _ := newIsolatedDriver(t, WithSessionSlice(slice))
			view := inside(t, d, mustCreate(t, d, "k1", fleet.SessionSpec{}).ID)
			if starts := stub.Starts(); len(starts) != 0 {
				t.Fatalf("a runtime was started through a systemd-run that had failed its probe: %q", starts)
			}
			// The port is each start's own; every other argument must be the same.
			if a, b := withoutPort(view.Args), withoutPort(without.Args); !reflect.DeepEqual(a, b) {
				t.Fatalf("arguments differ from a start with no slice:\n got %q\nwant %q", a, b)
			}
		})
	}
}

func withoutPort(args []string) []string {
	out := append([]string(nil), args...)
	for i := 1; i < len(out); i++ {
		if out[i-1] == "--port" {
			out[i] = "N"
		}
	}
	return out
}

func TestASliceThatRefusesOnlyTheStartCostsTheSessionNothing(t *testing.T) {
	slice, stub := stubSlice(t, slicetest.LateRefuse)
	d, _ := newIsolatedDriver(t, WithSessionSlice(slice))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	if starts := stub.Starts(); len(starts) != startAttempts-1 {
		t.Fatalf("placed attempts = %d, want %d and then a plain one: %q", len(starts), startAttempts-1, starts)
	}
	if view := inside(t, d, sess.ID); view.Pid == 0 {
		t.Fatal("the session is not being served")
	}
}

// The slice goes outside the sandbox's launcher, and the launcher's refusal is
// still final and still carries its reason.
func TestTheSliceGoesOutsideTheSandboxLauncher(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	slice, stub := stubSlice(t, slicetest.OK)
	attempts := 0
	launch := func(int) ([]string, error) {
		attempts++
		return []string{exe, sandbox.LauncherArg, "--policy", "this is not a policy document", "--"}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = startServerPlaced(ctx, slice, wire1, "", exe, t.TempDir(), "muster", []string{"PATH=/usr/bin:/bin"}, launch)
	if !errors.Is(err, errLauncherRefused) || attempts != 1 {
		t.Fatalf("attempts = %d, err = %v; want one start, refused by the launcher", attempts, err)
	}
	starts := stub.Starts()
	if len(starts) != 1 || !strings.Contains(starts[0], "-u INVOCATION_ID -- "+exe+" "+sandbox.LauncherArg+" ") {
		t.Fatalf("want systemd-run, then env, then the launcher: %q", starts)
	}
}
