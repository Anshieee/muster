package tmux

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// muster #623: the driver keeps the claim that lets a cut-off session be resumed
// once per refusal.

// ---------------------------------------------------------------------------
// The claim
// ---------------------------------------------------------------------------

func onlyCutOff(t *testing.T, d *Driver, id string) driver.CutOff {
	t.Helper()
	for _, c := range d.CutOffs() {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no cut-off for %s in %+v", id, d.CutOffs())
	return driver.CutOff{}
}

func TestResumeClaimSurvivesRestartAndRename(t *testing.T) {
	ctx := context.Background()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := newResetRig(t, weeklyWords, WithState(store))
	r.list(t)
	c := onlyCutOff(t, r.d, "alpha💬")
	if c.Claimed || c.ResetsAt == nil || !c.ResetsAt.Equal(weeklyResetsAt) || !c.Refusal.Equal(r.refusedAt) {
		t.Fatalf("cut-off = %+v", c)
	}
	if err := r.d.ClaimResume(c.ID, c.StartedAt, c.Refusal); err != nil {
		t.Fatal(err)
	}
	if err := r.d.ClaimResume(c.ID, c.StartedAt, c.Refusal); err == nil {
		t.Fatal("one refusal was claimed twice")
	}

	r.d = r.newDriver()
	r.list(t)
	if !onlyCutOff(t, r.d, "alpha💬").Claimed {
		t.Fatal("the claim did not survive a restart")
	}

	req := testCaller
	req.Expect.StartedAt = &sessionStart
	if _, err := r.d.Rename(ctx, req, probeRef(), "alpha-2"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if !onlyCutOff(t, r.d, "alpha-2").Claimed {
		t.Fatal("the claim did not follow a rename")
	}

	// A newer refusal of the same session is a new one to resume.
	cur := r.d.cutOffFor("alpha-2")
	next := *cur
	next.refusal = cur.refusal.Add(time.Hour)
	r.d.setCutOff("alpha-2", &next)
	if onlyCutOff(t, r.d, "alpha-2").Claimed {
		t.Fatal("the claim covered a newer refusal")
	}
	if err := r.d.ClaimResume("alpha-2", next.created, next.refusal); err != nil {
		t.Fatal(err)
	}
	// A recycled id is another session.
	other := next
	other.created, other.conversation = next.created.Add(time.Hour), "conv-other"
	r.d.setCutOff("alpha-2", &other)
	if onlyCutOff(t, r.d, "alpha-2").Claimed {
		t.Fatal("the claim matched a session that recycled the id")
	}
	if err := r.d.ClaimResume("alpha-2", next.created, next.refusal); err == nil {
		t.Fatal("claimed with the earlier session's start time")
	}
}

// A listing works a cut-off out from what it read before taking the lock; a
// claim made meanwhile is not written over.
func TestListingInFlightDoesNotDropAClaim(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := newResetRig(t, weeklyWords, WithState(store))
	r.list(t)
	stale := *r.d.cutOffFor("alpha💬") // what a listing in flight holds
	c := onlyCutOff(t, r.d, "alpha💬")
	if err := r.d.ClaimResume(c.ID, c.StartedAt, c.Refusal); err != nil {
		t.Fatal(err)
	}
	r.d.setCutOff("alpha💬", &stale)
	if !onlyCutOff(t, r.d, "alpha💬").Claimed {
		t.Fatal("a listing in flight dropped the claim")
	}
}

func TestClaimFailsWhenStateCannotBeSaved(t *testing.T) {
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := newResetRig(t, weeklyWords, WithState(store))
	r.list(t)
	c := onlyCutOff(t, r.d, "alpha💬")
	// The store's directory is replaced by a file, so nothing can be written.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.d.ClaimResume(c.ID, c.StartedAt, c.Refusal); err == nil {
		t.Fatal("claimed although nothing could be written")
	}
	if onlyCutOff(t, r.d, "alpha💬").Claimed {
		t.Fatal("the unsaved claim stayed")
	}

	// And with no store at all there is nothing to remember it in.
	bare := newResetRig(t, weeklyWords)
	bare.list(t)
	c = onlyCutOff(t, bare.d, "alpha💬")
	if err := bare.d.ClaimResume(c.ID, c.StartedAt, c.Refusal); err == nil ||
		!strings.Contains(err.Error(), "state directory") {
		t.Fatalf("without a store: %v", err)
	}
}

// A session closed and resumed as a new process reads the same refusal from the
// same conversation: the resume spent on it stays spent.
func TestResumeClaimFollowsTheConversation(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The runtime's per-process records: what identifies the conversation of a
	// process resumed into one older than itself.
	sessions, ps := t.TempDir(), &fakePS{}
	r := newResetRig(t, "", WithState(store), WithProcessSessionsRoot(sessions), withPSExec(ps.exec))
	r.f.captures["%1"] = limitNotice(weeklyWords)
	writeConversationWithAPIError(t, r.root, "/work/alpha", resumedConv, "alpha💬", sessionStart,
		refusalEntry(resumedConv, r.refusedAt, weeklyWords))
	r.list(t)
	first := onlyCutOff(t, r.d, "alpha💬")
	if err := r.d.ClaimResume(first.ID, first.StartedAt, first.Refusal); err != nil {
		t.Fatal(err)
	}

	// Closed: the listing forgets its cut-off. Then the service restarts.
	alpha := r.f.sessions[0]
	r.f.sessions = r.f.sessions[1:]
	r.list(t)
	if got := r.d.CutOffs(); len(got) != 0 {
		t.Fatalf("a closed session is still cut off: %+v", got)
	}
	r.d = r.newDriver()

	// Resumed: another process, another pane.
	alpha.paneID, alpha.pid, alpha.created = "%7", 700, alpha.created+60
	r.f.captures["%7"] = limitNotice(weeklyWords)
	ps.set(700, processStart)
	record, _ := json.Marshal(map[string]any{
		"pid": 700, "sessionId": resumedConv, "cwd": "/work/alpha",
		"procStart": processStart.UTC().Format(psStartTimeLayout),
	})
	if err := os.WriteFile(filepath.Join(sessions, "700.json"), record, 0o600); err != nil {
		t.Fatal(err)
	}
	r.f.sessions = append(r.f.sessions, alpha)
	r.list(t)
	again := onlyCutOff(t, r.d, "alpha💬")
	if again.StartedAt.Equal(first.StartedAt) || !again.Refusal.Equal(first.Refusal) {
		t.Fatalf("setup: not the same refusal on a new process: %+v then %+v", first, again)
	}
	if !again.Claimed {
		t.Error("the claim was lost with the process")
	}
	if err := r.d.ClaimResume(again.ID, again.StartedAt, again.Refusal); err == nil {
		t.Error("the same refusal was claimed twice")
	}

	// A newer refusal in the same conversation is a new one, and a claim taken
	// back is free again.
	newer := first.Refusal.Add(2 * time.Hour)
	appendRecordLine(t, r.root, "/work/alpha", resumedConv, rateLimitEntry(resumedConv, newer, weeklyWords))
	r.at(newer.Add(time.Minute))
	r.list(t)
	c := onlyCutOff(t, r.d, "alpha💬")
	if c.Claimed || !c.Refusal.Equal(newer) {
		t.Fatalf("newer refusal = %+v", c)
	}
	if err := r.d.ClaimResume(c.ID, c.StartedAt, c.Refusal); err != nil {
		t.Fatal(err)
	}
	r.d.ReleaseResume(c.ID, c.StartedAt, c.Refusal)
	if onlyCutOff(t, r.d, "alpha💬").Claimed {
		t.Error("a released claim stayed")
	}
}

// An old claim is dropped only once nothing remembered matches it: a limit that
// comes back every day keeps a session in reach long after its refusal.
func TestAnOldClaimStaysWhileItsCutOffIsRemembered(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := newResetRig(t, weeklyWords, WithState(store))
	r.list(t)
	first := onlyCutOff(t, r.d, "alpha💬")
	if err := r.d.ClaimResume(first.ID, first.StartedAt, first.Refusal); err != nil {
		t.Fatal(err)
	}

	// Ten days on, another session's claim is taken.
	claimBeta := func(refusal time.Time) {
		t.Helper()
		r.at(refusal.Add(time.Minute))
		c := &quotaCutOff{
			credential: credentialDefault, created: sessionStart, refusal: refusal,
			observed: true, conversation: "conv-beta",
		}
		r.d.setCutOff("beta", c)
		if err := r.d.ClaimResume("beta", c.created, c.refusal); err != nil {
			t.Fatal(err)
		}
	}
	claimBeta(first.Refusal.Add(10 * 24 * time.Hour))
	if !onlyCutOff(t, r.d, "alpha💬").Claimed {
		t.Error("the claim expired under a cut-off still remembered")
	}
	if err := r.d.ClaimResume(first.ID, first.StartedAt, first.Refusal); err == nil {
		t.Error("the same refusal was claimed twice")
	}

	// With the cut-off forgotten, the old claim goes at the next one.
	r.d.setCutOff("alpha💬", nil)
	claimBeta(first.Refusal.Add(11 * 24 * time.Hour))
	for _, x := range r.d.resumeClaims {
		if x.Refusal.Equal(first.Refusal) {
			t.Error("a claim nothing matches is kept for ever")
		}
	}
}

// The verdict is read from the session's own record, after the send.
func TestResumeVerdictReadsTheRecordAfterTheSend(t *testing.T) {
	ctx := context.Background()
	r := newResetRig(t, weeklyWords)
	r.list(t)
	sent := weeklyResetsAt.Add(time.Hour)
	verdict := func(want driver.ResumeVerdict) {
		t.Helper()
		got, err := r.d.ResumeVerdict(ctx, "alpha💬", sent)
		if err != nil || got != want {
			t.Fatalf("verdict = %q %v, want %q", got, err, want)
		}
	}
	verdict(driver.ResumePending) // the refusal is older than the send
	appendRecordLine(t, r.root, "/work/alpha", "conv-alpha",
		rateLimitEntry("conv-alpha", sent.Add(time.Second), "Dec 4, 3pm (Asia/Tokyo)"))
	verdict(driver.ResumeRefused)
	appendRecordLine(t, r.root, "/work/alpha", "conv-alpha",
		cleanTurnEntry("conv-alpha", sent.Add(2*time.Second)))
	verdict(driver.ResumeServed)
}
