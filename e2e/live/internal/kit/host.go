package kit

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strings"
	"time"
)

// hostFetchTimeout bounds the local side of Host.Fetch. It is longer than the
// remote curl's own -m so the remote side decides the answer first.
const hostFetchTimeout = 8 * time.Second

// Host is the one seam for work on another machine. With no ssh destination it
// acts on the machine the harness runs on; with one, every operation is a
// shell-quoted command over ssh.
type Host struct {
	Machine MachineID
	SSH     string
}

// NewHost returns a host for a machine, local when sshDest is empty.
func NewHost(machine MachineID, sshDest string) *Host {
	return &Host{Machine: machine, SSH: sshDest}
}

// Remote reports whether operations go over ssh.
func (h *Host) Remote() bool { return h.SSH != "" }

// ShellQuote quotes one argument for /bin/sh. It is the single function every
// remote argument goes through, and it is tested.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RemoveGuard refuses a directory this harness must not delete: a relative
// path, a path with a `..` segment, or one that does not carry the run id as a
// segment. The run id is the proof the path is one this run made.
func RemoveGuard(path, runID string) error {
	if path == "" {
		return fmt.Errorf("refusing to remove an empty path")
	}
	clean := path
	if !isAbs(path) {
		return fmt.Errorf("refusing to remove %q: not absolute", path)
	}
	segs := strings.FieldsFunc(clean, func(r rune) bool { return r == '/' || r == '\\' })
	for _, s := range segs {
		if s == ".." {
			return fmt.Errorf("refusing to remove %q: has a .. segment", path)
		}
	}
	if runID == "" {
		return fmt.Errorf("refusing to remove %q: no run id to check", path)
	}
	for _, s := range segs {
		if s == runID {
			return nil
		}
	}
	return fmt.Errorf("refusing to remove %q: does not hold run id %q", path, runID)
}

func isAbs(p string) bool {
	if len(p) == 0 {
		return false
	}
	if p[0] == '/' || p[0] == '\\' {
		return true
	}
	// Windows drive letter, for the cross-compile vet's sake.
	return len(p) >= 2 && p[1] == ':'
}

// TeardownDirs tracks the directories a run has queued for teardown, keyed by
// the machine and the path together. The same path on two machines is two
// entries: each is removed on its own machine, so a path-only key would drop
// the second machine's copy. The zero value is ready to use.
type TeardownDirs struct {
	seen map[teardownKey]bool
}

// teardownKey is one queued directory: a path on one machine.
type teardownKey struct {
	machine MachineID
	path    string
}

// Queue records (machine, path) and reports whether it is new. A path already
// queued on the same machine is not queued again; the same path on another
// machine is.
func (d *TeardownDirs) Queue(machine MachineID, path string) bool {
	if d.seen == nil {
		d.seen = map[teardownKey]bool{}
	}
	k := teardownKey{machine: machine, path: path}
	if d.seen[k] {
		return false
	}
	d.seen[k] = true
	return true
}

// MkdirAll creates a directory tree on the host.
func (h *Host) MkdirAll(path string) error {
	if !h.Remote() {
		return os.MkdirAll(path, 0o755)
	}
	_, err := h.ssh("mkdir -p " + ShellQuote(path))
	return err
}

// RemoveAll deletes a directory tree on the host. It does not apply the
// removal guard itself; callers guard first so a bad path is refused before
// anything is touched.
func (h *Host) RemoveAll(path string) error {
	if !h.Remote() {
		return os.RemoveAll(path)
	}
	_, err := h.ssh("rm -rf " + ShellQuote(path))
	return err
}

// ReadFile reads a file on the host.
func (h *Host) ReadFile(path string) ([]byte, error) {
	if !h.Remote() {
		return os.ReadFile(path)
	}
	return h.ssh("cat " + ShellQuote(path))
}

// Exists reports whether a path exists on the host. A missing path is
// (false, nil); only an operation that could not be carried out is an error, so
// a caller never reads "could not look" as "not there".
func (h *Host) Exists(path string) (bool, error) {
	if !h.Remote() {
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	out, err := h.ssh("if [ -e " + ShellQuote(path) + " ]; then echo yes; else echo no; fi")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "yes", nil
}

// WriteFile writes data to a file on the host, creating its parent directory
// first, with the given permission bits. The bytes go over ssh as base64, so a
// script or a JSON file with quotes, `$`, backticks or a newline survives
// unmangled; the local path writes the bytes directly.
func (h *Host) WriteFile(path string, data []byte, perm os.FileMode) error {
	if !h.Remote() {
		if err := os.MkdirAll(filepathDir(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, data, perm)
	}
	enc := base64.StdEncoding.EncodeToString(data)
	script := "mkdir -p " + ShellQuote(filepathDir(path)) +
		" && printf %s " + ShellQuote(enc) + " | base64 -d > " + ShellQuote(path) +
		" && chmod " + ShellQuote(fmt.Sprintf("%03o", perm)) + " " + ShellQuote(path)
	_, err := h.ssh(script)
	return err
}

// GitInit makes dir a git repository (the S10 probe runs `git status` in the
// session directory, which needs one). It is quiet on success.
func (h *Host) GitInit(dir string) error {
	if !h.Remote() {
		cmd := exec.Command("git", "init", "-q", dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git init: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	_, err := h.ssh("git init -q " + ShellQuote(dir))
	return err
}

// filepathDir is the parent directory of a path, in the host's own slash
// convention. It uses path, not filepath, because the path is always absolute
// on the host and the harness may be running on another OS.
func filepathDir(p string) string {
	return path.Dir(p)
}

// Fetch requests rawURL over HTTP on the host, outside any sandbox, and reports
// whether a response arrived. It is the S6 control: the harness asks the
// listener from the session's own machine before asking the sandbox to, so a
// listener that machine cannot route to is told apart from a sandbox that
// blocked the request. A request that does not arrive is (false, nil); only an
// operation that could not be carried out is an error.
func (h *Host) Fetch(rawURL string) (bool, error) {
	if !h.Remote() {
		client := &http.Client{Timeout: hostFetchTimeout}
		resp, err := client.Get(rawURL)
		if err != nil {
			return false, nil
		}
		_ = resp.Body.Close()
		return true, nil
	}
	// The remote curl's own budget decides; `|| echo 000` keeps an unreachable
	// listener a plain "no", not an ssh failure.
	out, err := h.ssh("curl -sS -o /dev/null -m 5 -w '%{http_code}' " + ShellQuote(rawURL) + " 2>/dev/null || echo 000")
	if err != nil {
		return false, err
	}
	code := strings.TrimSpace(string(out))
	return code != "" && code != "000", nil
}

// Home asks the host for the home directory of the user it acts as, or "" when
// it cannot be told. A remote base directory is resolved against it rather than
// guessed, so a scratch path is never written under the wrong home.
func (h *Host) Home() string {
	if !h.Remote() {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return home
	}
	out, err := h.ssh(`printf %s "$HOME"`)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// OS asks the host for its operating system in the suite's vocabulary
// ("linux"/"darwin"), or "" when it cannot be told.
func (h *Host) OS() string {
	if !h.Remote() {
		return runtime.GOOS
	}
	out, err := h.ssh("uname -s")
	if err != nil {
		return ""
	}
	switch strings.TrimSpace(string(out)) {
	case "Linux":
		return "linux"
	case "Darwin":
		return "darwin"
	default:
		return ""
	}
}

// ProcsUnder returns the processes whose working directory is under dir. On a
// host with no probe it returns an error, so L10 reads "blind", never "empty".
func (h *Host) ProcsUnder(dir string) ([]Proc, error) {
	if !h.Remote() {
		return (&ProcProbe{}).Under(dir)
	}
	out, err := h.ssh("lsof -a -d cwd -F pn 2>/dev/null || true")
	if err != nil {
		return nil, err
	}
	return ParseLsofCwd(out, dir), nil
}

// ssh runs a script on the remote host and returns stdout. ssh is given the
// destination as one argument, so no shell on this side reinterprets it.
func (h *Host) ssh(script string) ([]byte, error) {
	cmd := exec.Command("ssh", h.SSH, script)
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("ssh %s: %w", h.SSH, err)
	}
	return out, nil
}
