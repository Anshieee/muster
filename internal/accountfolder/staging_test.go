package accountfolder

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// muster #794: the folder a new account is signed in to before it is one.

func stagingFolders(t *testing.T) (f *Folders, cfg string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege on Windows")
	}
	base := t.TempDir()
	cfg = filepath.Join(base, ".claude")
	f = New(Options{Root: filepath.Join(base, "accounts"), ConfigDir: cfg,
		StateFile: filepath.Join(base, ".claude.json"), ProjectsDir: filepath.Join(cfg, "projects")})
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	return f, cfg
}

func put(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func stage(t *testing.T, f *Folders, nonce string) string {
	t.Helper()
	path := f.Staging(nonce)
	if err := f.Stage(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAStagingFolderIsNotAnAccount(t *testing.T) {
	f, _ := stagingFolders(t)
	staged := stage(t, f, "n1")

	if got, err := f.Existing(); err != nil || len(got) != 0 {
		t.Errorf("listed as an account: %v %v", got, err)
	}
	if path, ok, err := f.Folder(staged); ok || err == nil {
		t.Errorf("a session may be started on it: %q %v %v", path, ok, err)
	}
	if got, err := f.Staged(); err != nil || len(got) != 1 || got[0] != staged {
		t.Errorf("staged = %v %v", got, err)
	}
	if f.Forbidden(staged, "") == "" || f.ForbiddenWrite(staged) == "" {
		t.Error("a sandboxed session may be granted it")
	}
	for _, bad := range []string{"", "../x", ".hidden", "a/b"} {
		if got := f.Staging(bad); got != "" {
			t.Errorf("Staging(%q) = %q", bad, got)
		}
	}
}

func TestDiscardRemovesLinksAndOnlyStagingFolders(t *testing.T) {
	f, cfg := stagingFolders(t)
	put(t, filepath.Join(cfg, "settings.json"), `{}`)
	staged := stage(t, f, "n1")
	put(t, filepath.Join(cfg, "projects", "kept"), "x")
	if err := f.Discard(staged); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(staged); err == nil {
		t.Error("still there")
	}
	for _, kept := range []string{filepath.Join(cfg, "settings.json"), filepath.Join(cfg, "projects", "kept")} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("a link was followed: %v", err)
		}
	}
	if err := f.Discard(staged); err != nil {
		t.Errorf("a folder already gone: %v", err)
	}
	for _, not := range []string{cfg, f.Root(), filepath.Join(f.Root(), "work"), filepath.Join(staged, "..", "work")} {
		if err := f.Discard(not); err == nil {
			t.Errorf("Discard(%q) was taken", not)
		}
	}
}

func TestPublishNeverReplaces(t *testing.T) {
	f, _ := stagingFolders(t)
	staged := stage(t, f, "n1")
	// An empty directory is what a rename would silently take over.
	if err := os.MkdirAll(filepath.Join(f.Root(), "taken"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Publish(staged, "taken"); err == nil {
		t.Fatal("an existing folder was replaced")
	}
	for _, bad := range []string{".adding-n2", "a/b", ""} {
		if _, err := f.Publish(staged, bad); err == nil {
			t.Errorf("Publish(%q) was taken", bad)
		}
	}
	path, err := f.Publish(staged, "fresh")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := f.Existing(); len(got) != 2 || path != filepath.Join(f.Root(), "fresh") {
		t.Errorf("published %q, accounts %v", path, got)
	}
}

// Only an account folder takes a new sign-in: not a staging folder, not a folder
// elsewhere, and not a link that carries an account's name.
func TestReplaceSignInRefusesWhatIsNotAnAccountFolder(t *testing.T) {
	f, cfg := stagingFolders(t)
	staged, other := stage(t, f, "n1"), stage(t, f, "n2")
	put(t, SignInFileIn(staged), "new")
	elsewhere := filepath.Join(cfg, "elsewhere")
	if err := os.MkdirAll(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(f.Root(), "linked")
	if err := os.Symlink(elsewhere, linked); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{other, elsewhere, linked} {
		if err := f.ReplaceSignIn(staged, target); err == nil {
			t.Errorf("%s took a sign-in", filepath.Base(target))
		}
		if _, err := os.Lstat(SignInFileIn(target)); err == nil {
			t.Errorf("%s holds a sign-in", filepath.Base(target))
		}
	}
	if !SignInStored(staged) {
		t.Error("the staged sign-in is gone")
	}
}

// The renewed file's time is when it was put there: that is what says the account
// was signed in again.
func TestReplaceSignInDatesTheSignInWhenItIsPutThere(t *testing.T) {
	f, _ := stagingFolders(t)
	account := filepath.Join(f.Root(), "work")
	if err := os.MkdirAll(account, 0o700); err != nil {
		t.Fatal(err)
	}
	staged := stage(t, f, "n1")
	put(t, SignInFileIn(staged), "new")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(SignInFileIn(staged), old, old); err != nil {
		t.Fatal(err)
	}
	if err := f.ReplaceSignIn(staged, account); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(SignInFileIn(account))
	if err != nil || time.Since(info.ModTime()) > time.Minute {
		t.Errorf("dated %v, %v", info.ModTime(), err)
	}
}

func TestReplaceSignInMovesOneFileOrNothing(t *testing.T) {
	f, cfg := stagingFolders(t)
	account := filepath.Join(f.Root(), "work")
	if err := os.MkdirAll(account, 0o700); err != nil {
		t.Fatal(err)
	}
	staged := stage(t, f, "n1")
	if err := f.ReplaceSignIn(staged, account); err == nil {
		t.Error("a staging folder with no sign-in was taken")
	}
	put(t, SignInFileIn(staged), "new")
	// A linked sign-in would let the new one land elsewhere.
	outside := filepath.Join(cfg, "other-sign-in")
	put(t, outside, "old")
	if err := os.Symlink(outside, SignInFileIn(account)); err != nil {
		t.Fatal(err)
	}
	if err := f.ReplaceSignIn(staged, account); err == nil {
		t.Fatal("a linked sign-in was replaced")
	}
	if err := os.Remove(SignInFileIn(account)); err != nil {
		t.Fatal(err)
	}
	if err := f.ReplaceSignIn(staged, account); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(SignInFileIn(account)); err != nil || string(b) != "new" {
		t.Errorf("sign-in = %q %v", b, err)
	}
	if SignInStored(staged) {
		t.Error("the sign-in was copied, not moved")
	}
}
