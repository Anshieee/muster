package tmux

import (
	"context"
	"os"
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
	other.created, other.claimed = next.created.Add(time.Hour), time.Time{}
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
