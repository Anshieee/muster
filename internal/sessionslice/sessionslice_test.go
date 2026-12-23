package sessionslice

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/sessionslice/slicetest"
)

func TestParseName(t *testing.T) {
	for _, c := range []struct {
		raw      string
		set      bool
		name     string
		wantNote bool
	}{
		{"", false, DefaultName, false},
		{"", true, "", false},
		{"  ", true, "", false},
		{"work_1.slice", true, "work_1.slice", false},
		{"muster-sessions.slice", true, "", true},
		{"a/b.slice", true, "", true},
		{"a\nb.slice", true, "", true},
		{"nosuffix", true, "", true},
		{strings.Repeat("a", 65) + ".slice", true, "", true},
		{"app.slice", true, "", true},
		{"session.slice", true, "", true},
		{"background.slice", true, "", true},
		{"user.slice", true, "", true},
		{"system.slice", true, "", true},
		{"machine.slice", true, "", true},
		{"init.slice", true, "", true},
	} {
		name, note := ParseName(c.raw, c.set)
		if name != c.name || (note != "") != c.wantNote {
			t.Errorf("ParseName(%q, %v) = %q, note %q; want %q, a note: %v", c.raw, c.set, name, note, c.name, c.wantNote)
		}
	}
	if strings.Contains(DefaultName, "-") {
		t.Errorf("the default name %q holds a dash, which nests the slice", DefaultName)
	}
}

func testLauncher(stub slicetest.Stub, opts ...Option) *Launcher {
	l := New(DefaultName, append([]Option{WithGOOS("linux"), WithSystemdRun(stub.Path)}, opts...)...)
	l.getenv = func(k string) string {
		return map[string]string{envRuntimeDir: "/run/test", envBus: "unix:path=/run/test/bus"}[k]
	}
	return l
}

func TestOffAndOtherPlatformsRunNothing(t *testing.T) {
	var off *Launcher
	if New("") != nil {
		t.Fatal("an empty name made a launcher")
	}
	cmd := exec.Command("true")
	cmd.Env = []string{}
	if off.Ready(context.Background()) || off.Wrap(cmd, "d") || off.Prefix("d") != nil || off.Name() != "" {
		t.Fatal("a nil launcher did something")
	}
	stub := slicetest.New(t, slicetest.OK)
	mac := New(DefaultName, WithGOOS("darwin"), WithSystemdRun(stub.Path))
	if err := mac.Check(context.Background()); !errors.Is(err, ErrNotLinux) {
		t.Fatalf("Check on darwin = %v, want ErrNotLinux", err)
	}
	if calls := stub.Calls(); calls != nil {
		t.Fatalf("systemd-run was run on darwin: %q", calls)
	}
}

func TestFlagsByVersion(t *testing.T) {
	const expand, oom = "--expand-environment=no", "OOMPolicy=continue"
	for _, c := range []struct {
		version   string
		ready     bool
		hasExpand bool
		hasOOM    bool
	}{
		{"systemd 252 (252.1)", true, false, false},
		{"systemd 253 (253.4)", true, false, true},
		{"systemd 254 (254.2)", true, true, true},
		{"systemd 259 (259.9-0ubuntu0.1)", true, true, true},
		{"systemd 256~rc3", true, true, true},
		{"something else", false, false, false},
	} {
		stub := slicetest.NewVersion(t, slicetest.OK, c.version)
		l := testLauncher(stub)
		err := l.Check(context.Background())
		if (err == nil) != c.ready {
			t.Errorf("%q: Check = %v, want ready %v", c.version, err, c.ready)
			continue
		}
		if !c.ready {
			if !errors.Is(err, ErrVersion) || l.Prefix("d") != nil {
				t.Errorf("%q: err %v, prefix %q; want ErrVersion and none", c.version, err, l.Prefix("d"))
			}
			continue
		}
		p := strings.Join(l.Prefix("d"), " ")
		if strings.Contains(p, expand) != c.hasExpand || strings.Contains(p, oom) != c.hasOOM {
			t.Errorf("%q: prefix %q; want expand %v, oom %v", c.version, p, c.hasExpand, c.hasOOM)
		}
	}
}

func TestProbeFailures(t *testing.T) {
	for name, c := range map[string]struct {
		mode slicetest.Mode
		want error
	}{
		"refused": {slicetest.Refuse, ErrRefused},
		"expands": {slicetest.Expand, ErrAltered},
		"hangs":   {slicetest.Hang, ErrTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			stub := slicetest.New(t, c.mode)
			l := testLauncher(stub, WithBound(time.Second))
			began := time.Now()
			if err := l.Check(context.Background()); !errors.Is(err, c.want) {
				t.Fatalf("Check = %v, want %v", err, c.want)
			}
			if took := time.Since(began); took > 5*time.Second {
				t.Fatalf("the probe took %s, beyond its bound", took)
			}
		})
	}
	missing := New(DefaultName, WithGOOS("linux"), WithSystemdRun(filepath.Join(t.TempDir(), "no-such")))
	if err := missing.Check(context.Background()); !errors.Is(err, ErrMissing) {
		t.Fatalf("Check with no systemd-run = %v, want ErrMissing", err)
	}
}

func TestInSlice(t *testing.T) {
	for text, want := range map[string]bool{
		"0::/user.slice/muster_sessions.slice/run-1.scope\n":     true,
		"0::/user.slice/muster_sessions.slice\n":                 true,
		"0::/user.slice/app.slice/muster.service\n":              false,
		"0::/user.slice/xmuster_sessions.slice/run-1.scope\n":    false,
		"1:name=systemd:/muster_sessions.slice\n0::/app.slice\n": false,
		"": false,
	} {
		if got := inSlice(text, DefaultName); got != want {
			t.Errorf("inSlice(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestAFailureIsHeldAndASuccessIsNot(t *testing.T) {
	now := time.Unix(1000, 0)
	var said []string
	clock := WithClock(func() time.Time { return now })
	logf := WithLogf(func(format string, args ...any) { said = append(said, args[0].(string)) })

	refused := slicetest.New(t, slicetest.Refuse)
	l := testLauncher(refused, clock, logf)
	l.Ready(context.Background())
	after := len(refused.Calls())
	now = now.Add(refusedHold - time.Second)
	l.Ready(context.Background())
	if got := len(refused.Calls()); got != after {
		t.Fatalf("a refusal was asked again inside the hold: %d calls, then %d", after, got)
	}
	now = now.Add(2 * time.Second)
	l.Ready(context.Background())
	if got := len(refused.Calls()); got <= after {
		t.Fatalf("a refusal was not asked again after the hold: still %d calls", got)
	}
	if len(said) != 1 {
		t.Fatalf("the same state was logged %d times: %q", len(said), said)
	}

	// The same launcher, once systemd-run answers, says so once.
	l.systemdRun = slicetest.New(t, slicetest.OK).Path
	now = now.Add(refusedHold)
	l.Ready(context.Background())
	l.Ready(context.Background())
	if len(said) != 2 {
		t.Fatalf("lines logged = %q, want one per change of state", said)
	}

	ok := slicetest.New(t, slicetest.OK)
	good := testLauncher(ok, clock)
	good.Ready(context.Background())
	first := len(ok.Calls())
	good.Ready(context.Background())
	if got := len(ok.Calls()); got != first+1 {
		t.Fatalf("a success was remembered: %d calls after the second ask, want %d", got, first+1)
	}
}

func TestATimeoutIsHeldForLessAndACancelledCallerNotAtAll(t *testing.T) {
	now := time.Unix(1000, 0)
	hang := slicetest.New(t, slicetest.Hang)
	l := testLauncher(hang, WithClock(func() time.Time { return now }), WithBound(500*time.Millisecond))

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	l.Ready(gone)
	if l.held != nil {
		t.Fatalf("a cancelled caller left a failure held: %v", l.held)
	}

	if err := l.Check(context.Background()); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Check = %v, want ErrTimeout", err)
	}
	if held := l.heldTo.Sub(now); held != timeoutHold || timeoutHold >= refusedHold {
		t.Fatalf("a timeout is held for %s, want %s, under the %s of a refusal", held, timeoutHold, refusedHold)
	}
}

// wrapped builds a command with a built environment and wraps it through a
// stand-in that has passed its probe.
func wrapped(t *testing.T, env []string, name string, args ...string) (*Launcher, *exec.Cmd) {
	t.Helper()
	l := testLauncher(slicetest.New(t, slicetest.OK))
	if err := l.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(name, args...)
	cmd.Env = env
	if !l.Wrap(cmd, "a runtime") {
		t.Fatal("Wrap declined")
	}
	return l, cmd
}

func TestWrapArguments(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	l, cmd := wrapped(t, []string{"A=1"}, sh, "-c", "true", "$$", "${HOME}")
	envBin := l.find("", "env")
	want := []string{
		l.systemdRun, "--user", "--scope", "--quiet", "--collect", "--expand-environment=no", "-p", "OOMPolicy=continue",
		"--slice=" + DefaultName, "--description=a runtime", "--",
		envBin, "-u", envRuntimeDir, "-u", envBus, "-u", envInvocation, "--",
		sh, "-c", "true", "$$", "${HOME}",
	}
	if !reflect.DeepEqual(cmd.Args, want) {
		t.Fatalf("argv:\n got %q\nwant %q", cmd.Args, want)
	}
	if cmd.Path != l.systemdRun {
		t.Fatalf("Path = %q, want the systemd-run", cmd.Path)
	}
}

func TestTheChildSeesOnlyItsBuiltEnvironment(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	seen := func(built []string) map[string]string {
		_, cmd := wrapped(t, built, sh, "-c", "env")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				got[k] = v
			}
		}
		return got
	}
	got := seen([]string{"PATH=/usr/bin:/bin", "A=1"})
	for _, k := range []string{envRuntimeDir, envBus, envInvocation} {
		if v, ok := got[k]; ok {
			t.Errorf("the child was given %s=%q, which its built environment does not name", k, v)
		}
	}
	if got["A"] != "1" {
		t.Errorf("the built environment was lost: %v", got)
	}
	got = seen([]string{"PATH=/usr/bin:/bin", envRuntimeDir + "=/the/sessions/own"})
	if got[envRuntimeDir] != "/the/sessions/own" {
		t.Errorf("%s = %q, want the value the built environment set", envRuntimeDir, got[envRuntimeDir])
	}
	if _, ok := got[envBus]; ok {
		t.Errorf("the child was given %s", envBus)
	}
}

func TestWrapLeavesACommandThatCannotStartAlone(t *testing.T) {
	l := testLauncher(slicetest.New(t, slicetest.OK))
	if err := l.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	notExec := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(notExec, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, cmd := range map[string]*exec.Cmd{
		"not on PATH":    exec.Command("muster-no-such-program"),
		"no such file":   exec.Command(filepath.Join(t.TempDir(), "gone")),
		"not executable": exec.Command(notExec),
	} {
		cmd.Env = []string{"A=1"}
		path, args := cmd.Path, append([]string(nil), cmd.Args...)
		if l.Wrap(cmd, "d") {
			t.Errorf("%s: wrapped", name)
		}
		if cmd.Path != path || !reflect.DeepEqual(cmd.Args, args) || !reflect.DeepEqual(cmd.Env, []string{"A=1"}) {
			t.Errorf("%s: the command was changed: %q %q %q", name, cmd.Path, cmd.Args, cmd.Env)
		}
	}
}

// With neither bus variable in the service's environment (a unit's own, which
// is what `muster doctor` is run under), the uid's runtime directory is used.
func TestNoBusVariablesUsesTheDefaultRuntimeDirectory(t *testing.T) {
	stub := slicetest.New(t, slicetest.OK)
	l := testLauncher(stub)
	l.getenv = func(string) string { return "" }
	l.runtimeDir = func() string { return "/run/user/test" }
	if env := l.busEnv(); len(env) == 0 || env[len(env)-1] != envRuntimeDir+"=/run/user/test" {
		t.Fatalf("busEnv did not add the runtime directory")
	}
	if err := l.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := l.Prefix("d")
	if len(p) < 2 || filepath.Base(p[0]) != "env" || p[1] != envRuntimeDir+"=/run/user/test" {
		t.Fatalf("Prefix = %q, want it to start with env %s=…", p, envRuntimeDir)
	}
	if runtime.GOOS != "windows" {
		cmd := exec.Command("sh", "-c", "true")
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		if !l.Wrap(cmd, "d") || cmd.Env[len(cmd.Env)-1] != envRuntimeDir+"=/run/user/test" {
			t.Fatalf("Wrap did not give systemd-run the runtime directory: %q", cmd.Env)
		}
	}
}
