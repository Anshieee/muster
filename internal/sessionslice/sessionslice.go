// Package sessionslice starts session runtimes in one systemd slice of their own
// (muster #706).
//
// The control group a process lands in is decided when it is started, by whoever
// starts it. A service that starts its session runtimes directly keeps them in
// its own group, where they compete with it for the CPU and share any weight an
// operator gives the service. Starting each runtime through
// `systemd-run --user --scope --slice=<slice>` puts it, and everything it starts
// later, in a slice beside the service instead.
//
// `systemd-run --scope` execs the command in place, so the process id, the
// process group, the exit status and the signal that ended it reach the parent
// exactly as they would have. That is what lets a driver wrap a command it has
// already built and change nothing else about how it supervises it.
//
// Everything about `systemd-run` is here; a driver carries only call sites. A nil
// *Launcher means off, and every method is safe on it. Where a runtime cannot be
// placed it is started exactly as before: no session ever fails for a missing
// slice.
package sessionslice

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// EnvName is the setting that names the slice. Unset gives DefaultName; set
	// and empty turns placement off.
	EnvName = "FLEET_SESSION_SLICE"

	// DefaultName has no dash on purpose: systemd reads a dash in a slice name as
	// nesting, so "a-b.slice" sits inside "a.slice", and a low weight on the
	// inner one says nothing about how the two share the CPU with the service.
	DefaultName = "muster_sessions.slice"
)

// slicePattern is a slice name that nests nowhere: letters, digits, underscores.
var slicePattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}\.slice$`)

// reservedNames are slices systemd or a desktop already uses. Weighting one down
// would weigh down what is in it, which is not what naming it here meant.
var reservedNames = map[string]bool{
	"app": true, "session": true, "background": true, "user": true,
	"system": true, "machine": true, "init": true,
}

// ParseName reads the slice setting: raw is its value and set whether the
// environment carries it at all. name is the slice to use, or "" for off. note is
// empty unless the value was refused, and then says why; a bad value turns
// placement off rather than picking a name the operator did not ask for.
func ParseName(raw string, set bool) (name, note string) {
	if !set {
		return DefaultName, ""
	}
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", ""
	}
	if !slicePattern.MatchString(v) {
		return "", EnvName + " is not a usable slice name (letters, digits and underscores, ending in .slice; a dash would nest it), so session runtimes are not placed in a slice"
	}
	if reservedNames[strings.TrimSuffix(v, ".slice")] {
		return "", EnvName + " names a slice the system already uses, so session runtimes are not placed in a slice"
	}
	return v, ""
}

// The answers Check gives when a runtime cannot be placed. Fixed words: what
// systemd-run prints is not repeated, to a log or to a doctor report.
var (
	ErrNotLinux  = errors.New("slices exist on Linux only")
	ErrOff       = errors.New("placement in a slice is off")
	ErrMissing   = errors.New("systemd-run was not found")
	ErrVersion   = errors.New("this systemd-run's version could not be read")
	ErrRefused   = errors.New("systemd-run did not start a scope: it refused, or there is no user systemd manager to ask")
	ErrTimeout   = errors.New("systemd-run did not answer in time")
	ErrMisplaced = errors.New("a command started through systemd-run did not land in the slice")
	ErrAltered   = errors.New("a command started through systemd-run arrived with its arguments altered")
)

const (
	// probeBound is how long one probe, or the version read, may take.
	probeBound = 2 * time.Second

	// refusedHold is how long a failure is believed before asking again, so a
	// broken bus does not cost every start the probe bound. A timeout is held for
	// less: it is as likely to be a loaded machine as a broken one, and every
	// runtime started inside the hold starts outside the slice.
	refusedHold = 60 * time.Second
	timeoutHold = 10 * time.Second

	// probeLiteral is passed to the probe and must come back unchanged: a
	// systemd-run that expands its command line would rewrite a runtime's
	// arguments too.
	probeLiteral = "muster$$probe${HOME}"

	// probeScript prints the literal it was given and its own control group,
	// with builtins only: its PATH may be empty. It must hold neither "$$" nor
	// "${", which an expanding systemd-run would rewrite in the script itself.
	probeScript = `printf '%s\n' "$1"; while IFS= read -r l; do printf '%s\n' "$l"; done </proc/self/cgroup`
)

// The variables `systemd-run --user` finds the manager by, and the one it sets
// in what it starts.
const (
	envRuntimeDir = "XDG_RUNTIME_DIR"
	envBus        = "DBUS_SESSION_BUS_ADDRESS"
	envInvocation = "INVOCATION_ID"
)

// systemBinDirs are searched when PATH does not name a tool: a unit's own
// environment may carry no PATH at all, and `muster doctor` is run under it.
var systemBinDirs = []string{"/usr/bin", "/bin", "/usr/local/bin"}

// runFunc runs argv with env (nil inherits) and returns its standard output.
type runFunc func(ctx context.Context, env, argv []string) ([]byte, error)

// Launcher places commands in one slice. The zero value is not usable; New makes
// one. It is safe for concurrent use.
type Launcher struct {
	name string
	goos string

	systemdRun string // "" is looked up
	lookPath   func(string) (string, error)
	getenv     func(string) string
	runtimeDir func() string // the uid's default runtime directory, "" when absent
	now        func() time.Time
	run        runFunc
	logf       func(string, ...any)
	bound      time.Duration

	mu      sync.Mutex
	version int // 0 until read
	held    error
	heldTo  time.Time
	said    string // the last state logged, so each change is logged once
}

// Option configures a Launcher.
type Option func(*Launcher)

// WithGOOS overrides the platform, for a test.
func WithGOOS(goos string) Option { return func(l *Launcher) { l.goos = goos } }

// WithSystemdRun names the systemd-run to use instead of looking it up.
func WithSystemdRun(path string) Option { return func(l *Launcher) { l.systemdRun = path } }

// WithClock overrides the clock, for a test.
func WithClock(now func() time.Time) Option { return func(l *Launcher) { l.now = now } }

// WithBound overrides the probe bound, for a test.
func WithBound(d time.Duration) Option { return func(l *Launcher) { l.bound = d } }

// WithLogf receives one line each time it changes whether runtimes are placed.
func WithLogf(logf func(string, ...any)) Option { return func(l *Launcher) { l.logf = logf } }

// New returns the launcher for the slice name, or nil when name is empty (off).
// name is one ParseName accepted. Making one runs nothing.
func New(name string, opts ...Option) *Launcher {
	if name == "" {
		return nil
	}
	l := &Launcher{
		name:     name,
		goos:     runtime.GOOS,
		lookPath: exec.LookPath,
		getenv:   os.Getenv,
		now:      time.Now,
		run:      runCommand,
		bound:    probeBound,
		runtimeDir: func() string {
			dir := "/run/user/" + strconv.Itoa(os.Getuid())
			if st, err := os.Stat(dir); err == nil && st.IsDir() {
				return dir
			}
			return ""
		},
	}
	for _, o := range opts {
		o(l)
	}
	return l
}

// Name is the slice's unit name, "" when off.
func (l *Launcher) Name() string {
	if l == nil {
		return ""
	}
	return l.name
}

func runCommand(ctx context.Context, env, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = env
	// The probe's shell starts a child that can hold the pipe after the shell is
	// killed for the bound; without this the wait would outlast the bound.
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd.Output()
}

// Ready reports whether a runtime started now would be placed. It is asked before
// every start and a success is not remembered: the answer is measured by starting
// a real scope in the real slice, which costs a few milliseconds.
func (l *Launcher) Ready(ctx context.Context) bool { return l.Check(ctx) == nil }

// Check is Ready with the reason: nil, or one of this package's Err values.
func (l *Launcher) Check(ctx context.Context) error {
	if l == nil {
		return ErrOff
	}
	if l.goos != "linux" {
		return ErrNotLinux
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held != nil && l.now().Before(l.heldTo) {
		return l.held
	}
	err := l.measure(ctx)
	if err != nil && ctx.Err() != nil {
		// The caller gave up. That says nothing about systemd-run, and holding it
		// would start the next runtime outside the slice for nothing.
		return err
	}
	l.held = nil
	if err != nil {
		hold := refusedHold
		if errors.Is(err, ErrTimeout) {
			hold = timeoutHold
		}
		l.held, l.heldTo = err, l.now().Add(hold)
	}
	l.say(err)
	return err
}

// say logs a change of state once. Called with mu held.
func (l *Launcher) say(err error) {
	state := "session runtimes start in " + l.name
	if err != nil {
		state = "session runtimes start outside " + l.name + ", as if it were off: " + err.Error()
	}
	if state == l.said {
		return
	}
	l.said = state
	if l.logf != nil {
		l.logf("%s", state)
	}
}

// measure reads the version once and starts a probe scope. Called with mu held.
func (l *Launcher) measure(ctx context.Context) error {
	sr := l.find(l.systemdRun, "systemd-run")
	if sr == "" {
		return ErrMissing
	}
	mctx, cancel := context.WithTimeout(ctx, l.bound)
	defer cancel()
	env := l.busEnv()
	if l.version == 0 {
		out, err := l.run(mctx, env, []string{sr, "--version"})
		if err != nil {
			if mctx.Err() != nil {
				return ErrTimeout
			}
			return ErrVersion
		}
		v, ok := parseVersion(string(out))
		if !ok {
			return ErrVersion
		}
		l.version = v
	}
	// systemd-run looks a bare name up on PATH, and a caller's may be empty.
	sh := l.find("", "sh")
	if sh == "" {
		sh = "sh"
	}
	argv := append(l.scopeArgs(sr, "muster slice probe"), sh, "-c", probeScript, "sh", probeLiteral)
	out, err := l.run(mctx, env, argv)
	if err != nil {
		if mctx.Err() != nil {
			return ErrTimeout
		}
		return ErrRefused
	}
	literal, groups, _ := strings.Cut(string(out), "\n")
	if literal != probeLiteral {
		return ErrAltered
	}
	if !inSlice(groups, l.name) {
		return ErrMisplaced
	}
	return nil
}

// inSlice reports whether a /proc/<pid>/cgroup text names a group inside slice.
func inSlice(cgroup, slice string) bool {
	for _, line := range strings.Split(cgroup, "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			return strings.Contains(rest+"/", "/"+slice+"/")
		}
	}
	return false
}

// parseVersion reads the major version from `systemd-run --version`, whose first
// line is "systemd 255 (255.4-1ubuntu8)".
func parseVersion(out string) (int, bool) {
	line, _, _ := strings.Cut(out, "\n")
	f := strings.Fields(line)
	if len(f) < 2 || f[0] != "systemd" {
		return 0, false
	}
	digits := f[1]
	if i := strings.IndexFunc(digits, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		digits = digits[:i]
	}
	v, err := strconv.Atoi(digits)
	return v, err == nil && v > 0
}

// scopeArgs is the systemd-run command up to and including "--".
//
// From 254 systemd-run expands variables in the command it is given, so it is
// told not to. OOMPolicy=continue (253 and later take it on a scope) keeps a
// scope running when the kernel kills one process in it for memory: by default
// systemd ends the whole scope, so one tool killed for memory would end the
// runtime that ran it, or the terminal server and every session on it.
func (l *Launcher) scopeArgs(systemdRun, description string) []string {
	argv := []string{systemdRun, "--user", "--scope", "--quiet", "--collect"}
	if l.version >= 254 {
		argv = append(argv, "--expand-environment=no")
	}
	if l.version >= 253 {
		argv = append(argv, "-p", "OOMPolicy=continue")
	}
	return append(argv, "--slice="+l.name, "--description="+description, "--")
}

// find returns the path of a tool: the one named, else on PATH, else in the
// standard system directories. "" when there is none.
func (l *Launcher) find(named, tool string) string {
	if named != "" {
		if isExecutable(named) {
			return named
		}
		return ""
	}
	if p, err := l.lookPath(tool); err == nil {
		return p
	}
	for _, dir := range systemBinDirs {
		if p := filepath.Join(dir, tool); isExecutable(p) {
			return p
		}
	}
	return ""
}

func isExecutable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0
}

// busEnv is the environment systemd-run is run with: nil (inherit) unless neither
// variable that names the user manager is set, in which case the uid's default
// runtime directory is added.
func (l *Launcher) busEnv() []string {
	if l.getenv(envRuntimeDir) != "" || l.getenv(envBus) != "" {
		return nil
	}
	dir := l.runtimeDir()
	if dir == "" {
		return nil
	}
	return append(os.Environ(), envRuntimeDir+"="+dir)
}

// ManagerCommand is `systemctl` run the way the launcher runs systemd-run: found
// without a PATH, and told where the user manager is when this process's
// environment does not say. `muster doctor` is run under the unit's own
// variables, which hold neither. Nil when there is no systemctl.
func ManagerCommand(ctx context.Context, args ...string) *exec.Cmd {
	l := New(DefaultName)
	path := l.find("", "systemctl")
	if path == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = l.busEnv()
	return cmd
}

// Prefix is what goes in front of a command that inherits this process's
// environment, so that it starts in the slice. Empty when off, or before a Ready
// that read the version.
func (l *Launcher) Prefix(description string) []string {
	sr, ok := l.usable()
	if !ok {
		return nil
	}
	argv := l.scopeArgs(sr, description)
	if l.getenv(envRuntimeDir) == "" && l.getenv(envBus) == "" {
		if dir, env := l.runtimeDir(), l.find("", "env"); dir != "" && env != "" {
			argv = append([]string{env, envRuntimeDir + "=" + dir}, argv...)
		}
	}
	return argv
}

// usable is the systemd-run to use, when Ready has read its version.
func (l *Launcher) usable() (string, bool) {
	if l == nil || l.goos != "linux" {
		return "", false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.version == 0 {
		return "", false
	}
	sr := l.find(l.systemdRun, "systemd-run")
	return sr, sr != ""
}

// Wrap rewrites a finished command so that it starts in the slice, and reports
// whether it did. It changes nothing and returns false when off, when Ready has
// not succeeded in reading the version, or when the program could not be started
// anyway: a missing binary then fails the way it always has.
//
// cmd.Env is the whole of the child's environment and stays so. systemd-run needs
// to find the user manager, so the service's own bus variables are added for it,
// and `env` takes them out again (with the INVOCATION_ID systemd-run sets) before
// the program runs. One the built environment already names is given back its
// value.
func (l *Launcher) Wrap(cmd *exec.Cmd, description string) bool {
	sr, ok := l.usable()
	if !ok || cmd == nil || cmd.Err != nil || cmd.Env == nil || len(cmd.Args) == 0 {
		return false
	}
	env := l.find("", "env")
	if env == "" || !runnable(cmd) || strings.Contains(cmd.Path, "=") {
		return false
	}

	built := map[string]string{}
	for _, kv := range cmd.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			built[k] = v
		}
	}
	strip, restore := []string{env}, []string{}
	for _, k := range []string{envRuntimeDir, envBus, envInvocation} {
		if v, ok := built[k]; ok {
			restore = append(restore, k+"="+v)
		} else {
			strip = append(strip, "-u", k)
		}
	}
	forSystemd := append([]string(nil), cmd.Env...)
	for _, k := range []string{envRuntimeDir, envBus} {
		if v := l.getenv(k); v != "" {
			forSystemd = append(forSystemd, k+"="+v) // the last of a repeated key wins
		}
	}
	if l.getenv(envRuntimeDir) == "" && l.getenv(envBus) == "" {
		if dir := l.runtimeDir(); dir != "" {
			forSystemd = append(forSystemd, envRuntimeDir+"="+dir)
		}
	}

	argv := append(l.scopeArgs(sr, description), strip...)
	argv = append(argv, "--")
	argv = append(argv, restore...)
	argv = append(argv, cmd.Path)
	argv = append(argv, cmd.Args[1:]...)

	cmd.Path, cmd.Args, cmd.Env = sr, argv, forSystemd
	return true
}

// runnable reports whether cmd's program is there to be run, resolved the way the
// start would resolve it.
func runnable(cmd *exec.Cmd) bool {
	path := cmd.Path
	if !filepath.IsAbs(path) && cmd.Dir != "" {
		path = filepath.Join(cmd.Dir, path)
	}
	return isExecutable(path)
}
