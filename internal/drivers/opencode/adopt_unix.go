//go:build unix

package opencode

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// adoptSupported is whether a server can outlive the service here.
const adoptSupported = true

var (
	credentialInEnv = regexp.MustCompile(`(?:^|\s)OPENCODE_SERVER_PASSWORD=([0-9a-f]{64})(?:\s|$)`)
	usernameInEnv   = regexp.MustCompile(`(?:^|\s)OPENCODE_SERVER_USERNAME=([^\s]+)(?:\s|$)`)
)

// readEngine reads the identity and the credential of one running server, for
// adoption (muster #576): the process must be a server of root (the same identity the
// start-up sweep uses, orphans.go), leading its own group, run by the user this
// service runs as, and — when bin is set — started from that binary. The credential and
// username are the engine's own, from its environment; every other variable is dropped
// where it is read. Nothing read here is put in an error.
func readEngine(pid int, root, bin string) (p serverProc, username, password string, err error) {
	line, pgid, err := engineLine(pid)
	if err != nil {
		return serverProc{}, "", "", err
	}
	if _, ok := servePort(line); !ok {
		return serverProc{}, "", "", errNotAServer
	}
	p, ok := serverFromLine(line, pid, pgid, root)
	if !ok {
		if envHidden(line) {
			return serverProc{}, "", "", errEnvUnreadable
		}
		return serverProc{}, "", "", errNotAServer
	}
	if bin != "" && !strings.Contains(line, bin) {
		return serverProc{}, "", "", errNotAServer
	}
	m := credentialInEnv.FindStringSubmatch(line)
	if m == nil {
		return serverProc{}, "", "", errNoCredential
	}
	if u := usernameInEnv.FindStringSubmatch(line); u != nil {
		username = u[1]
	}
	return p, username, m[1], nil
}

// engineLine is the command line followed by the environment of pid, and its process
// group, for a process of the service's own user. errNotAServer when there is no such
// process or its group is not its own; errOtherUser when it is another user's.
func engineLine(pid int) (line string, pgid int, err error) {
	switch runtime.GOOS {
	case "linux":
		dir := filepath.Join("/proc", strconv.Itoa(pid))
		info, err := os.Stat(dir)
		if err != nil {
			return "", 0, errNotAServer
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
			return "", 0, errOtherUser
		}
		stat, err := os.ReadFile(filepath.Join(dir, "stat"))
		if err != nil {
			return "", 0, errNotAServer
		}
		i := bytes.LastIndexByte(stat, ')')
		if i < 0 {
			return "", 0, errNotAServer
		}
		fields := strings.Fields(string(stat[i+1:]))
		if len(fields) < 3 {
			return "", 0, errNotAServer
		}
		if pgid, err = strconv.Atoi(fields[2]); err != nil || pgid != pid {
			return "", 0, errNotAServer
		}
		cmd, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil {
			return "", 0, errNotAServer
		}
		env, err := os.ReadFile(filepath.Join(dir, "environ"))
		if err != nil {
			return "", 0, errEnvUnreadable
		}
		return nulToSpace(cmd) + " " + nulToSpace(env), pgid, nil
	case "darwin":
		out, err := exec.Command("ps", "-ww", "-E", "-p", strconv.Itoa(pid), "-o", "pid=,pgid=,uid=,command=").Output()
		if err != nil {
			return "", 0, errNotAServer
		}
		_, pgid, uid, cmd, ok := splitPSLine(strings.TrimSpace(string(out)))
		if !ok || pgid != pid {
			return "", 0, errNotAServer
		}
		if uid != os.Getuid() {
			return "", 0, errOtherUser
		}
		return cmd, pgid, nil
	}
	return "", 0, errAdoptUnsupported
}

// pidAlive reports whether pid is a running process. A zombie is not one: where
// nothing reaps an orphan, signal 0 still reaches it for ever.
func pidAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	if runtime.GOOS == "linux" {
		if stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat")); err == nil {
			if i := bytes.LastIndexByte(stat, ')'); i >= 0 && len(stat) > i+2 && stat[i+2] == 'Z' {
				return false
			}
		}
	}
	return true
}
