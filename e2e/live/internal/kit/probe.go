package kit

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Proc is one running process: its pid, an executable basename when known, and
// its argument vector when known.
type Proc struct {
	PID  int
	Exe  string
	Args []string
}

// ProcProbe lists processes whose working directory is under a directory. It
// is the harness's one way to answer "did the session's runtime actually start
// here", which is what L10 must not guess at.
type ProcProbe struct {
	// GOOS is the host whose processes are read; it defaults to runtime.GOOS.
	GOOS string
}

// NewProcProbe returns a probe for the host it runs on.
func NewProcProbe() *ProcProbe { return &ProcProbe{GOOS: runtime.GOOS} }

// Under returns the processes whose working directory is dir or below it.
// On a host with no implemented mechanism it returns an error, never an empty
// slice: "I cannot look" must never read as "nothing is there".
func (p *ProcProbe) Under(dir string) ([]Proc, error) {
	goos := p.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	switch goos {
	case "linux":
		return p.underLinux(dir)
	case "darwin":
		return p.underDarwin(dir)
	default:
		return nil, fmt.Errorf("kit: no process probe for %s", goos)
	}
}

func (p *ProcProbe) underLinux(dir string) ([]Proc, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("read /proc: %w", err)
	}
	base := resolvePath(dir)
	var out []Proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		cwd, err := os.Readlink(filepath.Join("/proc", e.Name(), "cwd"))
		if err != nil {
			continue
		}
		if !DirContains(base, resolvePath(cwd)) {
			continue
		}
		out = append(out, Proc{PID: pid, Exe: p.readExe(pid), Args: p.readArgs(pid)})
	}
	return out, nil
}

func (p *ProcProbe) readExe(pid int) string {
	exe, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
	if err != nil {
		return ""
	}
	return filepath.Base(exe)
}

func (p *ProcProbe) readArgs(pid int) []string {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil
	}
	parts := bytes.Split(raw, []byte{0})
	var out []string
	for _, b := range parts {
		if len(b) > 0 {
			out = append(out, string(b))
		}
	}
	return out
}

// underDarwin uses `lsof -a -d cwd -F pn`: one `p<pid>` line per process, one
// `n<path>` line for its current directory.
func (p *ProcProbe) underDarwin(dir string) ([]Proc, error) {
	cmd := exec.Command("lsof", "-a", "-d", "cwd", "-F", "pn")
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("lsof: %w", err)
	}
	return ParseLsofCwd(raw, dir), nil
}

// ParseLsofCwd reads `lsof -a -d cwd -F pn` output and returns the processes
// whose current directory is under dir. The same output comes from a remote
// host over ssh, so both read it the same way.
func ParseLsofCwd(raw []byte, dir string) []Proc {
	base := resolvePath(dir)
	var out []Proc
	var cur Proc
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			if cur.PID != 0 {
				out = appendProc(out, base, cur)
			}
			pid, _ := strconv.Atoi(line[1:])
			cur = Proc{PID: pid}
		case 'n':
			cur.Exe = line[1:] // temporarily hold the cwd path
		}
	}
	if cur.PID != 0 {
		out = appendProc(out, base, cur)
	}
	return out
}

func appendProc(out []Proc, base string, cur Proc) []Proc {
	if DirContains(base, resolvePath(cur.Exe)) {
		out = append(out, cur)
	}
	return out
}

// resolvePath makes a best-effort absolute, symlink-resolved path. A path that
// does not exist is returned cleaned, not dropped, so a stale entry still
// compares.
func resolvePath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return filepath.Clean(p)
}

// DirContains reports whether target is base or lives below it. Both are
// symlink-resolved first so a session's directory and a process's working
// directory compare by what they are, not by how they were named.
func DirContains(base, target string) bool {
	b := resolvePath(base)
	t := resolvePath(target)
	if b == t {
		return true
	}
	return strings.HasPrefix(t, b+string(filepath.Separator))
}
