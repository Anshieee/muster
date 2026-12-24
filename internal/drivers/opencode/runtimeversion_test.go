package opencode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #667, #704: the supported-runtime check. The table pins the supported
// set (a 1.x range plus one admitted 2.x build), the parse and the judge; the
// driver tests then prove the two ends of the ask — a runtime outside the set is
// refused by name before any side effect, and a binary swapped under a running
// driver is judged again rather than trusted. The refused 2.x used throughout is
// 2.6.5, the neighbour of the admitted 2.6.6: admitting one build must not admit
// the line.

func TestParseRuntimeVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  string
		want semver
	}{
		{"a bare number", "1.19.6", semver{major: 1, minor: 19, patch: 6, set: true}},
		{"a leading v", "v1.19.6", semver{major: 1, minor: 19, patch: 6, set: true}},
		{"a program name first", "fake-opencode 1.19.6", semver{major: 1, minor: 19, patch: 6, set: true}},
		{"a later line", "opencode v2.0.1", semver{major: 2, minor: 0, patch: 1, set: true}},
		{"a suffix is ignored", "1.19.6-nightly.4", semver{major: 1, minor: 19, patch: 6, set: true}},
		{"two fields are not a version", "1.0", semver{}},
		{"a stand-in's four-number line is read from the front", "stand-in 1.0", semver{}},
		{"nothing", "", semver{}},
		{"words only", "no-version-here", semver{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseRuntimeVersion(tc.out); got != tc.want {
				t.Errorf("parseRuntimeVersion(%q) = %+v, want %+v", tc.out, got, tc.want)
			}
		})
	}
}

// The ONE place the supported set lives. A change to supportedRuntime must move
// these rows; a version no parse could read is never refused. muster #704 admits
// exactly 2.6.6, so its neighbours on the 2.x line are refused.
func TestSupportedRuntimeRange(t *testing.T) {
	for _, tc := range []struct {
		version   semver
		supported bool
	}{
		{semver{major: 1, minor: 18, patch: 3, set: true}, false},
		{semver{major: 1, minor: 19, patch: 3, set: true}, false},
		{semver{major: 1, minor: 19, patch: 4, set: true}, true},
		{semver{major: 1, minor: 19, patch: 6, set: true}, true},
		{semver{major: 1, minor: 99, patch: 0, set: true}, true},
		{semver{major: 2, minor: 0, patch: 0, set: true}, false},
		{semver{major: 2, minor: 5, patch: 0, set: true}, false},
		{semver{major: 2, minor: 6, patch: 5, set: true}, false},
		{semver{major: 2, minor: 6, patch: 6, set: true}, true}, // the one admitted build
		{semver{major: 2, minor: 6, patch: 7, set: true}, false},
		{semver{major: 2, minor: 7, patch: 0, set: true}, false},
		{semver{}, true}, // unread: not a version, so not refused
	} {
		if got := supportedRuntime.supports(tc.version); got != tc.supported {
			t.Errorf("supports(%+v) = %v, want %v", tc.version, got, tc.supported)
		}
	}
	named := SupportedRuntimeRange()
	if !strings.Contains(named, "1.19.4") || !strings.Contains(named, "2.0.0") || !strings.Contains(named, "2.6.6") {
		t.Errorf("SupportedRuntimeRange() = %q, want it to name both bounds and the admitted build", named)
	}
}

func TestJudgeRuntimeVersion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		out       string
		version   string
		supported bool
		known     bool
	}{
		{"a supported line", "fake-opencode 1.19.6", "1.19.6", true, true},
		{"the admitted 2.x build", "fake-opencode 2.6.6", "2.6.6", true, true},
		{"an unsupported line", "fake-opencode 2.6.5", "2.6.5", false, true},
		{"an unparseable line", "stand-in 1.0", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version, supported, known := JudgeRuntimeVersion(tc.out)
			if version != tc.version || supported != tc.supported || known != tc.known {
				t.Errorf("JudgeRuntimeVersion(%q) = (%q, %v, %v), want (%q, %v, %v)",
					tc.out, version, supported, known, tc.version, tc.supported, tc.known)
			}
		})
	}
}

// A verdict is held while the file it was made against is unchanged, so a list
// or a health read costs nothing; when the file moves the probe runs again. The
// script here always fails, so "held" is visible: the seeded verdict comes back
// without a probe, and any change to the bytes falls through to a failed probe.
func TestVersionGate_HoldsAVerdictWhileTheFileIsUnchanged(t *testing.T) {
	skipOnWindows(t, "the stand-in binary is a shell script")
	dir := t.TempDir()
	bin := writeVersionStandIn(t, dir, "#!/bin/sh\nexit 1\n")

	g := &versionGate{}
	g.seed(fingerprintOf(bin), semver{major: 1, minor: 19, patch: 6, set: true})

	if v, ok := g.check(context.Background(), bin, time.Second); !ok || v != (semver{major: 1, minor: 19, patch: 6, set: true}) {
		t.Fatalf("check on an unchanged file = (%+v, %v), want the held verdict back without a probe", v, ok)
	}

	// A new byte length is a binary that may have been replaced: the probe runs,
	// the script fails, and there is no verdict to hold.
	writeVersionStandIn(t, dir, "#!/bin/sh\n# a longer file\nexit 1\n")
	if v, ok := g.check(context.Background(), bin, time.Second); ok {
		t.Fatalf("check after a change = (%+v, %v), want a failed probe, not a held verdict", v, ok)
	}
}

// A probe that did not answer is not a verdict, so a broken binary is not probed
// on every ask: the next check inside versionRetryGap is bounded, and one past it
// tries again.
func TestVersionGate_AFailedProbeIsNotAVerdict(t *testing.T) {
	skipOnWindows(t, "the stand-in binary is a shell script")
	bin := writeVersionStandIn(t, t.TempDir(), "#!/bin/sh\nexit 1\n")
	g := &versionGate{}

	if _, ok := g.check(context.Background(), bin, time.Second); ok {
		t.Fatal("a failing binary answered a version")
	}
	if g.judged {
		t.Error("a failed probe was stored as a verdict")
	}
	if g.lastProbe.IsZero() {
		t.Error("a failed probe did not stamp a retry time, so it would be probed on every ask")
	}

	// Bounded: a check moments later does not probe again, so lastProbe does not move.
	stamped := g.lastProbe
	if _, ok := g.check(context.Background(), bin, time.Second); ok {
		t.Fatal("a failing binary answered a version on the retry-bounded ask")
	}
	if !g.lastProbe.Equal(stamped) {
		t.Error("a failed probe was retried inside the gap")
	}

	// Past the gap, it is tried again — and stamps a new time.
	g.mu.Lock()
	g.lastProbe = time.Now().Add(-2 * versionRetryGap)
	g.mu.Unlock()
	if _, ok := g.check(context.Background(), bin, time.Second); ok {
		t.Fatal("a failing binary answered a version after the gap")
	}
	if g.lastProbe.Before(stamped) {
		t.Error("the retry past the gap did not stamp a new time")
	}
}

// End to end: a runtime outside the supported line is refused by name, the row
// and a create say so, and the refusal costs nothing — no session directory, no
// process. The version is the stand-in's, set through the same environment a real
// binary's version is a property of.
func TestRuntimeRefusal_UnsupportedRuntimeRefusesCreateAndSaysWhy(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.5")
	d, root := newIsolatedDriver(t)

	cause, reason, refused := d.RuntimeRefusal(context.Background())
	if !refused || cause != fleet.CauseUnsupportedVersion {
		t.Fatalf("RuntimeRefusal = (%q, %q, %v), want unsupported-version and refused", cause, reason, refused)
	}
	if !strings.Contains(reason, "2.6.5") || !strings.Contains(reason, "1.19.4") || !strings.Contains(reason, "2.0.0") || !strings.Contains(reason, "2.6.6") {
		t.Errorf("reason = %q, want it to name the version found and the set supported (including the admitted 2.6.6)", reason)
	}
	if strings.Contains(reason, root) || strings.Contains(reason, string(os.PathSeparator)+"opencode") {
		t.Errorf("reason = %q, want no filesystem path", reason)
	}

	_, err := d.Create(context.Background(), testReq, "unsupported-version-1",
		fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("Create = %v, want a *fleet.Error", err)
	}
	if fe.Kind != fleet.ErrorUnsupported || fe.Retryable || fe.Reason != fleet.ReasonRuntimeUnavailable {
		t.Errorf("Create = %+v, want 501-equivalent unsupported, not retryable, runtime-unavailable", fe)
	}
	if !strings.Contains(fe.Message, "2.6.5") {
		t.Errorf("message = %q, want it to name the unsupported version", fe.Message)
	}

	// Before any side effect: the gate runs at the top of the start, so a refused
	// create leaves the session root as it found it and starts no engine.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("a refused create left %d entries under the session root: %v", len(entries), entries)
	}
	if len(d.live) != 0 {
		t.Errorf("a refused create started %d engines", len(d.live))
	}
}

// An already-running engine is adopted even when the runtime the restarted
// service reads is unsupported (muster #667): the gate refuses to START a
// session, never to adopt one, so a restart beside a live engine loses nothing.
func TestRuntimeRefusal_AnUnsupportedRuntimeStillAdoptsALiveEngine(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	state := t.TempDir()

	// The service that started the engine ran a supported build.
	t.Setenv("FAKE_OPENCODE_VERSION", "1.19.6")
	d1 := newStateDriver(t, state, WithAdoption(true))
	sess := mustCreate(t, d1, "k-adopt", fleet.SessionSpec{Name: "keeper"})
	before := inside(t, d1, sess.ID)
	t.Cleanup(func() { killGroupOf(before.Pid) })
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if !alive(before.Pid) {
		t.Fatal("the engine was stopped by a clean stop of the service")
	}

	// The restarted service reads a 2.x binary outside the set: it must still
	// adopt the engine.
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.5")
	d2 := newStateDriver(t, state, WithAdoption(true))
	t.Cleanup(func() { _ = d2.Shutdown() })

	if _, _, refused := d2.RuntimeRefusal(context.Background()); !refused {
		t.Fatal("the restarted driver did not read the 2.x binary as unsupported")
	}
	got, ok := listed(t, d2)[sess.ID]
	if !ok {
		t.Fatal("an unsupported runtime lost a session that was already running")
	}
	if got.State.Status != fleet.StatusIdle || got.Name != "keeper" {
		t.Errorf("listed as %+v (%s); want the adopted session, idle", got.State.Status, got.State.Evidence)
	}
	if after := inside(t, d2, sess.ID); after.Pid != before.Pid {
		t.Errorf("pid %d after the restart, %d before: the engine was started again instead of adopted", after.Pid, before.Pid)
	}
}

// A binary swapped under a running driver is judged again, not trusted from
// start-up: the same driver goes from available to refused with no restart, and
// back again when the supported binary is put back.
func TestRuntimeRefusal_ASwapIsJudgedAgainWithoutARestart(t *testing.T) {
	skipOnWindows(t, "the stand-in binary is a shell script")
	dir := t.TempDir()
	bin := writeVersionStandIn(t, dir, "#!/bin/sh\necho fake-opencode 1.19.6\n")

	d, _ := newIsolatedDriver(t, WithBinary(bin))
	if _, _, refused := d.RuntimeRefusal(context.Background()); refused {
		t.Fatal("a supported runtime was refused at start-up")
	}

	// The swap: different bytes, so the fingerprint moves and the probe runs.
	writeVersionStandIn(t, dir, "#!/bin/sh\n# swapped for an unsupported build\necho fake-opencode 2.6.5\n")
	cause, reason, refused := d.RuntimeRefusal(context.Background())
	if !refused || cause != fleet.CauseUnsupportedVersion || !strings.Contains(reason, "2.6.5") {
		t.Fatalf("after the swap: RuntimeRefusal = (%q, %q, %v), want unsupported-version naming 2.6.5", cause, reason, refused)
	}

	// Put a supported binary back: the refusal clears, still with no restart.
	writeVersionStandIn(t, dir, "#!/bin/sh\necho fake-opencode 1.19.6 restored\n")
	if _, _, refused := d.RuntimeRefusal(context.Background()); refused {
		t.Fatal("the refusal did not clear when a supported binary was put back")
	}
}

// A read the CALLER cancelled says nothing about the binary, so it must not
// open a retry window an unsupported start can slip through (muster #667): a
// 1.19.6 binary swapped for 2.6.5 is refused by the very next start even though
// a list read was cancelled in between. The window this closes is the one
// gap-probe.go.txt at the rework review demonstrated.
func TestRuntimeRefusal_ACancelledReadDoesNotOpenAStartWindow(t *testing.T) {
	skipOnWindows(t, "the stand-in binary is a shell script")
	dir := t.TempDir()
	bin := writeVersionStandIn(t, dir, "#!/bin/sh\necho fake-opencode 1.19.6\n")

	d, _ := newIsolatedDriver(t, WithBinary(bin))
	if _, _, refused := d.RuntimeRefusal(context.Background()); refused {
		t.Fatal("a supported runtime was refused at start-up")
	}

	writeVersionStandIn(t, dir, "#!/bin/sh\n# swapped for an unsupported build\necho fake-opencode 2.6.5\n")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, refused := d.RuntimeRefusal(ctx); refused {
		t.Fatal("a read made with a cancelled context reported a refusal")
	}

	_, err := d.Create(context.Background(), testReq, "cancelled-read-window",
		fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported || fe.Reason != fleet.ReasonRuntimeUnavailable {
		t.Fatalf("Create = %v, want an unsupported refusal right after a cancelled read", err)
	}
	if !strings.Contains(fe.Message, "2.6.5") {
		t.Errorf("message = %q, want it to name the unsupported version", fe.Message)
	}
	if len(d.live) != 0 {
		t.Errorf("a refused create started %d engines", len(d.live))
	}
}

// A probe that timed out by ITSELF is a real failure, remembered so a list does
// not re-exec a broken binary on every ask — but a start must not be answered
// "unknown" because of that memory, or a 2.x binary would start for the retry
// window (muster #667). The stand-in hangs on its first run and answers on the
// next, so the read times out and the start can still read the version.
func TestRuntimeRefusal_ASelfTimedOutProbeDoesNotOpenAStartWindow(t *testing.T) {
	skipOnWindows(t, "the stand-in binary is a shell script")
	dir := t.TempDir()
	bin := writeVersionStandIn(t, dir, "#!/bin/sh\necho fake-opencode 1.19.6\n")

	d, _ := newIsolatedDriver(t, WithBinary(bin), WithProbeTimeout(time.Second))
	if _, _, refused := d.RuntimeRefusal(context.Background()); refused {
		t.Fatal("a supported runtime was refused at start-up")
	}

	marker := dir + "/ran"
	writeVersionStandIn(t, dir, "#!/bin/sh\n"+
		"if [ ! -e '"+marker+"' ]; then\n"+
		"  : > '"+marker+"'\n"+
		"  exec sleep 30\n"+
		"fi\n"+
		"echo fake-opencode 2.6.5\n")

	if _, _, refused := d.RuntimeRefusal(context.Background()); refused {
		t.Fatal("a probe that did not answer was read as a refusal")
	}

	_, err := d.Create(context.Background(), testReq, "self-timeout-window",
		fleet.SessionSpec{Cwd: fleet.AbsolutePath(t.TempDir())})
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnsupported || fe.Reason != fleet.ReasonRuntimeUnavailable {
		t.Fatalf("Create = %v, want an unsupported refusal right after a self-timed-out probe", err)
	}
	if !strings.Contains(fe.Message, "2.6.5") {
		t.Errorf("message = %q, want it to name the unsupported version", fe.Message)
	}
	if len(d.live) != 0 {
		t.Errorf("a refused create started %d engines", len(d.live))
	}
}

// A start whose runtime the service could NOT read a version from is not refused
// (docs/install.md, muster #667) — but it says so (muster #704), because "could
// not read" and "a version I do not support" are different facts and a silent
// start on the first would hide the gate's blindness behind the same calm as a
// supported one. A supported start says nothing.
func TestRuntimeRefusal_AnUnreadableVersionIsNotRefusedButSaysSo(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")

	var sink logSink
	// The stand-in reports a line no version can be read from ("fake-opencode
	// unreadable"), which is the same "no version" a probe that did not answer
	// gives.
	t.Setenv("FAKE_OPENCODE_VERSION", "unreadable")
	d, _ := newIsolatedDriver(t, WithLogf(sink.add))

	if _, _, refused := d.RuntimeRefusal(context.Background()); refused {
		t.Fatal("a runtime whose version could not be read was refused")
	}
	if err := d.requireSupportedRuntime(context.Background()); err != nil {
		t.Fatalf("a start whose version could not be read was refused: %v", err)
	}
	if !logSinkHas(sink, "without reading its version") {
		t.Errorf("no line about the unread version; log = %q", sink.lines)
	}

	// A supported runtime is silent: the notice is for the unread case only.
	var quiet logSink
	t.Setenv("FAKE_OPENCODE_VERSION", "1.19.6")
	d2, _ := newIsolatedDriver(t, WithLogf(quiet.add))
	if err := d2.requireSupportedRuntime(context.Background()); err != nil {
		t.Fatalf("a supported runtime was refused: %v", err)
	}
	if logSinkHas(quiet, "without reading its version") {
		t.Errorf("a supported runtime still said it could not read the version: %q", quiet.lines)
	}
}

func logSinkHas(l logSink, substr string) bool {
	for _, line := range l.lines {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

// writeVersionStandIn writes an executable stand-in at dir/opencode and returns
// its path. Each call rewrites the same path, so a caller can change the file a
// gate was seeded against.
func writeVersionStandIn(t *testing.T, dir, script string) string {
	t.Helper()
	bin := filepath.Join(dir, "opencode")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}
