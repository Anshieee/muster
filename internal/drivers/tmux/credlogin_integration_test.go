//go:build !windows

package tmux

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The subscription sign-in (muster #617) against a real multiplexer, with the
// CLI stood in for by testdata/fakeclaude-signin.sh. The fixture models the one
// thing the measured CLI does that matters here: it stores a sign-in in a
// context of its own, reads `auth status` out of that context, and answers a
// throwaway `-p` run only there. A run outside the context (no FIXTURE_CONTEXT)
// reads signed out — the same split the real login-context vs phone-home
// behaviour has on a machine running this service as a Background job.
//
// Run with FLEET_TMUX_INTEGRATION=1 and a multiplexer on PATH.

// signInRig is the private multiplexer plus the fixture's state directory.
type signInRig struct {
	t      *testing.T
	r      *serverRig
	root   string // FIXTURE_ROOT: one directory per context under it
	fake   string // the fixture program the driver's agent program points at
	env    []SessionEnvEntry
	driver *Driver
}

// signInEnvFile writes a value for a session environment variable. The driver
// reads the value from the file, so the test never needs the value in the
// service's own environment.
func signInEnvFile(t *testing.T, value string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "value")
	if err := os.WriteFile(p, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func newSignInRig(t *testing.T, extra ...SessionEnvEntry) *signInRig {
	t.Helper()
	r := newServerRig(t)
	root := t.TempDir()
	fake := filepath.Join(t.TempDir(), "fakeclaude")
	src, err := os.ReadFile(filepath.Join("testdata", "fakeclaude-signin.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake, src, 0o755); err != nil {
		t.Fatal(err)
	}
	env := []SessionEnvEntry{
		{Name: "FIXTURE_ROOT", FromFile: signInEnvFile(t, root)},
		{Name: "FIXTURE_CONTEXT", FromFile: signInEnvFile(t, "service")},
	}
	env = append(env, extra...)
	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithLoginShell("/bin/sh"),
		WithSessionEnv(env))
	// The integration test is in-package: the agent program is what the sign-in
	// lane runs, and there is no option for it because a real machine never
	// configures one.
	d.agentProgram = fake
	return &signInRig{t: t, r: r, root: root, fake: fake, env: env, driver: d}
}

// newDriver is a second instance over the same machine: a fresh sign-in
// manager, so nothing is remembered from the first.
func (g *signInRig) newDriver() *Driver {
	d := New("testbox", WithBinary(g.r.wrapper), WithServer(g.r.name), WithLoginShell("/bin/sh"),
		WithSessionEnv(g.env))
	d.agentProgram = g.fake
	return d
}

func (g *signInRig) stateDir() string          { return filepath.Join(g.root, "service") }
func (g *signInRig) marker(name string) string { return filepath.Join(g.stateDir(), name) }

func (g *signInRig) exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (g *signInRig) waitMarker(name string, within time.Duration) bool {
	return cmdWaitFor(within, func() bool { return g.exists(g.marker(name)) })
}

// reservedSessions lists the sign-in lane's own scratch sessions on the server.
func (g *signInRig) reservedSessions() []string {
	out, _ := g.r.mux("-L", g.r.name, "list-sessions", "-F", "#{session_name}")
	var names []string
	for _, line := range strings.Split(out, "\n") {
		if name := strings.TrimSpace(line); strings.HasPrefix(name, reservedSignInPrefix) {
			names = append(names, name)
		}
	}
	return names
}

// runFixture runs the fixture directly, outside the service, for a status read
// in the contexts named by env (the caller's own environment is not inherited).
func (g *signInRig) runFixture(env []string, args ...string) (string, int) {
	g.t.Helper()
	cmd := exec.Command(g.fake, args...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, env...)
	out, err := cmd.Output()
	if err == nil {
		return string(out), 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return string(out), ee.ExitCode()
	}
	g.t.Fatalf("running the fixture: %v", err)
	return "", 0
}

// pollLogin polls the id-scoped read until the attempt reaches want. A terminal
// state other than want is a failure, not a timeout.
func pollLogin(t *testing.T, d *Driver, id string, want fleet.CredentialLoginState, within time.Duration) fleet.CredentialLogin {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		got, err := d.LoginStatus(signInProvider, id)
		if err != nil {
			t.Fatalf("login status %s: %v", id, err)
		}
		if got.State == want {
			return got
		}
		switch got.State {
		case fleet.LoginPending, fleet.LoginProving:
		default:
			t.Fatalf("attempt %s settled as %q, want %q (reason: %q)", id, got.State, want, got.Reason)
		}
		if time.Now().After(deadline) {
			t.Fatalf("attempt %s never reached %q (last %q, reason %q)", id, want, got.State, got.Reason)
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// pollCurrent polls the id-less read until it reaches want. It tolerates
// "proving", which is what the read answers while its one shared refresh runs.
func pollCurrent(t *testing.T, d *Driver, want fleet.CredentialLoginState, within time.Duration) fleet.CredentialLogin {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		got, err := d.CurrentLogin(signInProvider)
		if err != nil {
			t.Fatalf("current login: %v", err)
		}
		if got.State == want {
			return got
		}
		if got.State != fleet.LoginProving {
			t.Fatalf("the current login settled as %q, want %q (reason: %q)", got.State, want, got.Reason)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the current login never reached %q", want)
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// assertPendingFor fails if the attempt leaves pending during the window.
func assertPendingFor(t *testing.T, d *Driver, id string, window time.Duration) {
	t.Helper()
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		got, err := d.LoginStatus(signInProvider, id)
		if err != nil {
			t.Fatalf("login status %s: %v", id, err)
		}
		if got.State != fleet.LoginPending {
			t.Fatalf("the attempt left pending as %q (reason: %q)", got.State, got.Reason)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// assertNothingLeft is the closing assertion every live test makes: the lane
// kills its own scratch session in every case, and it never signs the machine
// out (the fixture writes a tripwire file if the CLI is run that way).
func assertNothingLeft(t *testing.T, g *signInRig) {
	t.Helper()
	if !cmdWaitFor(15*time.Second, func() bool { return len(g.reservedSessions()) == 0 }) {
		t.Fatalf("sign-in sessions were left on the server: %v", g.reservedSessions())
	}
	if g.exists(filepath.Join(g.root, "tripwire")) {
		t.Fatal("the sign-in lane signed the machine out")
	}
}

// TestCredentialLoginLiveApprovesAndAnOutsideClientReadsTheSame walks the whole
// arc: a fresh machine reads signed out, a start returns an address, the code
// is submitted, the attempt proves and approves, a second instance with no
// memory of the first reads the same, and nothing is left on the server.
func TestCredentialLoginLiveApprovesAndAnOutsideClientReadsTheSame(t *testing.T) {
	g := newSignInRig(t)
	d := g.driver
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	// A. A fresh machine is signed out, reached through the id-less read's own
	// status pass, with no proof run.
	if got := pollCurrent(t, d, fleet.LoginSignedOut, 60*time.Second); got.Proof != nil {
		t.Fatalf("a signed-out machine ran a proof: %+v", got.Proof)
	}

	// B. Start: pending, needs a code, and the address the CLI printed.
	start, err := d.StartLogin(signInProvider)
	if err != nil {
		t.Fatalf("start login: %v", err)
	}
	if start.ID == "" || start.State != fleet.LoginPending || !start.NeedsCode {
		t.Fatalf("start login returned %+v", start)
	}
	if !strings.Contains(start.URL, "oauth/authorize") {
		t.Fatalf("start login returned no sign-in address: %q", start.URL)
	}
	if start.ExpiresAt == nil {
		t.Fatal("a pending attempt carries no expiry")
	}
	// The scratch session is on the server, and the lane's own listing omits it.
	if names := g.reservedSessions(); len(names) != 1 {
		t.Fatalf("the sign-in session is not on the server: %v", names)
	}
	col, err := d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, s := range col.Items() {
		if strings.HasPrefix(s.ID, reservedSignInPrefix) {
			t.Fatalf("a sign-in scratch session is listed: %q", s.ID)
		}
	}

	// C. The code goes in. The answer is the attempt, still pending.
	if _, err := d.SubmitLoginCode(signInProvider, start.ID, []byte("ABCD-1234#WXYZ-5678")); err != nil {
		t.Fatalf("submit code: %v", err)
	}

	// D. It proves and approves.
	got := pollLogin(t, d, start.ID, fleet.LoginApproved, 90*time.Second)
	if got.ID != start.ID {
		t.Fatalf("the approved login carries id %q, want %q", got.ID, start.ID)
	}
	if got.Proof == nil || got.Proof.State != fleet.ProofPassed {
		t.Fatalf("approved without a passed proof: %+v", got.Proof)
	}
	if got.Account == nil || got.Account.Email != "person@example.invalid" {
		t.Fatalf("the account was not read: %+v", got.Account)
	}
	if got.Account.Plan == nil || *got.Account.Plan != "max" {
		t.Fatalf("the plan was not read: %+v", got.Account)
	}
	if got.Reason != "" {
		t.Fatalf("an approved login carries a reason: %q", got.Reason)
	}

	// E0. A client that never started this attempt reads the same login through
	// the id-less read — the cached result, not a new proof run.
	cur := pollCurrent(t, d, fleet.LoginApproved, 30*time.Second)
	if cur.Account == nil || cur.Account.Email != got.Account.Email {
		t.Fatalf("the id-less read named account %+v, want %+v", cur.Account, got.Account)
	}
	if cur.Account.Plan == nil || *cur.Account.Plan != *got.Account.Plan {
		t.Fatalf("the id-less read named plan %+v, want %+v", cur.Account, got.Account)
	}
	if cur.Proof == nil || cur.Proof.State != fleet.ProofPassed {
		t.Fatalf("the id-less read named proof %+v", cur.Proof)
	}

	// E. The fixture says the CLI really stored it, read the code, and the proof
	// run happened — and the lane never signed anything out.
	for _, m := range []string{"signed-in", "got-code", "proof-ran"} {
		if !g.exists(g.marker(m)) {
			t.Fatalf("the fixture never reached %q", m)
		}
	}
	if g.exists(filepath.Join(g.root, "tripwire")) {
		t.Fatal("the sign-in lane signed the machine out")
	}

	// F. The sign-in is a fact about the sessions' context: the same program run
	// in another context reads signed out.
	if out, rc := g.runFixture([]string{"FIXTURE_ROOT=" + g.root, "FIXTURE_CONTEXT=service"}, "auth", "status", "--json"); rc != 0 || !strings.Contains(out, `"loggedIn":true`) {
		t.Fatalf("the sessions' context does not read signed in: rc=%d out=%q", rc, out)
	}
	if out, rc := g.runFixture([]string{"FIXTURE_ROOT=" + g.root}, "auth", "status", "--json"); rc != 1 || !strings.Contains(out, `"loggedIn":false`) {
		t.Fatalf("another context read the sessions' sign-in: rc=%d out=%q", rc, out)
	}

	// G. A second instance, with no cache, reaches the same answer by proving.
	other := g.newDriver()
	o := pollCurrent(t, other, fleet.LoginApproved, 90*time.Second)
	if o.Account == nil || o.Account.Email != got.Account.Email {
		t.Fatalf("the second instance named account %+v, want %+v", o.Account, got.Account)
	}
	if o.Account.Plan == nil || *o.Account.Plan != *got.Account.Plan {
		t.Fatalf("the second instance named plan %+v, want %+v", o.Account, got.Account)
	}
	if o.Proof == nil || o.Proof.State != fleet.ProofPassed {
		t.Fatalf("the second instance named proof %+v", o.Proof)
	}

	// H. Nothing of the lane is left behind, and nothing was signed out.
	assertNothingLeft(t, g)
}

// TestCredentialLoginLiveAWrongOrIncompleteCodeNeverApproves: a code the CLI
// rejects settles the attempt as failed and the next start gets a new id and a
// new address; an incomplete code is refused locally and reaches no pane; a code
// the page asks to re-enter leaves the attempt open; and only the real code
// approves.
func TestCredentialLoginLiveAWrongOrIncompleteCodeNeverApproves(t *testing.T) {
	g := newSignInRig(t)
	d := g.driver

	// (a) A well-formed but wrong code. The CLI reads it and exits non-zero, so
	// the attempt fails with the fixed reason and is never approved.
	first, err := d.StartLogin(signInProvider)
	if err != nil {
		t.Fatalf("start login: %v", err)
	}
	if first.State != fleet.LoginPending || !first.NeedsCode || first.URL == "" {
		t.Fatalf("start login returned %+v", first)
	}
	if _, err := d.SubmitLoginCode(signInProvider, first.ID, []byte("wrong-1234#5678")); err != nil {
		t.Fatalf("submit a wrong code: %v", err)
	}
	if !g.waitMarker("got-code", 15*time.Second) {
		t.Fatal("the CLI never read the wrong code")
	}
	failed := pollLogin(t, d, first.ID, fleet.LoginFailed, 30*time.Second)
	if !strings.Contains(failed.Reason, "did not accept") {
		t.Fatalf("a rejected code failed with reason %q", failed.Reason)
	}
	if failed.Proof != nil {
		t.Fatalf("a rejected code ran a proof: %+v", failed.Proof)
	}
	if g.exists(g.marker("signed-in")) {
		t.Fatal("a wrong code signed in")
	}

	// (b) The next start is a NEW attempt: a new id and a new address, never
	// the failed one's.
	second, err := d.StartLogin(signInProvider)
	if err != nil {
		t.Fatalf("start a second login: %v", err)
	}
	if second.ID == first.ID {
		t.Fatalf("the second start reused id %q", second.ID)
	}
	if !second.NeedsCode || second.URL == "" || second.URL == first.URL {
		t.Fatalf("the second start reused the address %q", second.URL)
	}

	// (c) A code with no "#" is a partial copy, refused locally — and the pane
	// never sees it. Clear the marker the wrong code left so this can be told.
	if err := os.Remove(g.marker("got-code")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SubmitLoginCode(signInProvider, second.ID, []byte("ABCD1234")); err == nil {
		t.Fatal("a code with no # was accepted")
	} else if !isKind(err, fleet.ErrorInvalid) {
		t.Fatalf("an incomplete code was refused as %v", err)
	}
	assertPendingFor(t, d, second.ID, 2*time.Second)
	if g.exists(g.marker("got-code")) {
		t.Fatal("an incomplete code was still delivered to the CLI")
	}

	// (d) A code the page asks to re-enter: the CLI reads it, asks again, and
	// the attempt stays pending.
	if _, err := d.SubmitLoginCode(signInProvider, second.ID, []byte("again-1234#5678")); err != nil {
		t.Fatalf("submit the re-enter code: %v", err)
	}
	if !g.waitMarker("got-code", 15*time.Second) {
		t.Fatal("the CLI never read the first code")
	}
	assertPendingFor(t, d, second.ID, 3*time.Second)
	if g.exists(g.marker("signed-in")) {
		t.Fatal("a code the CLI asked to re-enter signed in")
	}

	// (e) The same attempt still takes the real code.
	if _, err := d.SubmitLoginCode(signInProvider, second.ID, []byte("ABCD-1234#WXYZ-5678")); err != nil {
		t.Fatalf("submit the real code: %v", err)
	}
	got := pollLogin(t, d, second.ID, fleet.LoginApproved, 90*time.Second)
	if got.Proof == nil || got.Proof.State != fleet.ProofPassed {
		t.Fatalf("approved without a passed proof: %+v", got.Proof)
	}

	assertNothingLeft(t, g)
}

// TestCredentialLoginLiveATokenInTheServerEnvironmentIsNotASignIn: a token the
// service hands its sessions carries a login that is not the subscription, so
// signing in is refused and the read reports it as shadowed without proving.
func TestCredentialLoginLiveATokenInTheServerEnvironmentIsNotASignIn(t *testing.T) {
	g := newSignInRig(t, SessionEnvEntry{
		Name: "CLAUDE_CODE_OAUTH_TOKEN", FromFile: signInEnvFile(t, "tok-not-a-subscription"),
	})
	d := g.driver

	if _, err := d.StartLogin(signInProvider); err == nil {
		t.Fatal("a token in the sessions' environment did not refuse a sign-in")
	} else if !isKind(err, fleet.ErrorConflict) || !strings.Contains(err.Error(), "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Fatalf("the refusal did not name the token: %v", err)
	}

	got := pollCurrent(t, d, fleet.LoginShadowed, 60*time.Second)
	if got.AuthMethod != "oauth_token" {
		t.Fatalf("the shadowing login was reported as %q", got.AuthMethod)
	}
	if got.Proof != nil {
		t.Fatalf("a shadowing login was proved: %+v", got.Proof)
	}
	if g.exists(g.marker("proof-ran")) {
		t.Fatal("the proof ran for a shadowing login")
	}
	if g.exists(g.marker("got-code")) {
		t.Fatal("a sign-in prompt ran despite the shadowing token")
	}
	assertNothingLeft(t, g)
}

// TestCredentialLoginLiveAFailingProofIsNeverApproved: the runtime reports a
// stored subscription sign-in, but the throwaway run does not answer, so the
// login is failed and never approved.
func TestCredentialLoginLiveAFailingProofIsNeverApproved(t *testing.T) {
	g := newSignInRig(t, SessionEnvEntry{
		Name: "FIXTURE_PROOF", FromFile: signInEnvFile(t, "fail"),
	})
	// The sign-in is already stored in the sessions' context.
	if err := os.MkdirAll(g.stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(g.marker("signed-in"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	got := pollCurrent(t, g.driver, fleet.LoginFailed, 90*time.Second)
	if got.State == fleet.LoginApproved {
		t.Fatal("a failed proof approved the login")
	}
	if got.Proof == nil || got.Proof.State != fleet.ProofFailed {
		t.Fatalf("the proof was not recorded as failed: %+v", got.Proof)
	}
	if got.Account != nil {
		t.Fatalf("a failed login names an account: %+v", got.Account)
	}
	if !g.waitMarker("proof-ran", 5*time.Second) {
		t.Fatal("the proof never ran")
	}

	assertNothingLeft(t, g)
}

// TestCredentialLoginLiveAGoneSignInSessionFailsTheAttempt: the scratch session
// the sign-in runs in is destroyed — a person kills it, the server is restarted,
// anything — and the attempt must fail rather than stay pending for its whole
// lifetime. That is exactly what a liveness read that only looks at the "1" does
// while any other session exists on the server: the multiplexer answers a target
// it cannot resolve with empty fields, not an error, so a vanished session read
// as a live one (muster #617 rework 1, item 2). A bystander session is on the
// server throughout, so the read has to answer about the sign-in session itself.
func TestCredentialLoginLiveAGoneSignInSessionFailsTheAttempt(t *testing.T) {
	g := newSignInRig(t)
	d := g.driver

	// Another session on the server, so "some session exists" stays true even
	// after the sign-in's own is gone.
	if out, err := g.r.mux("-L", g.r.name, "new-session", "-d", "-s", "bystander", "-c", t.TempDir()); err != nil {
		t.Fatalf("starting a bystander session: %v %s", err, out)
	}
	defer func() { _, _ = g.r.mux("-L", g.r.name, "kill-session", "-t", "=bystander") }()

	started, err := d.StartLogin(signInProvider)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if started.State != fleet.LoginPending || started.URL == "" {
		t.Fatalf("the start did not return a pending attempt with an address: %+v", started)
	}

	names := g.reservedSessions()
	if len(names) != 1 {
		t.Fatalf("want exactly one sign-in session, got %v", names)
	}
	if out, err := g.r.mux("-L", g.r.name, "kill-session", "-t", "="+names[0]); err != nil {
		t.Fatalf("killing the sign-in session: %v %s", err, out)
	}

	got := pollLogin(t, d, started.ID, fleet.LoginFailed, 60*time.Second)
	if !strings.Contains(got.Reason, "ended") {
		t.Errorf("reason = %q; want the session's own end", got.Reason)
	}
	assertNothingLeft(t, g)
}
