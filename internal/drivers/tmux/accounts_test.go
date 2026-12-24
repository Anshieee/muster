package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
)

// muster #790: a session on an account folder is prepared, confined to that
// folder and read like any other. The host, the login shell and the multiplexer
// are fakes; the folders and state files are real.

func newAccountEnv(t *testing.T) (*sandboxEnv, string) {
	t.Helper()
	return newAccountEnvAt(t, func(string) string { return "" })
}

// newAccountEnvAt is newAccountEnv with the account folders where rootFor puts
// them, given the default configuration folder; "" keeps them under the state
// directory.
func newAccountEnvAt(t *testing.T, rootFor func(cfg string) string) (*sandboxEnv, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege on Windows")
	}
	var cfg string
	e := newSandboxEnv(t, func(d *Driver) {
		// The sandbox env sets the record root just before the extras.
		cfg = filepath.Dir(d.conversations.root)
		WithProcessSessionsRoot(filepath.Join(cfg, "sessions"))(d)
		WithAccountFolders(AccountFolderOptions{Root: rootFor(cfg)})(d)
	})
	for path, body := range map[string]string{
		filepath.Join(cfg, ".credentials.json"):   `{}`,
		filepath.Join(cfg, "settings.json"):       `{}`,
		filepath.Join(e.home, ".claude.json"):     `{"hasCompletedOnboarding":true,"projects":{"` + e.cwd + `":{"hasTrustDialogAccepted":true}}}`,
		filepath.Join(cfg, "projects", ".marker"): ``,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root := rootFor(cfg)
	if root == "" {
		root = filepath.Join(filepath.Dir(e.root), "accounts")
	}
	return e, filepath.Join(root, "work")
}

func createOn(e *sandboxEnv, key, name, dir string, sb *fleet.SandboxSpec) (fleet.Session, error) {
	return e.d.Create(context.Background(), testCaller, key, fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: name, Sandbox: sb,
		Env: map[string]string{configDirVar: dir},
	})
}

func TestCreateOnAnAccountFolderPreparesItAndGrantsNoOther(t *testing.T) {
	e, work := newAccountEnv(t)
	if _, err := createOn(e, "k1", "gamma", work, &fleet.SandboxSpec{}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"projects", "sessions", "settings.json"} {
		if _, err := os.Readlink(filepath.Join(work, n)); err != nil {
			t.Errorf("%s is not linked: %v", n, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(work, ".claude.json"))
	if err != nil || !strings.Contains(string(b), "hasTrustDialogAccepted") {
		t.Errorf("state file = %s, %v; want the copy with the folder's trust", b, err)
	}

	st := e.d.sandboxStateFor("gamma")
	if st == nil {
		t.Fatal("no sandbox state")
	}
	var read, write []string
	for _, p := range st.ReadPaths {
		read = append(read, string(p))
	}
	for _, p := range st.WritePaths {
		write = append(write, string(p))
	}
	for _, want := range []string{
		filepath.Join(work, ".credentials.json"),
		filepath.Join(work, ".claude.json"),
		filepath.Join(e.cfg, "settings.json"), // what the link leads to
	} {
		if !slices.Contains(read, want) {
			t.Errorf("read paths miss %s: %v", want, read)
		}
	}
	for _, not := range []string{
		filepath.Join(e.cfg, ".credentials.json"),
		filepath.Join(e.home, ".claude.json"),
	} {
		if slices.Contains(read, not) {
			t.Errorf("a session on an account folder may read %s", not)
		}
	}
	transcripts := filepath.Join(e.cfg, "projects", recordDirFor(e.cwd))
	if !slices.Contains(write, transcripts) {
		t.Errorf("write paths = %v, want the transcript directory %s", write, transcripts)
	}
}

// The per-process record a session writes into its own folder is the one the
// driver reads.
func TestProcessRecordWrittenThroughAnAccountFolderIsRead(t *testing.T) {
	e, work := newAccountEnv(t)
	if _, err := createOn(e, "k1", "gamma", work, nil); err != nil {
		t.Fatal(err)
	}
	rec := `{"pid":4242,"sessionId":"11111111-2222-3333-4444-555555555555","cwd":"` + e.cwd + `","procStart":"Thu Sep 24 07:38:57 2026"}`
	if err := os.WriteFile(filepath.Join(work, "sessions", "4242.json"), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	got, why := e.d.processRecordFor(4242, e.cwd)
	if why != "" || got.SessionID == "" {
		t.Fatalf("processRecordFor = %+v, %q", got, why)
	}
}

// The machine's sessionEnv reaches the same path as the create's own env: it is
// merged before the folder is looked for.
func TestCreateOnAnAccountFolderNamedBySessionEnvPreparesIt(t *testing.T) {
	e, work := newAccountEnv(t)
	named := filepath.Join(t.TempDir(), "config-dir")
	if err := os.WriteFile(named, []byte(work), 0o600); err != nil {
		t.Fatal(err)
	}
	WithSessionEnv([]SessionEnvEntry{{Name: configDirVar, FromFile: named, Required: true}})(e.d)
	if _, err := e.create("k1", "gamma", &fleet.SandboxSpec{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Readlink(filepath.Join(work, "projects")); err != nil {
		t.Errorf("the folder was not prepared: %v", err)
	}
	for _, p := range e.d.sandboxStateFor("gamma").ReadPaths {
		if string(p) == filepath.Join(e.cfg, ".credentials.json") {
			t.Error("a session on an account folder may read the default sign-in")
		}
	}
}

func TestCreateRefusesAnUnusableAccountFolderBeforeStarting(t *testing.T) {
	e, work := newAccountEnv(t)
	for key, dir := range map[string]string{"k1": filepath.Join(work, "deeper"), "k2": filepath.Dir(work)} {
		_, err := createOn(e, key, "gamma-"+key, dir, nil)
		var fe *fleet.Error
		if !errors.As(err, &fe) || fe.Kind != fleet.ErrorInvalid {
			t.Errorf("Create on %s = %v, want invalid", dir, err)
		}
	}
	// One the folder cannot be prepared for is refused too, and its key is free.
	if err := os.MkdirAll(filepath.Join(work, "projects", "own"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := createOn(e, "k3", "gamma", work, nil); err == nil {
		t.Error("a folder with its own transcripts was accepted")
	}
	if n := countCalls(e.f, "new-session"); n != 0 {
		t.Errorf("refused creates started %d sessions", n)
	}
	if err := os.RemoveAll(filepath.Join(work, "projects")); err != nil {
		t.Fatal(err)
	}
	if _, err := createOn(e, "k3", "gamma", work, nil); err != nil {
		t.Errorf("the key of a refused create cannot be used again: %v", err)
	}
}

func TestSandboxGrantCannotReachAnotherAccount(t *testing.T) {
	e, work := newAccountEnv(t)
	other := filepath.Join(filepath.Dir(work), "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		dir  string // the session's folder, "" for the default
		read string
	}{
		{work, other},
		{work, filepath.Dir(work)},
		{"", work},
	} {
		sb := &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{fleet.AbsolutePath(c.read)}}
		key := "k" + intToStr(i)
		var err error
		if c.dir == "" {
			_, err = e.create(key, "s"+key, sb)
		} else {
			_, err = createOn(e, key, "s"+key, c.dir, sb)
		}
		var fe *fleet.Error
		if !errors.As(err, &fe) || !strings.Contains(fe.Message, "account") {
			t.Errorf("session on %q granted %s: err = %v", c.dir, c.read, err)
		}
	}
}

func TestAConfigurationFolderOutsideTheAccountFoldersIsLeftAlone(t *testing.T) {
	e, _ := newAccountEnv(t)
	own := filepath.Join(filepath.Dir(e.home), "own-config")
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := createOn(e, "k1", "gamma", own, nil); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(own); len(entries) != 0 {
		t.Errorf("a caller's own folder was written to: %v", entries)
	}
}

func refused(t *testing.T, what string, err error) {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorInvalid || !strings.Contains(fe.Message, "account") {
		t.Errorf("%s: err = %v, want a refusal that names the account folders", what, err)
	}
}

func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// A state directory inside the configuration folder: the default account does
// not own the account folders for that.
func TestSandboxDefaultAccountOwnsNoAccountFolderInsideItsConfigFolder(t *testing.T) {
	e, work := newAccountEnvAt(t, func(cfg string) string { return filepath.Join(cfg, "state", "accounts") })
	other := filepath.Join(filepath.Dir(work), "other")
	mkdirs(t, other)
	_, err := e.create("k1", "gamma", &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{fleet.AbsolutePath(other)}})
	refused(t, "a default session granted an account folder", err)
}

// The installation directory of the agent program can hold the state directory.
// The session still starts, and what it is granted reaches no account.
func TestSandboxNarrowsItsOwnGrantAroundTheAccountFolders(t *testing.T) {
	var prefix string
	e, work := newAccountEnvAt(t, func(cfg string) string {
		prefix = filepath.Join(filepath.Dir(filepath.Dir(cfg)), "prefix")
		return filepath.Join(prefix, "state", "muster", "accounts")
	})
	root := filepath.Dir(work)
	prog := filepath.Join(prefix, "bin", "agent")
	mkdirs(t, filepath.Dir(prog), filepath.Join(prefix, "lib"), filepath.Join(root, "other"),
		filepath.Join(prefix, "state", "muster", "kept"), filepath.Join(prefix, "state", "beside"))
	if err := os.WriteFile(prog, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := fleet.SessionSpec{Cwd: fleet.AbsolutePath(e.cwd), Sandbox: &fleet.SandboxSpec{}}
	layout := newSandboxLayout(t.TempDir(), "gamma")
	plan, err := e.d.planSandbox(spec, prog, e.cfg, layout, sandbox.MechanismLinux, false)
	if err != nil {
		t.Fatalf("the session did not start: %v", err)
	}
	real, err := filepath.EvalSymlinks(prefix)
	if err != nil {
		t.Fatal(err)
	}
	accounts := filepath.Join(real, "state", "muster", "accounts")
	for _, p := range plan.Read {
		if sandbox.CoversOrIs(p, accounts) || sandbox.CoversOrIs(accounts, p) {
			t.Errorf("granted %s, which reaches the account folders", p)
		}
	}
	// The program by name, and the directories beside the way to the state
	// directory; nothing of the state directory itself.
	for _, want := range []string{"bin", filepath.Join("bin", "agent"), "lib", filepath.Join("state", "beside")} {
		if !slices.Contains(plan.Read, filepath.Join(real, want)) {
			t.Errorf("narrowing lost %s: %v", want, plan.Read)
		}
	}
	for _, p := range plan.Read {
		if sandbox.CoversOrIs(filepath.Join(real, "state", "muster"), p) {
			t.Errorf("granted %s, which is in the state directory", p)
		}
	}
	// A link below a narrowed directory is not turned into a grant of what it
	// leads to; macOS is told the link and no more.
	outside := filepath.Join(filepath.Dir(prefix), "outside")
	mkdirs(t, outside)
	for name, target := range map[string]string{"away": outside, "back": prefix} {
		if err := os.Symlink(target, filepath.Join(prefix, name)); err != nil {
			t.Fatal(err)
		}
	}
	realOutside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}
	for _, mechanism := range []string{sandbox.MechanismLinux, sandbox.Mechanism} {
		plan, err := e.d.planSandbox(spec, prog, e.cfg, layout, mechanism, false)
		if err != nil {
			t.Fatalf("%s: %v", mechanism, err)
		}
		if slices.Contains(plan.Read, realOutside) || slices.Contains(plan.Read, real) {
			t.Errorf("%s: a link was followed into a grant: %v", mechanism, plan.Read)
		}
		if got, want := slices.Contains(plan.Read, filepath.Join(real, "away")), mechanism != sandbox.MechanismLinux; got != want {
			t.Errorf("%s: the link itself listed = %v, want %v", mechanism, got, want)
		}
		if slices.Contains(plan.Read, filepath.Join(real, "back")) {
			t.Errorf("%s: a link that leads to the account folders was listed", mechanism)
		}
	}
	// A program installed inside the account folders cannot be narrowed around.
	inside := filepath.Join(root, "other", "agent")
	if err := os.WriteFile(inside, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = e.d.planSandbox(spec, inside, e.cfg, layout, sandbox.MechanismLinux, false)
	refused(t, "a program inside an account folder", err)
}

// What a confined session writes into its folder decides what the next one may
// do, so it writes into none: not by a grant, and not by starting there.
func TestSandboxGrantsNoAccountFolderToWrite(t *testing.T) {
	e, work := newAccountEnv(t)
	mkdirs(t, filepath.Join(work, "sub"))
	for i, c := range []struct {
		what, cwd string
		write     string
		account   string // the session's folder, "" for the default
	}{
		{"its own folder to write", e.cwd, work, work},
		{"a directory inside its own folder to write", e.cwd, filepath.Join(work, "sub"), work},
		{"a working directory inside its own folder", filepath.Join(work, "sub"), "", work},
		{"a working directory that is its own folder", work, "", work},
		{"a working directory holding the account folders", filepath.Dir(filepath.Dir(work)), "", ""},
	} {
		sb := &fleet.SandboxSpec{}
		if c.write != "" {
			sb.WritePaths = []fleet.AbsolutePath{fleet.AbsolutePath(c.write)}
		}
		spec := fleet.SessionSpec{Machine: "testbox", Cwd: fleet.AbsolutePath(c.cwd), Name: "s" + intToStr(i), Sandbox: sb}
		if c.account != "" {
			spec.Env = map[string]string{configDirVar: c.account}
		}
		_, err := e.d.Create(context.Background(), testCaller, "k"+intToStr(i), spec)
		refused(t, c.what, err)
		// The working directory is turned away as itself, before a plan is made.
		if c.write == "" && (err == nil || !strings.Contains(err.Error(), "cwd")) {
			t.Errorf("%s: the refusal does not name cwd: %v", c.what, err)
		}
	}
	// Reading its own folder is its own business.
	if _, err := createOn(e, "ok", "gamma", work, &fleet.SandboxSpec{ReadPaths: []fleet.AbsolutePath{fleet.AbsolutePath(work)}}); err != nil {
		t.Errorf("a session may not read its own folder: %v", err)
	}
}

// A link planted in an account folder does not become a grant.
func TestSandboxDoesNotFollowALinkOutOfAnAccountFolder(t *testing.T) {
	e, work := newAccountEnv(t)
	other := filepath.Join(filepath.Dir(work), "other")
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	mkdirs(t, work, other, elsewhere)
	for name, target := range map[string]string{"agents": other, "plugins": elsewhere, "cache": filepath.Join(e.cfg, ".credentials.json")} {
		if err := os.Symlink(target, filepath.Join(work, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := createOn(e, "k1", "gamma", work, &fleet.SandboxSpec{}); err != nil {
		t.Fatal(err)
	}
	realElsewhere, err := filepath.EvalSymlinks(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range e.d.sandboxStateFor("gamma").ReadPaths {
		s := string(p)
		if strings.HasSuffix(s, "accounts/other") || s == realElsewhere || strings.HasSuffix(s, ".claude/.credentials.json") {
			t.Errorf("a planted link was followed into a grant: %s", s)
		}
	}
}

func TestCreateGivesOneAccountOnePath(t *testing.T) {
	e, work := newAccountEnv(t)
	env := map[string]string{configDirVar: work + "/"}
	if _, err := e.d.Create(context.Background(), testCaller, "k1", fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: "gamma", Env: env,
	}); err != nil {
		t.Fatal(err)
	}
	if env[configDirVar] != work+"/" {
		t.Errorf("the caller's own map was changed: %v", env)
	}
	want := credentialIdentity(map[string]string{configDirVar: work})
	for _, call := range e.f.callsSnapshot() {
		if len(call) == 5 && call[0] == "set-option" && call[3] == credentialOption {
			if call[4] != want {
				t.Errorf("credential = %s, want %s: the same account under another spelling", call[4], want)
			}
			return
		}
	}
	t.Error("no credential was recorded for the session")
}

// The answers reach the folder before the session starts, not an interval later.
func TestCreateCarriesTheAnswersGivenSinceTheFolderWasMade(t *testing.T) {
	e, work := newAccountEnv(t)
	if _, err := createOn(e, "k1", "gamma", work, nil); err != nil {
		t.Fatal(err)
	}
	later := filepath.Join(e.home, ".claude.json")
	if err := os.WriteFile(later, []byte(`{"hasSeenTasksHint":true,"projects":{"/work/later":{"hasTrustDialogAccepted":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := createOn(e, "k2", "delta", work, nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(work, ".claude.json"))
	if err != nil || !strings.Contains(string(b), "/work/later") {
		t.Errorf("state file = %s, %v; want the trust given meanwhile", b, err)
	}
}

// installedAboveState is a driver whose agent program lies under a prefix that
// also holds the service's state directory, with no account folder made.
func installedAboveState(t *testing.T) (e *sandboxEnv, prefix, prog string) {
	t.Helper()
	e, _ = newAccountEnvAt(t, func(cfg string) string {
		prefix = filepath.Join(filepath.Dir(filepath.Dir(cfg)), "prefix")
		return filepath.Join(prefix, "state", "muster", "accounts")
	})
	mkdirs(t, filepath.Join(prefix, "bin"), filepath.Join(prefix, "lib"), filepath.Join(prefix, "state", "muster"))
	prefix, err := filepath.EvalSymlinks(prefix)
	if err != nil {
		t.Fatal(err)
	}
	prog = filepath.Join(prefix, "bin", "agent")
	if err := os.WriteFile(prog, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	return e, prefix, prog
}

func planFor(t *testing.T, e *sandboxEnv, prog, mechanism string) *sandbox.Plan {
	t.Helper()
	spec := fleet.SessionSpec{Cwd: fleet.AbsolutePath(e.cwd), Sandbox: &fleet.SandboxSpec{}}
	plan, err := e.d.planSandbox(spec, prog, e.cfg, newSandboxLayout(t.TempDir(), "gamma"), mechanism, false)
	if err != nil {
		t.Fatalf("the session did not start: %v", err)
	}
	if _, err := plan.Policy(); err != nil {
		t.Fatalf("the plan cannot be written as a policy: %v", err)
	}
	return plan
}

// The Linux launcher refuses to start when a path it was told to grant has gone,
// and the service's own temporary files go within moments.
func TestSandboxNarrowedGrantSurvivesAFileThatGoes(t *testing.T) {
	e, prefix, prog := installedAboveState(t)
	var files []string
	for _, rel := range []string{"notes.tmp", filepath.Join("state", "other.tmp"), filepath.Join("state", "muster", ".state-1.tmp")} {
		p := filepath.Join(prefix, rel)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, p)
	}
	if err := os.WriteFile(filepath.Join(e.cfg, "settings.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := planFor(t, e, prog, sandbox.MechanismLinux)
	for _, p := range files {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range append(append([]string(nil), plan.Read...), plan.Write...) {
		if _, err := os.Stat(p); err != nil && sandbox.CoversOrIs(prefix, p) {
			t.Errorf("the policy names %s, which has gone", p)
		}
	}
}

func TestSandboxGrantsLessWhereADirectoryCannotBeListed(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("permissions do not stop this user")
	}
	e, prefix, prog := installedAboveState(t)
	closed := filepath.Join(prefix, "state")
	mkdirs(t, filepath.Join(closed, "beside"))
	if err := os.Chmod(closed, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	plan := planFor(t, e, prog, sandbox.MechanismLinux)
	if !slices.Contains(plan.Read, filepath.Join(prefix, "lib")) {
		t.Errorf("the rest of the grant was lost: %v", plan.Read)
	}
	for _, p := range plan.Read {
		if sandbox.CoversOrIs(closed, p) {
			t.Errorf("granted %s out of a directory that cannot be listed", p)
		}
	}
}

// Names a policy cannot carry, and more directories than one can hold.
func TestSandboxNarrowedGrantLeavesOutWhatAPolicyCannotHold(t *testing.T) {
	e, prefix, prog := installedAboveState(t)
	for _, name := range []string{"line\nbreak", "not-utf8-\xff"} {
		// A volume that will not take the name has nothing to leave out.
		_ = os.Mkdir(filepath.Join(prefix, name), 0o700)
	}
	for i := range 1500 {
		mkdirs(t, filepath.Join(prefix, "many-"+intToStr(i)))
	}
	for _, mechanism := range []string{sandbox.MechanismLinux, sandbox.Mechanism} {
		plan := planFor(t, e, prog, mechanism)
		if len(plan.Read) > 1100 {
			t.Errorf("%s: %d read grants", mechanism, len(plan.Read))
		}
		for _, p := range plan.Read {
			if strings.Contains(p, "\n") || strings.Contains(p, "\xff") {
				t.Errorf("%s: %q cannot be written into a policy", mechanism, p)
			}
		}
	}
}

// The private directory is the one write grant nothing checks on its way in, so
// it is what shows that the finished plan is checked.
func TestSandboxChecksTheFinishedPlan(t *testing.T) {
	e, work := newAccountEnv(t)
	other := filepath.Join(filepath.Dir(work), "other")
	mkdirs(t, work, other)
	spec := fleet.SessionSpec{Cwd: fleet.AbsolutePath(e.cwd), Sandbox: &fleet.SandboxSpec{}}
	for _, c := range []struct{ what, root, configDir string }{
		{"another account's folder", other, e.cfg},
		{"the session's own folder", work, work},
	} {
		layout := newSandboxLayout(c.root, "gamma")
		mkdirs(t, layout.tmp)
		_, err := e.d.planSandbox(spec, testAgentPath, c.configDir, layout, sandbox.MechanismLinux, false)
		refused(t, "a private directory in "+c.what, err)
	}
}
