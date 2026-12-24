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
)

// muster #790: a session on an account folder is prepared, confined to that
// folder and read like any other. The host, the login shell and the multiplexer
// are fakes; the folders and state files are real.

func newAccountEnv(t *testing.T) (*sandboxEnv, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege on Windows")
	}
	var cfg string
	e := newSandboxEnv(t, func(d *Driver) {
		// The sandbox env sets the record root just before the extras.
		cfg = filepath.Dir(d.conversations.root)
		WithProcessSessionsRoot(filepath.Join(cfg, "sessions"))(d)
		WithAccountFolders(AccountFolderOptions{})(d)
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
	return e, filepath.Join(filepath.Dir(e.root), "accounts", "work")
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
