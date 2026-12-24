package opencode

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// The supported-runtime check (muster #667): the `opencode` versions this
// driver runs sessions on. A build outside them is refused by name — the row
// that says whether a session can start is unavailable with a typed cause, a
// create is refused before any side effect, and a binary swapped under a running
// service is judged again rather than trusted from start-up.
//
// Everything here is one variable plus the reading of it: the supported set (a
// 1.x range plus the one admitted 2.x build, muster #704), the parse, and a
// small gate that remembers a verdict only while the binary file it was made
// against is unchanged.

// versionRange is an inclusive lower bound and an exclusive upper bound. Both
// bounds and the versions they are compared against are three-field integers:
// a leading `v` and any `-suffix` or build metadata are ignored, so
// `1.19.6`, `v1.19.6` and `1.19.6-nightly.4` all compare as 1.19.6.
type versionRange struct {
	min   semver
	below semver
}

// semver is a parsed runtime version. set is false for text no version could be
// read from; such a version is never compared — see supports.
type semver struct {
	major, minor, patch int
	set                 bool
}

func (v semver) less(o semver) bool {
	switch {
	case v.major != o.major:
		return v.major < o.major
	case v.minor != o.minor:
		return v.minor < o.minor
	default:
		return v.patch < o.patch
	}
}

func (v semver) String() string {
	return strconv.Itoa(v.major) + "." + strconv.Itoa(v.minor) + "." + strconv.Itoa(v.patch)
}

// supportedVersions is the set of opencode versions this driver runs sessions
// on (muster #667, #704): a range on the 1.x line the driver was written for,
// plus the single 2.x build the gated suite measured and the ADR names — exactly
// one. A 2.x version nobody measured must not ride in on a neighbour's evidence
// (ADR 575), so 2.6.6 is an exact version and not the head of a range.
type supportedVersions struct {
	ranges []versionRange
	exact  []semver
}

// supportedRuntime is the ONE place the versions this driver supports live
// (muster #667, #704). The floor is 1.19.4, the first 1.19.x release built on
// the Bun the driver relies on (docs/install.md); 2.6.6 is the one 2.x build
// admitted, by hand, on the strength of the full gated suite on both lines.
var supportedRuntime = supportedVersions{
	ranges: []versionRange{{
		min:   semver{major: 1, minor: 19, patch: 4, set: true},
		below: semver{major: 2, minor: 0, patch: 0, set: true},
	}},
	exact: []semver{{major: 2, minor: 6, patch: 6, set: true}},
}

// supports reports whether v is one this driver supports: inside one of the
// ranges, or equal to one of the exact versions. A version that could not be
// read is NOT refused: "no version I could read" and "a version I do not
// support" are different facts, and only the second is a refusal.
func (s supportedVersions) supports(v semver) bool {
	if !v.set {
		return true
	}
	for _, r := range s.ranges {
		if !v.less(r.min) && v.less(r.below) {
			return true
		}
	}
	for _, e := range s.exact {
		if v == e {
			return true
		}
	}
	return false
}

// String names the set the way a person reads it, for a reason or a doctor row:
// "1.19.4 or newer, but older than 2.0.0, or exactly 2.6.6". It never names a
// path.
func (s supportedVersions) String() string {
	parts := make([]string, 0, len(s.ranges)+len(s.exact))
	for _, r := range s.ranges {
		parts = append(parts, r.String())
	}
	for _, e := range s.exact {
		parts = append(parts, "exactly "+e.String())
	}
	return strings.Join(parts, ", or ")
}

// String names one range the way a person reads it, for a reason or a doctor
// row. It never names a path.
func (r versionRange) String() string {
	return fmt.Sprintf("%s or newer, but older than %s", r.min, r.below)
}

// versionToken matches the version part of a `--version` line. Anchored at the
// start of a whitespace field, so `1.19.6` and `v2.0.1` match and `no-version`
// does not; the third field must be present, so the two-field `1.0` a stand-in
// prints does not match and is read as unknown.
var versionToken = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)`)

// parseRuntimeVersion reads the first version it can find in a `--version`
// line, scanning whitespace-separated fields left to right so a program name
// before the number (`opencode 1.19.6`) does not hide it. No version at all
// reads as the unset semver, which supports treats as "not refused".
func parseRuntimeVersion(out string) semver {
	for _, field := range strings.Fields(out) {
		m := versionToken.FindStringSubmatch(field)
		if m == nil {
			continue
		}
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		patch, _ := strconv.Atoi(m[3])
		return semver{major: major, minor: minor, patch: patch, set: true}
	}
	return semver{}
}

// JudgeRuntimeVersion is parseRuntimeVersion plus the supported-range test, for
// a caller outside this package (the doctor's version row) that must reach the
// same verdict the driver does. version is the number it read (empty when none);
// supported is the driver's answer; known is false when no version could be
// read, in which case supported is true (not refused) and version is empty.
func JudgeRuntimeVersion(text string) (version string, supported, known bool) {
	v := parseRuntimeVersion(text)
	if !v.set {
		return "", true, false
	}
	return v.String(), supportedRuntime.supports(v), true
}

// SupportedRuntimeRange names the versions this driver supports, for a message
// a person reads. It is the same variable the check uses, so the answer and the
// prose cannot drift apart (muster #667).
func SupportedRuntimeRange() string { return supportedRuntime.String() }

// runtimeFingerprint identifies the binary file a verdict was made against: its
// size, modification time and mode. Any of them moving is a binary that may
// have been replaced, so the verdict is taken again (muster #667). ok is false
// when the file could not be stat'd, in which case nothing is judged.
type runtimeFingerprint struct {
	ok    bool
	size  int64
	mtime time.Time
	mode  os.FileMode
}

func fingerprintOf(path string) runtimeFingerprint {
	fi, err := os.Stat(path)
	if err != nil {
		return runtimeFingerprint{}
	}
	return runtimeFingerprint{ok: true, size: fi.Size(), mtime: fi.ModTime(), mode: fi.Mode()}
}

func (f runtimeFingerprint) same(o runtimeFingerprint) bool {
	return f.ok && o.ok && f.size == o.size && f.mtime.Equal(o.mtime) && f.mode == o.mode
}

// versionRetryGap bounds how often a probe that did not answer is tried again.
// A failed probe is not a verdict, so without it an unreachable binary would be
// probed on every list; a working one answers once and is remembered until the
// file changes.
const versionRetryGap = 10 * time.Second

// versionGate holds the driver's last judgement about whether its binary is a
// supported version, keyed to the file it was made against (muster #667).
//
// check costs one os.Stat while the binary is unchanged — the common case for
// every list, health read and start — and re-runs the probe only when the file
// moved. A probe that did not answer is NOT stored as a verdict: a list or a
// health read waits out versionRetryGap before trying again, so a broken binary
// is not exec'd on every ask, while a start ignores the gap so a refusal cannot
// hide behind it. A probe the caller cancelled is not even a failed probe, and
// never defers the next one.
type versionGate struct {
	mu      sync.Mutex // guards the verdict held for probed
	probed  runtimeFingerprint
	version semver
	judged  bool

	// probeMu serializes the probe itself, so a slow one is run once while
	// other callers wait for its verdict rather than each starting their own.
	probeMu   sync.Mutex
	lastProbe time.Time // a failed probe's time; bounds the retry
}

// seed records the verdict taken at start-up: fingerprint was read BEFORE the
// probe that produced v. A fingerprint that could not be taken leaves the gate
// unjudged, so the first check probes (and locks the verdict to the file).
func (g *versionGate) seed(fingerprint runtimeFingerprint, v semver) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.probed, g.version, g.judged = fingerprint, v, fingerprint.ok
}

// check reports the binary's version and whether it was read, for a list or a
// health read. A probe that failed a moment ago is not retried before
// versionRetryGap, so an unreachable binary is not exec'd on every ask.
func (g *versionGate) check(ctx context.Context, bin string, timeout time.Duration) (semver, bool) {
	return g.judge(ctx, bin, timeout, false)
}

// checkForStart is check for a caller that is about to start a session. It
// ignores the retry gap: a start must have a verdict for the file it is about
// to run, so a file with no verdict is probed now however recently a probe
// failed (muster #667). A probe of its own that does not answer is still not a
// verdict — the caller's rule — so this can only make a refusal more likely,
// never a wrong one.
func (g *versionGate) checkForStart(ctx context.Context, bin string, timeout time.Duration) (semver, bool) {
	return g.judge(ctx, bin, timeout, true)
}

// judge is the one place a probe is run for this gate. ignoreGap is true for a
// start, which must not be answered "unknown" because of the retry gap.
func (g *versionGate) judge(ctx context.Context, bin string, timeout time.Duration, ignoreGap bool) (semver, bool) {
	g.mu.Lock()
	held := g.judged && fingerprintOf(bin).same(g.probed)
	v := g.version
	g.mu.Unlock()
	if held {
		return v, true
	}

	g.probeMu.Lock()
	defer g.probeMu.Unlock()
	// Re-check under probeMu: another caller may have refreshed the verdict
	// while this one waited for the lock.
	fingerprint := fingerprintOf(bin)
	if !fingerprint.ok {
		return semver{}, false
	}
	g.mu.Lock()
	held = g.judged && fingerprint.same(g.probed)
	v = g.version
	last := g.lastProbe
	g.mu.Unlock()
	if held {
		return v, true
	}
	// A probe that failed a moment ago is not retried on every ask — except by
	// a start, which must not accept "unknown" because of that memory.
	if !ignoreGap && !last.IsZero() && time.Since(last) < versionRetryGap {
		return semver{}, false
	}
	avail := probe(ctx, bin, timeout)
	if !avail.Installed {
		// A probe the CALLER gave up on is not a failed probe: it says nothing
		// about the binary, so it must not defer the next one and open a window
		// for an unsupported start (muster #667). The same distinction
		// internal/drivers/tmux/agentprogram.go makes for the agent program.
		if ctx.Err() == nil {
			g.mu.Lock()
			g.lastProbe = time.Now()
			g.mu.Unlock()
		}
		return semver{}, false
	}
	read := parseRuntimeVersion(avail.Version)
	// The fingerprint was taken before the probe, so the verdict is paired
	// with the bytes that were actually run.
	g.mu.Lock()
	g.probed, g.version, g.judged = fingerprint, read, true
	g.lastProbe = time.Time{}
	g.mu.Unlock()
	return read, true
}

// held reports the version judged for the binary, if a verdict is still held for
// the file as it stands. It costs one os.Stat and never probes: a caller that
// must not run the binary (Capabilities, muster #704) reads the last verdict
// rather than asking for a fresh one. ok is false when no verdict is held for
// the file now, in which case there is no claim about its version.
func (g *versionGate) held(bin string) (semver, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.judged || !fingerprintOf(bin).same(g.probed) {
		return semver{}, false
	}
	return g.version, true
}

// RuntimeRefusal reports whether this driver's runtime is a version outside the
// range it supports, right now (driver.RuntimeRefusalReporter, muster #667).
//
// A shared driver (WithBaseURL) has no binary of its own to read, so it is
// never refused. Otherwise the gate re-reads the file when it changed and a
// version outside supportedRuntime is refused with CauseUnsupportedVersion. The
// reason names the version found and the range supported, never a path, and it
// says what to do about it.
//
// A runtime that could not be read — the file is gone, or the probe did not
// answer — is NOT refused. The two facts are told apart on purpose: a probe's
// bad day must not take a runtime offline.
func (d *Driver) RuntimeRefusal(ctx context.Context) (cause fleet.UnavailableCause, reason string, refused bool) {
	if d.baseURL != "" {
		return "", "", false
	}
	v, ok := d.runtimeGate.check(ctx, d.bin, d.probeTimeout)
	return d.refuse(v, ok)
}

// refuse is the reading-to-answer mapping both the reporter and a start use. A
// reading that could not be made, or a version inside the range, is not a
// refusal; only a version positively read and outside the range is.
func (d *Driver) refuse(v semver, ok bool) (fleet.UnavailableCause, string, bool) {
	if !ok || supportedRuntime.supports(v) {
		return "", "", false
	}
	return fleet.CauseUnsupportedVersion, fmt.Sprintf(
		"the opencode runtime on this machine is version %s, and this service supports %s; "+
			"install a supported version, or point FLEET_OPENCODE_BIN at one, and the runtime becomes available without a restart",
		v, supportedRuntime), true
}

// requireSupportedRuntime is the backstop every start runs first: the same
// refusal RuntimeRefusal reports, as the *fleet.Error a caller of a create or a
// revive gets (muster #667). The service refuses most creates earlier, from the
// runtime's row; this catches the rest — a binary swapped while a start is in
// flight, or a driver asked directly — before any side effect.
//
// Unlike the reporter it does NOT honour the retry gap (checkForStart): a start
// must have a verdict for the file it is about to run, so a probe that failed a
// moment ago cannot let an unsupported binary start. A start whose own probe
// does not answer is still not refused — but it says so, in the log (muster
// #704): "could not read the version" and "a version I do not support" are
// different facts, and a silent start on the first would hide the gate's own
// blindness behind the same calm as a supported one.
func (d *Driver) requireSupportedRuntime(ctx context.Context) error {
	if d.baseURL != "" {
		return nil
	}
	v, ok := d.runtimeGate.checkForStart(ctx, d.bin, d.probeTimeout)
	_, reason, refused := d.refuse(v, ok)
	if refused {
		return &fleet.Error{
			Kind:    fleet.ErrorUnsupported,
			Machine: d.machine,
			Reason:  fleet.ReasonRuntimeUnavailable,
			Message: reason,
		}
	}
	if !v.set {
		// Not a refusal — a runtime whose version the service could not read is
		// not refused on that account (docs/install.md, muster #667). The start
		// is allowed, and the line it runs on is decided by runtimeWireFor.
		d.say("opencode: started the runtime without reading its version, so its wire is assumed to be the 1.x line; "+
			"the runtime at %s did not answer a version this service could read", d.bin)
	}
	return nil
}

// runtimeWireFor reports the wire protocol of the runtime a start will run on
// (muster #696): the 2.x line when the binary's version reads as 2.x, the 1.x
// line this driver was written for otherwise — including a version that could
// not be read, which is not a claim about the binary.
//
// In shared mode the protocol is the shared server's own, fixed by the caller
// that built it (WithBaseURL defaults to the 1.x line).
func (d *Driver) runtimeWireFor(ctx context.Context) wireProtocol {
	if d.baseURL != "" {
		if d.shared == nil {
			return wire1
		}
		return d.shared.wire
	}
	v, _ := d.runtimeGate.checkForStart(ctx, d.bin, d.probeTimeout)
	return wireForVersion(v)
}

// wireForCapabilities reports the wire protocol Capabilities should describe
// (muster #704). It differs from runtimeWireFor in one way: it must not run the
// binary, and it is not on a path that may block on a probe — Capabilities
// takes no context. So an isolated driver reads the LAST verdict the gate holds
// for the binary (one os.Stat), and a driver that has not judged the binary yet
// falls back to the 1.x line, the same "no claim" default runtimeWireFor makes
// for a version that could not be read. A shared driver keeps its caller's wire.
func (d *Driver) wireForCapabilities() wireProtocol {
	if d.baseURL != "" {
		if d.shared == nil {
			return wire1
		}
		return d.shared.wire
	}
	v, ok := d.runtimeGate.held(d.bin)
	if !ok {
		return wire1
	}
	return wireForVersion(v)
}
