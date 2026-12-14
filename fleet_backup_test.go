package fleet_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scripts/fleet-backup.sh archives a state directory while the service is still
// writing to it, so GNU tar can catch a file mid-write and exit 1 ("file
// changed as we read it"). #579: that exit is a warning, not a failure — the
// archive is complete apart from the file it caught, so the backup must be
// kept (and its stderr reported), not thrown away. Exit 2 and above stays
// fatal, and the archive is listed back so a truncated one still fails.
//
// These tests run the script for real: a local health endpoint, a real
// checksum, and — on a GNU tar host — a writer appending to a large file while
// the archive is taken. Fakes cover the branches a live race cannot force.

func requireBackupTool(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is not installed; the CI runner has it", name)
		}
	}
}

// requireGNUTar skips on a host whose tar is BSD tar: the exit-1 warning this
// issue is about is GNU tar's. BSD tar is not wrong here, it just cannot
// reproduce the defect.
func requireGNUTar(t *testing.T) {
	t.Helper()
	requireBackupTool(t, "tar")
	out, err := exec.Command("tar", "--version").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "GNU tar") {
		t.Skip("tar on PATH is not GNU tar; this defect is GNU tar's exit 1")
	}
}

// backupTarget is the minimum a "local" target needs: a binary to checksum and
// copy, a state directory, and a health endpoint whose body carries a build.
type backupTarget struct {
	home, bin, state, healthURL string
}

func newBackupTarget(t *testing.T) backupTarget {
	t.Helper()
	root := t.TempDir()
	b := backupTarget{
		home:  filepath.Join(root, "home"),
		bin:   filepath.Join(root, "bin"),
		state: filepath.Join(root, "state"),
	}
	for _, d := range []string{b.home, b.bin, b.state} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(b.bin, "muster"), []byte("the irreplaceable binary\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"build":{"revision":"test-rev"}}`)
	}))
	t.Cleanup(srv.Close)
	b.healthURL = srv.URL + "/health"
	return b
}

// run drives the script with `local` as the target, optionally over the
// environment (a fake tar on PATH).
func (b backupTarget) run(t *testing.T, env ...string) (stdout, stderr string, code int) {
	t.Helper()
	script, err := filepath.Abs("scripts/fleet-backup.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, "local")
	cmd.Env = append(os.Environ(),
		"HOME="+b.home,
		"FLEET_BIN="+filepath.Join(b.bin, "muster"),
		"FLEET_STATE_DIR="+b.state,
		"FLEET_HEALTH_URL="+b.healthURL,
		"FLEET_HEALTH_TOKEN=test-token",
	)
	cmd.Env = append(cmd.Env, env...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	code = 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errOut.String(), code
}

// dest reads the backup directory out of the script's success line.
func dest(t *testing.T, stdout string) string {
	t.Helper()
	const marker = "backup: OK -> "
	for _, line := range strings.Split(stdout, "\n") {
		if strings.HasPrefix(line, marker) {
			return strings.TrimSpace(strings.TrimPrefix(line, marker))
		}
	}
	t.Fatalf("the backup did not report where it landed:\n%s", stdout)
	return ""
}

func writeFakeTar(t *testing.T, dir, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "tar"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeStateFile(t *testing.T, dir, name string, size int64) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(p, size); err != nil {
		t.Fatal(err)
	}
	return p
}

// archiveWhileWriting appends to data for the whole run, so tar is still
// reading it when the file changes. It returns the script's output; the caller
// asserts that GNU tar actually took the warning path.
func (b backupTarget) archiveWhileWriting(t *testing.T, data string) (stdout, stderr string, code int) {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		f, err := os.OpenFile(data, os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		chunk := bytes.Repeat([]byte("x"), 4096)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := f.Write(chunk); err != nil {
				return
			}
		}
	}()
	// Let the writer get in ahead of tar, so the file is being appended to
	// before tar takes its first stat of it.
	time.Sleep(50 * time.Millisecond)
	stdout, stderr, code = b.run(t)
	close(stop)
	<-done
	return stdout, stderr, code
}

func TestFleetBackupKeepsTheArchiveWhenTarSaysAFileChanged(t *testing.T) {
	requireGNUTar(t)
	requireBackupTool(t, "sh", "shasum", "curl")

	// 32 MiB of zeros is enough for tar to still be reading (and gzipping) the
	// file while the writer appends, without making every CI run pay for a
	// large archive.
	const size = 32 << 20

	// The race is real, so retry a couple of times if a fast host lets tar
	// finish the file before the writer's first append lands. A run that sees
	// the warning is the evidence this issue asks for.
	var stdout, stderr string
	var code int
	var archive string
	for attempt := 1; attempt <= 3; attempt++ {
		b := newBackupTarget(t)
		data := writeStateFile(t, b.state, "data", size)
		stdout, stderr, code = b.archiveWhileWriting(t, data)
		if code != 0 {
			t.Fatalf("attempt %d: exit %d — a file changing under a live archive is a warning, not a failure\nstdout:\n%s\nstderr:\n%s",
				attempt, code, stdout, stderr)
		}
		archive = dest(t, stdout)
		if _, err := os.Stat(filepath.Join(archive, "state.tgz")); err != nil {
			t.Fatalf("attempt %d: the archive was not kept: %v", attempt, err)
		}
		if strings.Contains(stderr, "changed as it was read") {
			break
		}
	}
	if !strings.Contains(stderr, "changed as it was read") {
		t.Fatalf("GNU tar did not report a mid-write file in 3 attempts; the warning path was never exercised\nstderr:\n%s", stderr)
	}
	out, err := exec.Command("tar", "-tzf", filepath.Join(archive, "state.tgz")).CombinedOutput()
	if err != nil {
		t.Fatalf("the kept archive does not list back: %v\n%s", err, out)
	}
}

func TestFleetBackupTreatsTarExitTwoAsFatal(t *testing.T) {
	requireBackupTool(t, "sh", "shasum", "curl")
	b := newBackupTarget(t)
	writeStateFile(t, b.state, "data", 1)

	dir := t.TempDir()
	writeFakeTar(t, dir, `#!/bin/sh
case " $* " in
  *" -czf "*) echo "tar: fatal archive error" >&2; exit 2 ;;
esac
exit 0
`)
	stdout, stderr, code := b.run(t, "PATH="+dir+":"+os.Getenv("PATH"))
	if code != 1 {
		t.Fatalf("exit %d, want 1 — tar exit 2 must stay fatal\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "tar exit 2") {
		t.Fatalf("the failure must name tar's exit status\nstderr:\n%s", stderr)
	}
}

func TestFleetBackupFailsWhenTheArchiveDoesNotListBack(t *testing.T) {
	requireBackupTool(t, "sh", "shasum", "curl")
	b := newBackupTarget(t)
	writeStateFile(t, b.state, "data", 1)

	// tar says it succeeded but leaves something it cannot read back — the
	// signature of a truncated stream (killed mid-write, or out of disk).
	dir := t.TempDir()
	writeFakeTar(t, dir, `#!/bin/sh
case " $* " in
  *" -czf "*)
    prev=
    for a in "$@"; do
      case "$prev" in -czf) printf 'not a tarball' > "$a" ;; esac
      prev=$a
    done
    exit 0 ;;
  *" -tzf "*) echo "tar: unexpected EOF in archive" >&2; exit 2 ;;
esac
exit 0
`)
	stdout, stderr, code := b.run(t, "PATH="+dir+":"+os.Getenv("PATH"))
	if code != 1 {
		t.Fatalf("exit %d, want 1 — an archive that does not list back is not a backup\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "does not list back") {
		t.Fatalf("the failure must say the archive could not be read back\nstderr:\n%s", stderr)
	}
}
