// Package slicetest writes a stand-in systemd-run for tests: a shell script that
// answers the way the real one does, records how it was called, and starts no
// scope. A test injects it by path with the platform forced to linux, so the same
// tests run on Linux and macOS and none of them touches a user manager.
//
// It imports nothing of the package it stands in for, so every package that
// places runtimes can use it.
package slicetest

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Mode is how the stand-in answers.
type Mode int

const (
	// OK answers the version read and the probe, and execs any other command.
	OK Mode = iota
	// Refuse refuses every scope: a line on standard error and status 1.
	Refuse
	// LateRefuse answers the probe and refuses every real start.
	LateRefuse
	// Expand answers the probe with its argument altered, as a systemd-run that
	// expands its command line would.
	Expand
	// Hang never answers.
	Hang
)

// Stub is one stand-in.
type Stub struct {
	// Path is the script, to be named as the systemd-run to use.
	Path string
	log  string
}

// New writes a stand-in that reports systemd version 259.
func New(t testing.TB, mode Mode) Stub { return NewVersion(t, mode, "systemd 259 (259.1)") }

// NewVersion is New with the first line `--version` prints.
func NewVersion(t testing.TB, mode Mode, version string) Stub {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	dir := t.TempDir()
	s := Stub{Path: filepath.Join(dir, "systemd-run"), log: filepath.Join(dir, "calls")}
	probe := `printf '%s\n' "$1"; printf '0::/user.slice/%s/probe.scope\n' "$slice"; exit 0`
	real := `exec "$@"`
	switch mode {
	case Refuse:
		probe, real = `echo 'Failed to connect to bus' >&2; exit 1`, `echo 'Failed to connect to bus' >&2; exit 1`
	case LateRefuse:
		real = `echo 'Failed to start transient scope unit' >&2; exit 1`
	case Expand:
		probe = `printf '%s\n' 'muster$probe'; printf '0::/user.slice/%s/probe.scope\n' "$slice"; exit 0`
	case Hang:
		probe, real = `exec sleep 30`, `exec sleep 30`
	}
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> '" + s.log + "'\n" +
		"[ \"$1\" = --version ] && { echo '" + version + "'; exit 0; }\n" +
		"slice=\n" +
		"while [ $# -gt 0 ]; do\n" +
		"  a=$1; shift\n" +
		"  case \"$a\" in --slice=*) slice=${a#--slice=} ;; --) break ;; esac\n" +
		"done\n" +
		"if [ \"$1\" = sh ] && [ \"$2\" = -c ]; then\n" +
		"  case \"$3\" in *proc/self/cgroup*) shift 4; " + probe + " ;; esac\n" +
		"fi\n" +
		real + "\n"
	if err := os.WriteFile(s.Path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return s
}

// Calls is one line per invocation, its arguments joined with spaces.
func (s Stub) Calls() []string {
	raw, err := os.ReadFile(s.log)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
}

// Starts is Calls without the version reads and the probes: the commands that
// were started through the stand-in.
func (s Stub) Starts() []string {
	var out []string
	for _, c := range s.Calls() {
		if c == "--version" || strings.Contains(c, "/proc/self/cgroup") {
			continue
		}
		out = append(out, c)
	}
	return out
}
