package opencode

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
)

// The project's instruction files, for a session the runtime is told to read no
// project configuration for (muster #778).
//
// A pre-approved (bypass) session on the 2.x line is started with the project's
// configuration disabled (permission.go), which keeps the project's plugins,
// agents and opencode.json out. It also keeps the project's AGENTS.md from the
// model, so the service reads those files itself and hands the runtime copies,
// the way it hands it the operator's (operatorinstructions.go).
//
// The files are the ones an ordinary 2.x session reads (measured on 2.6.6): the
// AGENTS.md of the working directory and of each folder above it up to the git
// worktree's root, nearest first, and only the working directory's outside git.
// A subfolder's file is not among them: the runtime attaches it itself when a
// file there is read, with the project's configuration disabled too.
//
// The service reads as the service user, outside any sandbox, so it is held to
// two rules the runtime's own read did not need: a link may not lead out of the
// project, and a confined session is given nothing its sandbox does not open.
//
// A file that cannot be given does not refuse the create, unlike an operator's:
// it is the project's content, not a rule the machine promised the session, and
// an ordinary session starts without it too. It is logged, never quoted.

// projectInstructionsName is the one file name the runtime reads as a project's
// instructions when the user's Claude Code files are off (env.go).
const projectInstructionsName = "AGENTS.md"

// projectInstructionsFor reads the project's instruction files for one start of a
// session working in cwd. plan is the session's sandbox, nil when it has none.
func (d *Driver) projectInstructionsFor(cwd fleet.AbsolutePath, plan *sandboxPlan) []operatorInstruction {
	start := resolvePath(string(cwd))
	root := projectRoot(start)
	var out []operatorInstruction
	for dir := start; ; dir = filepath.Dir(dir) {
		path := filepath.Join(dir, projectInstructionsName)
		text, err := readProjectInstruction(root, path, plan)
		switch {
		case err != nil:
			d.say("opencode: the project's instruction file %q is not given to the session: %v", path, err)
		case len(strings.TrimSpace(string(text))) > 0:
			head := fmt.Sprintf("This is the project's instruction file %s, as it was when this session started.\n\n", path)
			out = append(out, operatorInstruction{source: path, text: append([]byte(head), text...)})
		}
		if dir == root || dir == filepath.Dir(dir) {
			return out
		}
	}
}

// projectRoot is the nearest folder at or above cwd that holds a `.git` (a
// directory in a clone, a file in a linked worktree or a submodule), and cwd
// itself outside git.
func projectRoot(cwd string) string {
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		if dir == filepath.Dir(dir) {
			return cwd
		}
	}
}

// readProjectInstruction reads the file at path, which is under root. A file that
// is not there is no text and no error. The error says why one that is there is
// not given, and never quotes it.
func readProjectInstruction(root, path string, plan *sandboxPlan) ([]byte, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("its link cannot be followed: %w", err)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errors.New("it links out of the project")
	}
	if plan != nil && !sandboxOpens(plan, target) {
		return nil, errors.New("the session's sandbox does not open it")
	}
	// Opened through the root, so a link put in its place after the check above
	// still cannot lead out; non-blocking, so a named pipe cannot hold the start.
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := r.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, operatorInstructionsMaxBytes+1))
	switch {
	case err != nil:
		return nil, err
	case len(raw) > operatorInstructionsMaxBytes:
		return nil, fmt.Errorf("it is larger than %d bytes", operatorInstructionsMaxBytes)
	case !utf8.Valid(raw):
		return nil, errors.New("it is not UTF-8 text")
	}
	return raw, nil
}

// sandboxOpens reports whether the sandbox lets the session read path, which is a real
// path. plan.read holds everything plan.write holds (planSandboxFor).
func sandboxOpens(plan *sandboxPlan, path string) bool {
	for _, root := range plan.read {
		if coversOrIs(root, path) {
			return true
		}
	}
	return false
}
