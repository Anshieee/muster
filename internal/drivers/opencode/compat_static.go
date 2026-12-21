package opencode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/compat"
)

// This file is the part of `muster compat --opencode` that needs no session:
// who the candidate is, and the environment a session (and the --version probe)
// is given. The candidate-identification code is deliberately a copy of the
// tmux driver's, not a shared helper: the two driver packages stay standalone,
// and a change to one runtime's idea of "a candidate" must not silently move
// the other's.

// opencodeCompatVersionTimeout bounds `<candidate> --version`.
const opencodeCompatVersionTimeout = 15 * time.Second

// resolveOpencodeCandidate turns the caller's path into the path the candidate
// is launched by. It must be absolute — a relative path would resolve against
// the current directory and a bare name would be looked up on PATH, either of
// which can put a different build under test than the one named — and it is
// resolved through symlinks so a link swapped mid-run cannot change the binary.
func resolveOpencodeCandidate(path string) (string, error) {
	if path == "" {
		return "", compatUsagef("--opencode is required")
	}
	if !filepath.IsAbs(path) {
		return "", compatUsagef("--opencode must be an absolute path (got %q): a relative path or a bare name would not name one definite build", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", compatUsagef("--opencode %q: %v", path, err)
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", compatUsagef("--opencode %q: %v", path, err)
	}
	if !fi.Mode().IsRegular() {
		return "", compatUsagef("--opencode %q is not a regular file", path)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return "", compatUsagef("--opencode %q is not executable", path)
	}
	return resolved, nil
}

// describeOpencodeCandidate identifies the binary: resolved path, digest,
// architecture and the version it reports for itself. It fills in as much as it
// can before returning an error, so a report for an unidentifiable candidate
// still says what was learned.
func describeOpencodeCandidate(ctx context.Context, given, resolved string, getenv func(string) string) (compat.Candidate, error) {
	c := compat.Candidate{Path: given, Resolved: resolved}
	sum, err := fileSHA256(ctx, resolved)
	if err != nil {
		return c, fmt.Errorf("digest: %w", err)
	}
	c.Sha256 = sum
	c.Arch = candidateArch(resolved)
	v, err := opencodeVersion(ctx, resolved, getenv)
	if err != nil {
		return c, err
	}
	c.Version = v
	return c, nil
}

func fileSHA256(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, rerr := f.Read(buf)
		h.Write(buf[:n])
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// candidateArch names the architecture in the binary's own header, so the
// report says which build of the file was tested: a verdict for one
// architecture says nothing about another. A universal binary lists every
// slice.
func candidateArch(path string) string {
	if f, err := macho.Open(path); err == nil {
		defer f.Close()
		return machoCPU(f.Cpu)
	}
	if ff, err := macho.OpenFat(path); err == nil {
		defer ff.Close()
		var names []string
		for _, a := range ff.Arches {
			names = append(names, machoCPU(a.Cpu))
		}
		return strings.Join(names, "+")
	}
	if f, err := elf.Open(path); err == nil {
		defer f.Close()
		switch f.Machine {
		case elf.EM_X86_64:
			return "x86_64"
		case elf.EM_AARCH64:
			return "arm64"
		case elf.EM_386:
			return "i386"
		case elf.EM_ARM:
			return "arm"
		}
		return strings.ToLower(f.Machine.String())
	}
	return "unknown"
}

func machoCPU(c macho.Cpu) string {
	switch c {
	case macho.CpuAmd64:
		return "x86_64"
	case macho.CpuArm64:
		return "arm64"
	case macho.Cpu386:
		return "i386"
	case macho.CpuArm:
		return "arm"
	}
	return fmt.Sprintf("cpu-%d", uint32(c))
}

// opencodeCompatEnv is the environment a compat session's server is given. It
// mirrors the driver's buildEnv: the session-scoped directories, the system
// PATH, and the two variables that keep the runtime from reading a user's
// claude-code config or freezing on a file watcher. The credential is appended
// by buildServeCmd, not here. Sorted, so the same session always gets the same
// list.
func opencodeCompatEnv(dir string, getenv func(string) string) []string {
	m := scopedEnv(dir)
	m["PATH"] = strings.Join(systemPath(), string(os.PathListSeparator))
	m["OPENCODE_DISABLE_CLAUDE_CODE"] = "1"
	m["OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER"] = "1"
	if lang := getenv("LANG"); lang != "" {
		m["LANG"] = lang
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// opencodeCompatBaseEnv is the minimal environment `<candidate> --version` is
// run under: enough for the process to start, and the variable that stops it
// trying to update the very binary being checked. Nothing else is inherited — a
// check must not be able to pick up a variable the caller happened to have set.
func opencodeCompatBaseEnv(getenv func(string) string) []string {
	home := getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	env := []string{
		"HOME=" + home,
		"PATH=" + strings.Join(systemPath(), string(os.PathListSeparator)),
		"TMPDIR=" + firstNonEmpty(getenv("TMPDIR"), os.TempDir()),
		"OPENCODE_DISABLE_AUTOUPDATE=1",
		"OPENCODE_DISABLE_CLAUDE_CODE=1",
	}
	if lang := getenv("LANG"); lang != "" {
		env = append(env, "LANG="+lang)
	}
	return env
}

// opencodeVersion runs `<candidate> --version` under the minimal environment.
func opencodeVersion(ctx context.Context, resolved string, getenv func(string) string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, opencodeCompatVersionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, resolved, "--version")
	cmd.Env = opencodeCompatBaseEnv(getenv)
	cmd.Dir = os.TempDir()
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("--version did not finish within %s", opencodeCompatVersionTimeout)
		}
		return "", fmt.Errorf("--version: %w", err)
	}
	v := parseVersionLine(out.String())
	if v == "" {
		return "", errors.New("--version printed nothing")
	}
	return v, nil
}

// parseVersionLine takes the first token of the first non-empty line: the
// runtime prints its version there.
func parseVersionLine(s string) string {
	line := trimLine(s)
	if line == "" {
		return ""
	}
	return strings.Fields(line)[0]
}

// firstNonEmpty returns the first argument that is not empty.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
