package tmux

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// muster #623: a block knows when its limit resets.

func TestRecordRefusalCarriesResetsAt(t *testing.T) {
	at := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	want := time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC)
	entryFor := func(t *testing.T, category, hint string) fleet.RecordMessage {
		t.Helper()
		line := rateLimitEntry("conv", at, hint)
		line["error"] = category
		raw, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		var e recEnvelope
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		got := classifyRefusal(&e, at)
		if len(got) != 1 {
			t.Fatalf("entries = %d", len(got))
		}
		return got[0].msg
	}
	if m := entryFor(t, "rate_limit", "Nov 27, 3pm (Asia/Tokyo)"); m.ResetsAt == nil || !m.ResetsAt.Equal(want) {
		t.Errorf("dated refusal resetsAt = %v, want %v", m.ResetsAt, want)
	}
	if m := entryFor(t, "rate_limit", "soon"); m.ResetsAt != nil {
		t.Errorf("a refusal naming no time has resetsAt %v", m.ResetsAt)
	}
	if m := entryFor(t, "authentication_failed", "Nov 27, 3pm (Asia/Tokyo)"); m.ResetsAt != nil {
		t.Errorf("another error has resetsAt %v", m.ResetsAt)
	}
}

// refusalEntry is rateLimitEntry with the message role the runtime writes,
// which the record route needs to show the line.
func refusalEntry(id string, at time.Time, words string) map[string]any {
	e := rateLimitEntry(id, at, words)
	e["message"].(map[string]any)["role"] = "assistant"
	return e
}

// resetRig is the two-session driver with a movable clock: alpha's record ends
// in a refusal carrying words, and its screen shows the same notice.
type resetRig struct {
	f         *fakeMux
	d         *Driver
	root      string
	clock     atomic.Int64
	refusedAt time.Time
	opts      []Option
}

var resetRigRefusedAt = time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)

const weeklyWords = "Nov 27, 3pm (Asia/Tokyo)"

var weeklyResetsAt = time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC)

func limitNotice(words string) string {
	return "transcript\nYou've hit your session limit · resets " + words + "\n" +
		quotaServedRule + "\n❯ \n" + quotaServedRule + "\n"
}

// newResetRig builds the rig; with words empty alpha has no record at all.
func newResetRig(t *testing.T, words string, opts ...Option) *resetRig {
	t.Helper()
	r := &resetRig{f: twoSessions(), root: t.TempDir(), refusedAt: resetRigRefusedAt, opts: opts}
	r.f.captures["%2"] = idleFixtureFor("beta")
	if words != "" {
		r.f.captures["%1"] = limitNotice(words)
		writeConversationWithAPIError(t, r.root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
			refusalEntry("conv-alpha", r.refusedAt, words))
	}
	r.clock.Store(r.refusedAt.Add(time.Hour).UnixNano())
	r.d = r.newDriver()
	return r
}

func (r *resetRig) newDriver() *Driver {
	return New("testbox", append([]Option{
		withExec(r.f.exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(0, r.clock.Load()) }),
		WithRecordRoot(r.root),
	}, r.opts...)...)
}

func (r *resetRig) at(t time.Time) { r.clock.Store(t.UnixNano()) }

func (r *resetRig) now() time.Time { return time.Unix(0, r.clock.Load()).UTC() }

func (r *resetRig) list(t *testing.T) fleet.Collection[fleet.Session] {
	t.Helper()
	col, err := r.d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	return col
}

func (r *resetRig) block(t *testing.T) fleet.QuotaBlock {
	t.Helper()
	r.list(t)
	q, _ := r.d.quotaBlockFor(credentialDefault)
	if q == nil {
		t.Fatal("no block")
	}
	return *q
}

func wantReset(t *testing.T, got *fleet.Timestamp, want time.Time) {
	t.Helper()
	switch {
	case want.IsZero() && got != nil:
		t.Fatalf("resetsAt = %v, want none", got)
	case !want.IsZero() && (got == nil || !got.Equal(want)):
		t.Fatalf("resetsAt = %v, want %v", got, want)
	}
}

func TestDatedWeeklyRefusalEndToEnd(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := newResetRig(t, weeklyWords, WithState(store))

	q := r.block(t)
	wantReset(t, q.ResetsAt, weeklyResetsAt)
	page, err := r.d.Record(context.Background(), testCaller, probeRef(), fleet.RecordQuery{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range page.Messages {
		if m.Error == "rate_limit" {
			found = true
			wantReset(t, m.ResetsAt, weeklyResetsAt)
		}
	}
	if !found {
		t.Fatalf("no refusal entry in %+v", page.Messages)
	}

	r.at(weeklyResetsAt.Add(quotaResetGrace - time.Second))
	if q = r.block(t); q.State != "" {
		t.Fatalf("state at +1m59s = %q", q.State)
	}
	r.at(weeklyResetsAt.Add(quotaResetGrace))
	if q = r.block(t); q.State != fleet.QuotaResetDue {
		t.Fatalf("state at +2m = %q, want %q", q.State, fleet.QuotaResetDue)
	}

	// The same after a restart.
	r.d = r.newDriver()
	q = r.block(t)
	wantReset(t, q.ResetsAt, weeklyResetsAt)
	if q.State != fleet.QuotaResetDue {
		t.Fatalf("after a restart state = %q", q.State)
	}
}

func TestScreenOnlyBlockHasNoResetsAt(t *testing.T) {
	r := newResetRig(t, "")
	r.f.setCapture("%1", limitNotice(weeklyWords))
	wantReset(t, r.block(t).ResetsAt, time.Time{})

	now := r.now()
	writeConversationWithAPIError(t, r.root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", now, weeklyWords))
	r.at(now.Add(time.Minute))
	wantReset(t, r.block(t).ResetsAt, weeklyResetsAt)
}

func TestNewerRefusalReplacesResetsAt(t *testing.T) {
	due := func(t *testing.T) (*resetRig, time.Time) {
		t.Helper()
		r := newResetRig(t, weeklyWords)
		r.block(t)
		r.at(weeklyResetsAt.Add(time.Hour))
		if q := r.block(t); q.State != fleet.QuotaResetDue {
			t.Fatalf("setup: state = %q", q.State)
		}
		return r, weeklyResetsAt.Add(30 * time.Minute)
	}
	t.Run("dated with a later time", func(t *testing.T) {
		r, again := due(t)
		appendRecordLine(t, r.root, "/work/alpha", "conv-alpha",
			rateLimitEntry("conv-alpha", again, "Dec 4, 3pm (Asia/Tokyo)"))
		q := r.block(t)
		wantReset(t, q.ResetsAt, weeklyResetsAt.AddDate(0, 0, 7))
		if q.State != "" {
			t.Fatalf("state = %q, want limited again", q.State)
		}
	})
	t.Run("dated with no time", func(t *testing.T) {
		r, again := due(t)
		appendRecordLine(t, r.root, "/work/alpha", "conv-alpha",
			rateLimitEntry("conv-alpha", again, "later"))
		q := r.block(t)
		wantReset(t, q.ResetsAt, time.Time{})
		if q.State != "" {
			t.Fatalf("state = %q", q.State)
		}
	})
	// A notice no record dates does not move a block a record dated (#56), so
	// the block keeps the time of the refusal it still stands for.
	t.Run("an undated notice beside the dated one", func(t *testing.T) {
		r, _ := due(t)
		r.f.setCapture("%2", limitNotice("Dec 4, 3pm (Asia/Tokyo)"))
		q := r.block(t)
		if !q.Since.Equal(r.refusedAt) {
			t.Fatalf("since = %v, want the record's %v", q.Since, r.refusedAt)
		}
		wantReset(t, q.ResetsAt, weeklyResetsAt)
	})
	// Where an undated notice does move a block, the time goes with the refusal
	// it replaced. Only a block already undated is moved that way, so the state
	// is set by hand here.
	t.Run("an undated refusal that moves the block", func(t *testing.T) {
		r, again := due(t)
		r.d.mu.Lock()
		r.d.quotas[credentialDefault].sinceObserved = false
		r.d.mu.Unlock()
		r.d.noteQuotaBlock(credentialDefault, quotaEvidenceResult{
			verdict: recordAPIError, fact: apiErrorFact{category: "rate_limit"},
			refusal: again, sawLimit: true,
		}, "", false)
		q, _ := r.d.quotaBlockFor(credentialDefault)
		if q == nil || !q.Since.Equal(again) {
			t.Fatalf("setup: the block did not move: %+v", q)
		}
		wantReset(t, q.ResetsAt, time.Time{})
		if q.State != "" {
			t.Fatalf("state = %q", q.State)
		}
	})
}

// The stream announces that a reset has passed although nothing else changed:
// once for the machine, and once for each session the block is on.
func TestResetDueIsAnnouncedWithNoOtherChange(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = limitNotice(weeklyWords)
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", resetRigRefusedAt, weeklyWords))
	// A clock that runs, started just short of the reset.
	began := time.Now()
	base := weeklyResetsAt.Add(quotaResetGrace - 1500*time.Millisecond)
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withCtlDialer((&ctlRegistry{}).dial), WithRecordRoot(root),
		withClock(func() time.Time { return base.Add(time.Since(began)) }))

	s, err := d.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	quotas, states := 0, map[string]int{}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		ev, ok := nextWithin(t, s, time.Until(deadline))
		if !ok {
			break
		}
		switch p := ev.Payload.(type) {
		case fleet.MachineQuotaPayload:
			if p.Quota != nil && p.Quota.State == fleet.QuotaResetDue {
				quotas++
			}
		case fleet.SessionStatePayload:
			if p.State.Quota != nil && p.State.Quota.State == fleet.QuotaResetDue {
				states[p.Ref.ID]++
			}
		}
	}
	if quotas != 1 {
		t.Errorf("machine.quota with reset_due = %d, want 1", quotas)
	}
	for _, id := range []string{"alpha💬", "beta"} {
		if states[id] != 1 {
			t.Errorf("session.state with reset_due for %s = %d, want 1", id, states[id])
		}
	}
}

func TestResetTimeNeverClearsABlock(t *testing.T) {
	r := newResetRig(t, weeklyWords)
	r.block(t)
	r.at(weeklyResetsAt.Add(24 * time.Hour))
	q := r.block(t)
	if q.State != fleet.QuotaResetDue {
		t.Fatalf("state = %q", q.State)
	}
	if st := sessionOf(t, r.list(t), "alpha💬").State; st.Status != fleet.StatusQuotaBlocked {
		t.Fatalf("alpha reads %s a day past the reset, want quota_blocked", st.Status)
	}
}

// loginChangedEntry is the runtime's own line for a login replaced while it
// waited out a limit, in the shape its record holds.
func loginChangedEntry(id string, at time.Time) map[string]any {
	return map[string]any{
		"type": "system", "subtype": "informational", "level": "warning",
		"content":   "Automatic continue stopped · your login changed or ended · send a prompt to continue",
		"sessionId": id, "timestamp": at.UTC().Format(time.RFC3339Nano),
		"isSidechain": false, "isMeta": false,
	}
}

// A login change is shown on the block and does nothing else: the block stands,
// and its reset time does not move.
func TestLoginChangedLineIsReportedAndClearsNothing(t *testing.T) {
	later := resetRigRefusedAt.Add(2 * time.Hour)
	add := func(t *testing.T, line map[string]any) fleet.QuotaBlock {
		t.Helper()
		r := newResetRig(t, weeklyWords)
		if q := r.block(t); q.LoginChanged {
			t.Fatal("setup: a login change before there is one")
		}
		r.at(later.Add(time.Minute))
		appendRecordLine(t, r.root, "/work/alpha", "conv-alpha", line)
		q := r.block(t)
		wantReset(t, q.ResetsAt, weeklyResetsAt)
		if q.State != "" || !q.Since.Equal(r.refusedAt) {
			t.Fatalf("block = %+v, want it as it was", q)
		}
		return q
	}
	if q := add(t, loginChangedEntry("conv-alpha", later)); !q.LoginChanged {
		t.Error("the runtime's line was not reported")
	}
	// The same words anywhere else are only words.
	quoted := loginChangedEntry("conv-alpha", later)
	quoted["type"] = "user"
	if q := add(t, quoted); q.LoginChanged {
		t.Error("a quoted sentence was read as a login change")
	}
	// A change from before this refusal says nothing about it.
	if q := add(t, loginChangedEntry("conv-alpha", resetRigRefusedAt.Add(-time.Hour))); q.LoginChanged {
		t.Error("an earlier login change was reported")
	}
}
