package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #778: the project's AGENTS.md files the service reads for a pre-approved
// 2.x session. The real runtimes are driven in projectinstructions_integration_test.go.

// projectTree is a folder with no link in its own path, and a way to put files in it.
func projectTree(t *testing.T) (string, func(rel, body string) string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return home, func(rel, body string) string {
		t.Helper()
		path := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
}

// readProject is what a session in cwd is given, as one string per file, and the
// notices about what it was not given.
func readProject(cwd string, plan *sandboxPlan) (texts []string, notices string) {
	var said []string
	d := &Driver{logf: func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }}
	for _, f := range d.projectInstructionsFor(fleet.AbsolutePath(cwd), plan) {
		texts = append(texts, string(f.text))
	}
	return texts, strings.Join(said, "\n")
}

// marks is which of the markers each delivered file holds, in the order delivered.
func marks(texts []string) string {
	var out []string
	for _, s := range texts {
		for _, word := range strings.Fields(s) {
			if strings.HasPrefix(word, "MARK-") {
				out = append(out, word)
			}
		}
	}
	return strings.Join(out, " ")
}

func TestProjectInstructions_WorkingDirectoryUpToTheWorktreeRoot(t *testing.T) {
	home, write := projectTree(t)
	write("AGENTS.md", "MARK-ABOVE")
	write("repo/AGENTS.md", "MARK-ROOT")
	write("repo/sub/AGENTS.md", "MARK-SUB")
	write("repo/sub/inner/AGENTS.md", "MARK-CWD")
	write("repo/sub/inner/deeper/AGENTS.md", "MARK-BELOW")
	write("repo/sub/inner/CLAUDE.md", "MARK-CLAUDE")
	cwd := filepath.Join(home, "repo", "sub", "inner")

	got, _ := readProject(cwd, nil)
	if marks(got) != "MARK-CWD" {
		t.Errorf("outside git: %q, want the working directory's file alone", marks(got))
	}

	// A linked worktree and a submodule have a `.git` FILE.
	write("repo/.git", "gitdir: elsewhere\n")
	got, notices := readProject(cwd, nil)
	if marks(got) != "MARK-CWD MARK-SUB MARK-ROOT" {
		t.Errorf("in git: %q, want the working directory's file, then each above it up to the root", marks(got))
	}
	if notices != "" {
		t.Errorf("notices for files that were all given: %s", notices)
	}
	want := "This is the project's instruction file " + filepath.Join(cwd, "AGENTS.md")
	if len(got) == 0 || !strings.HasPrefix(got[0], want) {
		t.Errorf("the copy does not say which file it is: %q", got)
	}
}

func TestProjectInstructions_ALinkStaysInsideTheProject(t *testing.T) {
	skipOnWindows(t, "making a symbolic link needs a privilege there")
	home, write := projectTree(t)
	write("repo/.git/HEAD", "ref: refs/heads/main\n")
	secret := write("outside/secret.md", "MARK-SECRET")
	write("repo/docs/rules.md", "MARK-INSIDE")
	link := func(target, rel string) {
		t.Helper()
		path := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	link(filepath.Join("docs", "rules.md"), "repo/AGENTS.md")                     // relative, inside
	link(secret, "repo/out/AGENTS.md")                                            // absolute, outside
	link(filepath.Join("..", "..", "outside", "secret.md"), "repo/rel/AGENTS.md") // relative, outside
	link(filepath.Join("..", "..", "outside"), "repo/dir/linked")                 // a folder on the way
	link(filepath.Join("linked", "secret.md"), "repo/dir/AGENTS.md")
	link("nowhere.md", "repo/gone/AGENTS.md")

	for _, c := range []struct{ cwd, want, notice string }{
		{"repo", "MARK-INSIDE", ""},
		{"repo/out", "MARK-INSIDE", "links out of the project"},
		{"repo/rel", "MARK-INSIDE", "links out of the project"},
		{"repo/dir", "MARK-INSIDE", "links out of the project"},
		{"repo/gone", "MARK-INSIDE", "cannot be followed"},
	} {
		got, notices := readProject(filepath.Join(home, filepath.FromSlash(c.cwd)), nil)
		if marks(got) != c.want {
			t.Errorf("%s: given %q, want %q", c.cwd, marks(got), c.want)
		}
		if (c.notice == "") != (notices == "") || !strings.Contains(notices, c.notice) {
			t.Errorf("%s: notices = %q, want %q", c.cwd, notices, c.notice)
		}
		if strings.Contains(notices, "MARK-") {
			t.Errorf("%s: a notice quotes a file: %s", c.cwd, notices)
		}
	}
}

func TestProjectInstructions_AFileThatCannotBeGivenIsSaidAndSkipped(t *testing.T) {
	home, write := projectTree(t)
	write("repo/.git/HEAD", "ref: refs/heads/main\n")
	write("repo/AGENTS.md", "MARK-ROOT")
	write("repo/big/AGENTS.md", "MARK-BIG "+strings.Repeat("x", operatorInstructionsMaxBytes))
	write("repo/binary/AGENTS.md", "MARK-BINARY \xff\xfe")
	write("repo/folder/AGENTS.md/f", "MARK-FOLDER")
	write("repo/blank/AGENTS.md", " \n\t\n")

	for _, c := range []struct{ cwd, notice string }{
		{"big", "larger than"},
		{"binary", "not UTF-8"},
		{"folder", "not a regular file"},
		{"blank", ""}, // nothing to follow, and nothing wrong
	} {
		got, notices := readProject(filepath.Join(home, "repo", c.cwd), nil)
		if marks(got) != "MARK-ROOT" {
			t.Errorf("%s: given %q, want the root's file alone", c.cwd, marks(got))
		}
		if (c.notice == "") != (notices == "") || !strings.Contains(notices, c.notice) {
			t.Errorf("%s: notices = %q, want %q", c.cwd, notices, c.notice)
		}
	}
}

func TestProjectInstructions_AConfinedSessionIsGivenWhatItsSandboxOpens(t *testing.T) {
	home, write := projectTree(t)
	write("repo/.git/HEAD", "ref: refs/heads/main\n")
	write("repo/AGENTS.md", "MARK-ROOT")
	write("repo/sub/AGENTS.md", "MARK-CWD")
	cwd := filepath.Join(home, "repo", "sub")

	got, notices := readProject(cwd, &sandboxPlan{read: []string{cwd}})
	if marks(got) != "MARK-CWD" || !strings.Contains(notices, "sandbox does not open it") {
		t.Errorf("only the working directory opened: given %q, notices %q", marks(got), notices)
	}
	got, _ = readProject(cwd, &sandboxPlan{read: []string{cwd, filepath.Join(home, "repo")}})
	if marks(got) != "MARK-CWD MARK-ROOT" {
		t.Errorf("the root opened too: given %q", marks(got))
	}
}

// The wiring: which starts put the project's copy in the session's configuration.
// The configuration is written before the server is started, and a relaunch keeps
// the directory when the start fails, so a 2.x start can be read with a stand-in
// that never becomes a 2.x server.
func TestProjectInstructions_OnlyAPreApproved2xStartNamesThem(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	for _, c := range []struct {
		version string
		mode    string
		want    string
	}{
		{"2.6.6", fleet.PermissionModeBypass, "MARK-PROJECT OPERATOR"},
		{"2.6.6", "", "OPERATOR"},                          // the runtime reads the project's itself
		{"1.19.6", fleet.PermissionModeBypass, "OPERATOR"}, // and on 1.x with --pure too
	} {
		t.Run(c.version+" "+c.mode, func(t *testing.T) {
			t.Setenv("FAKE_OPENCODE_VERSION", c.version)
			cwd, write := projectTree(t)
			write("AGENTS.md", "MARK-PROJECT")
			d, root := newIsolatedDriver(t, WithOperatorInstructions([]string{writeInstructionFile(t, "rules.md", "OPERATOR")}))
			dir, err := sessionDirs(root)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			srv, err := d.startServerIn(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), PermissionMode: c.mode}, dir, "")
			if err == nil {
				defer srv.teardown() // it removes the directory, so after the read below
			}

			raw, err := os.ReadFile(filepath.Join(dir, permissionConfigRel))
			if err != nil {
				t.Fatalf("no configuration was written: %v", err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(raw, &cfg); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range instructionPathsIn(cfg) {
				text, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				lines := strings.Fields(string(text))
				got = append(got, lines[len(lines)-1])
			}
			if strings.Join(got, " ") != c.want {
				t.Errorf("the configuration names %q, want %q", strings.Join(got, " "), c.want)
			}
		})
	}
}
