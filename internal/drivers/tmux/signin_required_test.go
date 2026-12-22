package tmux

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #614: the screen a new session stops on when its credential is
// refused. The fixture is written from the issue's description of the screen
// (two numbered options, "Retry now" highlighted); it is not a capture.
const fixtureSignInRequired = `
  Claude Code could not start this session

  Your sign-in was refused. Retry, or sign in again.

  ❯ 1. Retry now
    2. Sign in again

  Enter to select · ↑/↓ to navigate · Esc to cancel
`

const workingFixture = "transcript\n✻ Brewing… (3s · ↓ 1.2k tokens)\n" + rule + "\n❯ \n" + rule + "\n"

func TestSignInRequiredScreenIsClassified(t *testing.T) {
	p, _ := readPrompt(newScreen(fixtureSignInRequired))
	if p == nil {
		t.Fatal("the screen is not read as a prompt")
	}
	if p.Kind != fleet.PromptSignInRequired {
		t.Fatalf("kind = %q, want %q", p.Kind, fleet.PromptSignInRequired)
	}
	if len(p.Options) != 2 || !strings.Contains(p.Options[0], "Retry now") {
		t.Errorf("options = %v", p.Options)
	}
	// Neither half alone names it.
	for _, opts := range [][]string{{"Retry now", "Quit"}, {"Wait", "Sign in again"}} {
		if k := classifyPromptKind(&fleet.SessionPrompt{Options: opts}); k != "" {
			t.Errorf("options %v classified as %q", opts, k)
		}
	}
	if _, ok := consentableKinds[fleet.PromptSignInRequired]; ok {
		t.Error("sign-in-required became consentable")
	}
}

func TestSignInRequiredStateAndRespond(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = fixtureSignInRequired
	d := newTestDriver(f)
	st, err := d.State(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != fleet.StatusWaitingInput || st.Prompt == nil || st.Prompt.Kind != fleet.PromptSignInRequired {
		t.Fatalf("state = %s prompt %+v, want waiting_input with kind sign-in-required", st.Status, st.Prompt)
	}
	found := false
	for _, k := range fleet.PromptKinds() {
		found = found || k == fleet.PromptSignInRequired
	}
	if !found {
		t.Error("the kind is not in PromptKinds, so respond.kinds would not declare it")
	}
	respondWithNonce(t, d, f, 1)
	var sends [][]string
	for _, c := range f.callsSnapshot() {
		if c[0] == "send-keys" {
			sends = append(sends, sentKeys(c))
		}
	}
	if len(sends) != 1 || fmt.Sprint(sends[0]) != "[1]" {
		t.Fatalf("key sends = %v, want the retry digit alone", sends)
	}
}

type refusedFixture struct {
	f    *fakeMux
	d    *Driver
	cred string
	gen  time.Time
}

func newRefusedFixture(t *testing.T) *refusedFixture {
	t.Helper()
	f := twoSessions()
	f.captures["%1"] = fixtureSignInRequired
	f.captures["%2"] = idleFixtureFor("beta")
	cred := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(cred, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	gen := time.Unix(1785000000, 0)
	if err := os.Chtimes(cred, gen, gen); err != nil {
		t.Fatal(err)
	}
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }), WithCredentialPath(cred))
	return &refusedFixture{f: f, d: d, cred: cred, gen: gen}
}

func (r *refusedFixture) list(t *testing.T) fleet.Collection[fleet.Session] {
	t.Helper()
	col, err := r.d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	return col
}

func (r *refusedFixture) cause() fleet.QuotaCause {
	q, _ := r.d.quotaBlockFor(credentialDefault)
	if q == nil {
		return "none"
	}
	return q.Cause
}

func TestARefusedCredentialIsListedWithItsCause(t *testing.T) {
	r := newRefusedFixture(t)
	col := r.list(t)
	var quotas []fleet.QuotaBlock
	for _, src := range col.Sources() {
		quotas = append(quotas, src.Quotas...)
	}
	if len(quotas) != 1 || quotas[0].Credential != credentialDefault || quotas[0].Cause != fleet.QuotaCauseCredentialRefused {
		t.Fatalf("quotas = %+v, want the one credential, refused", quotas)
	}
	if quotas[0].ResetHint != "" {
		t.Errorf("a refused credential carries a reset hint %q", quotas[0].ResetHint)
	}
	for _, s := range col.Items() {
		switch s.ID {
		case "alpha💬":
			if s.State.Status != fleet.StatusWaitingInput {
				t.Errorf("the session on the screen reads %s", s.State.Status)
			}
		default:
			// #622: an account's refusal is not a session's status. Only the
			// session standing on the refused screen reads its own prompt; a
			// session that merely shares the credential keeps the status its
			// own screen showed and carries the block beside it.
			if s.State.Status != fleet.StatusIdle {
				t.Errorf("%s reads %s, want idle with the block beside it", s.ID, s.State.Status)
			}
			if s.State.Quota == nil || s.State.Quota.Cause != fleet.QuotaCauseCredentialRefused {
				t.Errorf("%s quota = %+v, want the refused cause", s.ID, s.State.Quota)
			}
			if s.State.Quota != nil && s.State.Quota.CutOffAt != nil {
				t.Errorf("%s carries cutOffAt %v; a refused credential is not that session's own cut-off",
					s.ID, s.State.Quota.CutOffAt)
			}
		}
	}
}

func TestARefusedCredentialEmitsOneMachineQuotaEvent(t *testing.T) {
	r := newRefusedFixture(t)
	s, err := r.d.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := quotaEventsWithin(t, s, 2500*time.Millisecond, 1)
	if len(events) != 1 {
		t.Fatalf("%d machine.quota events %+v, want exactly one", len(events), events)
	}
	if e := events[0]; !e.Blocked || e.Quota == nil || e.Quota.Cause != fleet.QuotaCauseCredentialRefused {
		t.Errorf("payload = %+v, want blocked with the refused cause", e)
	}
	if extra := quotaEventsWithin(t, s, 700*time.Millisecond); len(extra) != 0 {
		t.Errorf("a steady refusal re-announced itself: %+v", extra)
	}
}

// A session seen working is the proof that ends a usage limit, and not this: one
// that was mid-turn when the credential was revoked says nothing about the next
// session's first turn.
func TestARefusedCredentialStaysWhileOnlyASessionWorks(t *testing.T) {
	r := newRefusedFixture(t)
	r.list(t)
	r.f.setCapture("%2", workingFixture)
	r.list(t)
	if got := r.cause(); got != fleet.QuotaCauseCredentialRefused {
		t.Fatalf("block = %q after another session was seen working with the store unchanged, want it to stay", got)
	}
}

func TestARefusedCredentialEndsWhenTheStoreChangedAndASessionWorks(t *testing.T) {
	r := newRefusedFixture(t)
	r.list(t)
	later := r.gen.Add(time.Hour)
	if err := os.Chtimes(r.cred, later, later); err != nil {
		t.Fatal(err)
	}
	// Changed store alone is not enough.
	r.list(t)
	if got := r.cause(); got != fleet.QuotaCauseCredentialRefused {
		t.Fatalf("block = %q on a changed store alone, want it to stay", got)
	}
	r.f.setCapture("%2", workingFixture)
	r.list(t)
	if got := r.cause(); got != "none" {
		t.Fatalf("block = %q after the store changed and a session worked, want none", got)
	}
	// The stale screen the other session still shows does not raise it again.
	r.f.setCapture("%2", idleFixtureFor("beta"))
	r.list(t)
	if got := r.cause(); got != "none" {
		t.Fatalf("block = %q raised again by a screen that never left, want none", got)
	}
}

func TestARefusedCredentialEndsWhenTheRetryLeavesTheScreen(t *testing.T) {
	r := newRefusedFixture(t)
	r.list(t)
	r.f.setCapture("%1", workingFixture)
	r.list(t)
	if got := r.cause(); got != "none" {
		t.Fatalf("block = %q after the session left the screen into a turn, want none", got)
	}
}

func TestARefusedCredentialSurvivesARestart(t *testing.T) {
	r := newRefusedFixture(t)
	r.list(t)
	r.d.mu.Lock()
	a := r.d.quotas[credentialDefault]
	blk, gen := *a.block, a.generation
	r.d.mu.Unlock()
	if blk.Cause != fleet.QuotaCauseCredentialRefused || !gen.Equal(r.gen) {
		t.Fatalf("block %+v generation %v: the cause and the generation it began under must be remembered", blk, gen)
	}
}
