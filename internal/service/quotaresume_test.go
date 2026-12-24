package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/state"
)

// muster #623: sessions a usage limit cut off are resumed, one first and the
// rest only after it has answered.

// resumeClock is the runner's clock and the fake driver's.
type resumeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *resumeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *resumeClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var resumeT0 = time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC)

// resumeDriver stands in for a driver that remembers cut-offs: the facts, the
// claims and the verdicts are set by the test, and a listing clears a block the
// way the recorded-answer rule does.
type resumeDriver struct {
	stub.Driver
	clock *resumeClock

	mu       sync.Mutex
	cuts     map[string]*driver.CutOff
	blocks   map[string]*fleet.QuotaBlock
	states   map[string]fleet.SessionState
	verdicts map[string]driver.ResumeVerdict
	answers  map[string]func() (fleet.DeliveryReceipt, error)
	claims   map[string]bool
	claimErr error
	tried    []string // every Send
	sent     []string // every Send that wrote
	opts     []driver.SendOptions
	texts    []string
	lists    int
	reads    int // every State
	// verdictReads counts every ResumeVerdict.
	verdictReads int
	senders      []string // the principal of every Send that wrote
}

func newResumeDriver(clock *resumeClock) *resumeDriver {
	return &resumeDriver{
		Driver:   stub.Driver{DeadlineMs: 500},
		clock:    clock,
		cuts:     map[string]*driver.CutOff{},
		blocks:   map[string]*fleet.QuotaBlock{},
		states:   map[string]fleet.SessionState{},
		verdicts: map[string]driver.ResumeVerdict{},
		answers:  map[string]func() (fleet.DeliveryReceipt, error){},
		claims:   map[string]bool{},
	}
}

func claimKey(id string, refusal time.Time) string {
	return id + "|" + refusal.Format(time.RFC3339Nano)
}

// cutOff adds a session cut off `ago` before now, whose limit resets at reset
// (zero: its refusal named no time).
func (d *resumeDriver) cutOff(id, credential string, ago time.Duration, reset time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := &driver.CutOff{ID: id, StartedAt: resumeT0.Add(-24 * time.Hour), Credential: credential, Refusal: d.clock.now().Add(-ago)}
	if !reset.IsZero() {
		c.ResetsAt = &reset
	}
	d.cuts[id] = c
}

func (d *resumeDriver) block(credential string, ago time.Duration, reset time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b := &fleet.QuotaBlock{Credential: credential, Since: d.clock.now().Add(-ago)}
	if !reset.IsZero() {
		b.ResetsAt = &reset
	}
	d.blocks[credential] = b
}

func (d *resumeDriver) setState(id string, st fleet.SessionState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.states[id] = st
}

func (d *resumeDriver) verdict(v driver.ResumeVerdict, ids ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, id := range ids {
		d.verdicts[id] = v
	}
}

func (d *resumeDriver) gotSent() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.sent)
}

func (d *resumeDriver) gotTried() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.tried)
}

func (d *resumeDriver) claimed(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.cuts[id]
	return c != nil && d.claims[claimKey(id, c.Refusal)]
}

func (d *resumeDriver) State(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads++
	if st, ok := d.states[ref.ID]; ok {
		return st, nil
	}
	return fleet.SessionState{Status: fleet.StatusQuotaBlocked}, nil
}

func (d *resumeDriver) Send(_ context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tried = append(d.tried, ref.ID)
	if f := d.answers[ref.ID]; f != nil {
		return f()
	}
	d.sent = append(d.sent, ref.ID)
	d.senders = append(d.senders, req.Caller.Principal)
	d.opts = append(d.opts, opts)
	d.texts = append(d.texts, text)
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted}, nil
}

// List clears a credential's block once one of its sessions has been served.
func (d *resumeDriver) List(context.Context, fleet.Request, driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lists++
	for id, v := range d.verdicts {
		if c := d.cuts[id]; c != nil && v == driver.ResumeServed {
			delete(d.blocks, c.Credential)
		}
	}
	return fleet.NewCollection([]fleet.Session{}, []fleet.SourceStatus{{Machine: "owner", Status: fleet.SourceOK, ObservedAt: time.Now()}})
}

func (d *resumeDriver) CutOffs() []driver.CutOff {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []driver.CutOff
	for _, c := range d.cuts {
		x := *c
		x.Claimed = d.claims[claimKey(c.ID, c.Refusal)]
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b driver.CutOff) int {
		if n := a.Refusal.Compare(b.Refusal); n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (d *resumeDriver) QuotaBlocks() []fleet.QuotaBlock {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []fleet.QuotaBlock
	for _, b := range d.blocks {
		x := *b
		if x.ResetsAt != nil && !d.clock.now().Before(x.ResetsAt.Add(resumeDueAfter)) {
			x.State = fleet.QuotaResetDue
		}
		out = append(out, x)
	}
	return out
}

func (d *resumeDriver) ClaimResume(id string, _ time.Time, refusal time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.claimErr != nil {
		return d.claimErr
	}
	if d.claims[claimKey(id, refusal)] {
		return errors.New("already claimed")
	}
	d.claims[claimKey(id, refusal)] = true
	return nil
}

func (d *resumeDriver) ReleaseResume(id string, _ time.Time, refusal time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.claims, claimKey(id, refusal))
}

func (d *resumeDriver) ResumeVerdict(_ context.Context, id string, _ time.Time) (driver.ResumeVerdict, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.verdictReads++
	if v, ok := d.verdicts[id]; ok {
		return v, nil
	}
	return driver.ResumePending, nil
}

// resumeRig is a service over the fake, stepped by hand.
func resumeRig(t *testing.T, st *state.Store, d *resumeDriver, mode fleet.QuotaResumeMode) *Service {
	t.Helper()
	svc, err := NewWithState("owner", st)
	if err != nil {
		t.Fatal(err)
	}
	svc.quotaResume.manual = true
	svc.quotaResume.now = d.clock.now
	svc.SetQuotaResume(mode, "")
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}

func resumeStore(t *testing.T) *state.Store {
	t.Helper()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (s *Service) step() { s.quotaResumeStep(context.Background()) }

// latestRun is the credential's run as health reports it.
func latestRun(t *testing.T, svc *Service, credential string) fleet.QuotaResumeRun {
	t.Helper()
	for _, r := range svc.quotaResumeHealth().Runs {
		if r.Credential == credential {
			return r
		}
	}
	t.Fatalf("no run for credential %q in %+v", credential, svc.quotaResumeHealth().Runs)
	return fleet.QuotaResumeRun{}
}

func wantSent(t *testing.T, d *resumeDriver, ids ...string) {
	t.Helper()
	if got := d.gotSent(); !slices.Equal(got, ids) {
		t.Fatalf("sent = %v, want %v", got, ids)
	}
}

func sessionsOf(r fleet.QuotaResumeRun) map[string]string {
	out := map[string]string{}
	for _, s := range r.Sessions {
		out[s.ID] = s.State
	}
	return out
}

func skippedOf(r fleet.QuotaResumeRun) map[string]string {
	out := map[string]string{}
	for _, s := range r.Skipped {
		out[s.ID] = s.Reason
	}
	return out
}

func resumedEvents(svc *Service) []fleet.SessionResumedPayload {
	svc.events.mu.Lock()
	defer svc.events.mu.Unlock()
	var out []fleet.SessionResumedPayload
	for _, ev := range svc.events.ring {
		if ev.Kind == fleet.EventSessionResumed {
			out = append(out, ev.Payload.(fleet.SessionResumedPayload))
		}
	}
	return out
}

// resetPassed is a limit of credential "c" whose reset passed ten minutes ago,
// with n sessions s1…sn cut off by it, s1 first.
func resetPassed(d *resumeDriver, n int) time.Time {
	reset := d.clock.now().Add(-10 * time.Minute)
	for i := 1; i <= n; i++ {
		d.cutOff(fmt.Sprintf("s%d", i), "c", 3*time.Hour-time.Duration(i)*time.Minute, reset)
	}
	d.block("c", 3*time.Hour, reset)
	return reset
}

func TestResumeProbesOldestThenPaces(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	resetPassed(d, 6)
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOn)

	svc.step()
	wantSent(t, d, "s1")
	svc.step()
	wantSent(t, d, "s1") // one send until it is answered
	if r := latestRun(t, svc, "c"); r.Phase != fleet.QuotaResumeProbing || r.Trigger != fleet.QuotaResumeAuto || r.Eligible != 6 {
		t.Fatalf("run = %+v", r)
	}

	lists := d.lists
	d.verdict(driver.ResumeServed, "s1")
	svc.step()
	if d.lists <= lists {
		t.Fatal("the probe's answer was not followed by a listing, so the block cannot clear")
	}
	wantSent(t, d, "s1", "s2", "s3", "s4") // four in the window, the probe one of them
	svc.step()
	wantSent(t, d, "s1", "s2", "s3", "s4")

	d.verdict(driver.ResumeServed, "s2", "s3", "s4")
	clock.add(resumePaceWindow)
	svc.step()
	wantSent(t, d, "s1", "s2", "s3", "s4", "s5", "s6")

	d.verdict(driver.ResumeServed, "s5", "s6")
	svc.step()
	r := latestRun(t, svc, "c")
	if r.Phase != fleet.QuotaResumeDone || r.Reason != fleet.QuotaResumeCompleted {
		t.Fatalf("run = %+v", r)
	}
	for _, s := range r.Sessions {
		if s.State != fleet.QuotaSessionResumed {
			t.Errorf("%s = %s, want resumed", s.ID, s.State)
		}
	}
	for range 5 {
		clock.add(time.Minute)
		svc.step()
	}
	wantSent(t, d, "s1", "s2", "s3", "s4", "s5", "s6")
	for _, o := range d.opts {
		if !o.Submit || !o.LiveLaneOnly || o.HumanRelay || o.From == nil || o.From.Agent != "muster" {
			t.Fatalf("send options = %+v", o)
		}
	}
	if d.texts[0] != fleet.DefaultQuotaResumeText {
		t.Fatalf("text = %q", d.texts[0])
	}
}

func TestResumeSkips(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	reset := clock.now().Add(-10 * time.Minute)
	for i, id := range []string{"draft", "asks", "held", "finished", "busy", "ok"} {
		d.cutOff(id, "c", time.Duration(10-i)*time.Minute+time.Hour, reset)
	}
	d.block("c", 3*time.Hour, reset)
	draft := fleet.SessionState{Status: fleet.StatusQuotaBlocked, WaitingOn: fleet.WaitingUnsentInput}
	d.setState("draft", draft)
	d.setState("asks", fleet.SessionState{Status: fleet.StatusQuotaBlocked, Prompt: &fleet.SessionPrompt{Kind: fleet.PromptToolPermission}})
	d.setState("busy", fleet.SessionState{Status: fleet.StatusWorking})
	d.setState("never-cut-off", fleet.SessionState{Status: fleet.StatusQuotaBlocked})
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOn)
	svc.holds.add(holdRecord{Session: "held", Runtime: "stub", Text: "earlier"}, time.Now())
	done := "1"
	started := resumeT0.Add(-24 * time.Hour)
	if _, err := svc.labels.merge("stub", "finished", &started, map[string]*string{fleet.LabelDone: &done}); err != nil {
		t.Fatal(err)
	}

	svc.step()
	wantSent(t, d, "ok")
	want := map[string]string{
		"draft": fleet.QuotaSkipUnsentInput, "asks": fleet.QuotaSkipPrompt, "held": fleet.QuotaSkipHold,
		"finished": fleet.QuotaSkipDone, "busy": fleet.QuotaSkipWorking,
	}
	for id, reason := range want {
		if got := skippedOf(latestRun(t, svc, "c"))[id]; got != reason {
			t.Errorf("%s skipped for %q, want %q", id, got, reason)
		}
		if d.claimed(id) {
			t.Errorf("%s was claimed though nothing was sent to it", id)
		}
	}
	for _, id := range []string{"draft", "asks", "finished", "busy", "ok"} {
		if svc.holds.openFor(id) {
			t.Errorf("a resume created a hold for %s", id)
		}
	}
	d.verdict(driver.ResumeServed, "ok")
	svc.step()
	wantSent(t, d, "ok")

	// The draft is gone: a later tick picks the session up.
	d.setState("draft", fleet.SessionState{Status: fleet.StatusQuotaBlocked})
	clock.add(time.Minute)
	svc.step()
	wantSent(t, d, "ok", "draft")
}

func TestRefusedProbePassesToNextOldest(t *testing.T) {
	cases := map[string]struct {
		answer func() (fleet.DeliveryReceipt, error)
		skip   string
		kept   bool // the claim stays
	}{
		"refused": {func() (fleet.DeliveryReceipt, error) {
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused}, nil
		}, fleet.QuotaSkipNotAccepted, false},
		"stalled": {func() (fleet.DeliveryReceipt, error) {
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeStalled}, nil
		}, fleet.QuotaSkipStalled, false},
		"not ready": {func() (fleet.DeliveryReceipt, error) {
			return fleet.DeliveryReceipt{}, fmt.Errorf("busy: %w", driver.ErrSessionNotReady)
		}, fleet.QuotaSkipNotReady, false},
		"ended": {func() (fleet.DeliveryReceipt, error) {
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeEnded}, nil
		}, fleet.QuotaSkipEnded, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			clock := &resumeClock{t: resumeT0}
			d := newResumeDriver(clock)
			resetPassed(d, 2)
			d.answers["s1"] = tc.answer
			svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOn)

			svc.step()
			if got := d.gotTried(); !slices.Equal(got, []string{"s1", "s2"}) {
				t.Fatalf("tried = %v, want s1 then s2 in one pass", got)
			}
			wantSent(t, d, "s2")
			if got := skippedOf(latestRun(t, svc, "c"))["s1"]; got != tc.skip {
				t.Errorf("s1 skipped for %q, want %q", got, tc.skip)
			}
			if d.claimed("s1") != tc.kept {
				t.Errorf("s1 claimed = %v, want %v", d.claimed("s1"), tc.kept)
			}
			// A skip takes no place in the pace.
			if n := len(svc.quotaResume.paced["stub"]); !tc.kept && n != 1 {
				t.Errorf("paced = %d, want 1", n)
			}
		})
	}

	t.Run("all refuse", func(t *testing.T) {
		clock := &resumeClock{t: resumeT0}
		d := newResumeDriver(clock)
		resetPassed(d, 3)
		for _, id := range []string{"s1", "s2", "s3"} {
			d.answers[id] = cases["refused"].answer
		}
		st := resumeStore(t)
		svc := resumeRig(t, st, d, fleet.QuotaResumeOn)
		svc.step()
		if r := latestRun(t, svc, "c"); r.Phase != fleet.QuotaResumeDone || r.Reason != fleet.QuotaResumeNothingSent {
			t.Fatalf("run = %+v", r)
		}
		if ev := resumedEvents(svc); len(ev) != 0 {
			t.Fatalf("events = %+v", ev)
		}
		var doc resumeDoc
		if _, err := st.Load(resumeStateName, &doc); err != nil {
			t.Fatal(err)
		}
		for _, e := range doc.Entries {
			if e.Run != nil || !e.RetryAt.IsZero() || e.Backoff != 0 {
				t.Fatalf("kept in the state document: %+v", e)
			}
		}
		// No back-off: the next tick tries again.
		delete(d.answers, "s1")
		clock.add(time.Minute)
		svc.step()
		wantSent(t, d, "s1")
	})
}

func TestProbeRefusedStopsUntilNextReset(t *testing.T) {
	// s1's probe meets the limit again, three days out.
	refuse := func(d *resumeDriver) time.Time {
		next := d.clock.now().Add(72 * time.Hour)
		d.verdict(driver.ResumeRefused, "s1")
		d.cutOff("s1", "c", 0, next)
		d.block("c", 0, next)
		return next
	}
	setup := func(t *testing.T) (*resumeClock, *resumeDriver, *Service, *state.Store, time.Time) {
		clock := &resumeClock{t: resumeT0}
		d := newResumeDriver(clock)
		resetPassed(d, 3)
		// Left over from a limit that ended long ago.
		d.cutOff("leftover", "c", 241*time.Hour, clock.now().Add(-240*time.Hour))
		st := resumeStore(t)
		svc := resumeRig(t, st, d, fleet.QuotaResumeOn)
		svc.step()
		wantSent(t, d, "s1")
		next := refuse(d)
		svc.step()
		if r := latestRun(t, svc, "c"); r.Reason != fleet.QuotaResumeProbeRefused || sessionsOf(r)["s1"] != fleet.QuotaSessionRefused {
			t.Fatalf("run = %+v", r)
		}
		return clock, d, svc, st, next
	}
	// quiet steps the service until just before next and wants no send.
	quiet := func(t *testing.T, clock *resumeClock, d *resumeDriver, svc *Service, next time.Time) {
		for clock.now().Before(next.Add(-time.Hour)) {
			clock.add(time.Hour)
			svc.step()
		}
		wantSent(t, d, "s1")
	}
	drain := func(clock *resumeClock, d *resumeDriver, svc *Service) {
		for range 8 {
			d.verdict(driver.ResumeServed, d.gotSent()[1:]...)
			clock.add(time.Minute)
			svc.step()
		}
	}
	finish := func(t *testing.T, clock *resumeClock, d *resumeDriver, svc *Service, next time.Time) {
		clock.add(next.Add(20 * time.Minute).Sub(clock.now()))
		d.verdict(driver.ResumePending, "s1")
		svc.step()
		drain(clock, d, svc)
		// s1 once per refusal, the others once, the leftover never.
		wantSent(t, d, "s1", "s2", "s3", "s1")
	}

	t.Run("then all", func(t *testing.T) {
		clock, d, svc, _, next := setup(t)
		quiet(t, clock, d, svc, next)
		finish(t, clock, d, svc, next)
	})
	t.Run("with a restart between", func(t *testing.T) {
		clock, d, svc, st, next := setup(t)
		quiet(t, clock, d, svc, next)
		_ = svc.Close()
		finish(t, clock, d, resumeRig(t, st, d, fleet.QuotaResumeOn), next)
	})
	t.Run("block cleared by another answer", func(t *testing.T) {
		clock, d, svc, _, next := setup(t)
		d.mu.Lock()
		delete(d.blocks, "c")
		d.mu.Unlock()
		// The sessions the old limit still holds are candidates at once; s1,
		// whose own reset is in the future, is not.
		clock.add(time.Minute)
		svc.step()
		drain(clock, d, svc)
		wantSent(t, d, "s1", "s2", "s3")
		finishAt := next.Add(20 * time.Minute)
		clock.add(finishAt.Sub(clock.now()))
		d.verdict(driver.ResumePending, "s1")
		svc.step()
		wantSent(t, d, "s1", "s2", "s3", "s1")
	})
}

func TestProbeTimeoutBacksOff(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	resetPassed(d, 3)
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOn)
	svc.step()

	for i, wait := range []time.Duration{resumeBackoffFirst, 2 * resumeBackoffFirst} {
		clock.add(resumeProbeWait)
		svc.step()
		if r := latestRun(t, svc, "c"); r.Reason != fleet.QuotaResumeProbeTimeout {
			t.Fatalf("run = %+v", r)
		}
		clock.add(wait - time.Minute)
		svc.step()
		if n := len(d.gotSent()); n != i+1 {
			t.Fatalf("sent %d before the back-off of %v ended", n, wait)
		}
		clock.add(time.Minute)
		svc.step()
		if n := len(d.gotSent()); n != i+2 {
			t.Fatalf("sent %d after the back-off of %v, want %d", n, wait, i+2)
		}
	}
	wantSent(t, d, "s1", "s2", "s3")
}

func TestUnknownOutcomeIsNeverResent(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	resetPassed(d, 1)
	d.answers["s1"] = func() (fleet.DeliveryReceipt, error) {
		return fleet.DeliveryReceipt{}, errors.New("the terminal went away")
	}
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOn)
	svc.step()
	for range 30 {
		clock.add(20 * time.Minute)
		svc.step()
	}
	got, _, ferr := svc.startQuotaResume(context.Background(), "stub", "person", "")
	if ferr != nil || len(got.Runs) != 1 || skippedOf(got.Runs[0])["s1"] != fleet.QuotaSkipAlready {
		t.Fatalf("manual = %+v %v", got, ferr)
	}
	svc.step()
	if tried := d.gotTried(); len(tried) != 1 || !d.claimed("s1") {
		t.Fatalf("tried = %v, claimed = %v", tried, d.claimed("s1"))
	}
	if ev := resumedEvents(svc); len(ev) != 1 || ev[0].Outcome != fleet.OutcomeUnknown {
		t.Fatalf("events = %+v", ev)
	}
}

func TestRunContinuesAfterRestart(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	resetPassed(d, 6)
	st := resumeStore(t)
	svc := resumeRig(t, st, d, fleet.QuotaResumeOn)
	svc.step()
	wantSent(t, d, "s1")
	_ = svc.Close()

	// Probing: the new process waits for the same send.
	svc = resumeRig(t, st, d, fleet.QuotaResumeOn)
	id := latestRun(t, svc, "c").ID
	svc.step()
	wantSent(t, d, "s1")
	d.verdict(driver.ResumeServed, "s1")
	svc.step()
	wantSent(t, d, "s1", "s2", "s3", "s4")
	_ = svc.Close()

	// Resuming: the pace holds across the restart, and nobody is asked twice.
	svc = resumeRig(t, st, d, fleet.QuotaResumeOn)
	svc.step()
	wantSent(t, d, "s1", "s2", "s3", "s4")
	clock.add(resumePaceWindow)
	svc.step()
	wantSent(t, d, "s1", "s2", "s3", "s4", "s5", "s6")
	if r := latestRun(t, svc, "c"); r.ID != id {
		t.Fatalf("run id %s, want %s", r.ID, id)
	}
}

func TestTwoCredentialsRunIndependently(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	reset := clock.now().Add(-10 * time.Minute)
	for i, id := range []string{"a1", "a2"} {
		d.cutOff(id, "a", time.Hour-time.Duration(i)*time.Minute, reset)
	}
	for i, id := range []string{"b1", "b2"} {
		d.cutOff(id, "b", time.Hour-time.Duration(i)*time.Minute, reset)
	}
	d.block("a", time.Hour, reset)
	d.block("b", time.Hour, reset)
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOn)

	svc.step()
	sent := d.gotSent()
	slices.Sort(sent)
	if !slices.Equal(sent, []string{"a1", "b1"}) {
		t.Fatalf("sent = %v, want one probe per credential", sent)
	}
	d.verdict(driver.ResumeRefused, "a1")
	d.verdict(driver.ResumeServed, "b1")
	d.cutOff("a1", "a", 0, clock.now().Add(5*time.Hour))
	d.block("a", 0, clock.now().Add(5*time.Hour))
	svc.step()
	if !slices.Contains(d.gotSent(), "b2") || slices.Contains(d.gotSent(), "a2") {
		t.Fatalf("sent = %v, want b2 and not a2", d.gotSent())
	}
	if r := latestRun(t, svc, "a"); r.Reason != fleet.QuotaResumeProbeRefused {
		t.Fatalf("a = %+v", r)
	}
}

func TestOneResumedEventPerResume(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	resetPassed(d, 3)
	st := resumeStore(t)
	svc := resumeRig(t, st, d, fleet.QuotaResumeOn)
	svc.step()
	d.verdict(driver.ResumeServed, "s1")
	svc.step()
	d.verdict(driver.ResumeServed, "s2", "s3")
	svc.step()
	svc.step()

	got := resumedEvents(svc)
	if len(got) != 3 {
		t.Fatalf("events = %+v, want one per send", got)
	}
	run := latestRun(t, svc, "c")
	for i, p := range got {
		id := fmt.Sprintf("s%d", i+1)
		role := "paced"
		if i == 0 {
			role = "probe"
		}
		if p.Ref.ID != id || p.Ref.Machine != "owner" || p.Credential != "c" || p.RunID != run.ID ||
			p.Role != role || p.Trigger != fleet.QuotaResumeAuto || p.Outcome != fleet.OutcomeSubmitted ||
			p.CutOffAt.IsZero() || p.StartedAt == nil {
			t.Errorf("event %d = %+v", i, p)
		}
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "usage limit has reset") {
			t.Errorf("the event carries the text: %s", raw)
		}
		// A subscriber asking about one session is told about no other, from
		// this machine's payload and from a peer's decoded one.
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		for _, payload := range []any{p, decoded} {
			if subject, _, _ := eventSubject(fleet.Event{Kind: fleet.EventSessionResumed, Payload: payload}); subject != id {
				t.Errorf("subject of a %T = %q, want %q", payload, subject, id)
			}
		}
	}
	// Each send is in the input audit, without the text.
	audit := 0
	svc.inputAudit.mu.Lock()
	defer svc.inputAudit.mu.Unlock()
	for _, rec := range svc.inputAudit.recs {
		if rec.Direction == "resumed" {
			audit++
			if rec.Principal != "muster" || rec.Bytes != len(fleet.DefaultQuotaResumeText) {
				t.Errorf("audit record = %+v", rec)
			}
			// muster #738: the driver was handed this record's id, so the
			// session's entry names the service as who sent the text.
			want := fleet.RecordSender{Kind: fleet.SenderService, Name: "muster", Machine: "owner"}
			if rec.Sender == nil || *rec.Sender != want {
				t.Errorf("sender = %+v, want %+v", rec.Sender, want)
			}
			if !slices.ContainsFunc(d.opts, func(o driver.SendOptions) bool { return o.DeliveryID == rec.ID }) {
				t.Errorf("record %s: no send carried its id", rec.ID)
			}
		}
	}
	if audit != 3 {
		t.Fatalf("audit records = %d, want 3", audit)
	}
}

// ---------------------------------------------------------------------------
// A login change before the reset: a person's trigger only
// ---------------------------------------------------------------------------

// loggedInAgain is a limit not yet reset whose login has changed since.
func loggedInAgain(d *resumeDriver, n int) {
	reset := d.clock.now().Add(2 * time.Hour)
	for i := 1; i <= n; i++ {
		d.cutOff(fmt.Sprintf("s%d", i), "c", time.Hour-time.Duration(i)*time.Minute, reset)
	}
	d.block("c", time.Hour, reset)
	d.blocks["c"].LoginChanged = true
}

func TestLoginChangeAloneSendsNothing(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	loggedInAgain(d, 3)
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOn)
	for range 10 {
		clock.add(6 * time.Minute)
		svc.step()
	}
	wantSent(t, d)
	if b := d.QuotaBlocks(); len(b) != 1 || b[0].State != "" {
		t.Fatalf("block = %+v, want it standing and not due", b)
	}
}

// The default configuration sends nothing, however long after the reset the
// service goes on ticking; the same block with the setting on is asked.
func TestResumeOffSendsNothingAfterTheReset(t *testing.T) {
	for _, mode := range []fleet.QuotaResumeMode{fleet.QuotaResumeOff, fleet.QuotaResumeOn} {
		clock := &resumeClock{t: resumeT0}
		d := newResumeDriver(clock)
		loggedInAgain(d, 3)
		svc := resumeRig(t, resumeStore(t), d, mode)
		// loggedInAgain's limit resets later than now: go well past it.
		for range 30 {
			clock.add(6 * time.Minute)
			svc.step()
		}
		if b := d.QuotaBlocks(); len(b) != 1 || b[0].State != fleet.QuotaResetDue {
			t.Fatalf("%s: setup: block = %+v, want it due", mode, b)
		}
		sent := len(d.gotSent())
		if mode == fleet.QuotaResumeOff && sent != 0 {
			t.Errorf("off: %d sends", sent)
		}
		if mode == fleet.QuotaResumeOn && sent == 0 {
			t.Error("on: nothing sent, so this block proves nothing about off")
		}
	}
}

func TestManualResumeBeforeResetAfterLoginChange(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	loggedInAgain(d, 3)
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOff)
	got, started, ferr := svc.startQuotaResume(context.Background(), "stub", "person", "")
	if ferr != nil || !started || len(got.Runs) != 1 || got.Runs[0].Eligible != 3 || got.Runs[0].Trigger != fleet.QuotaResumeManual {
		t.Fatalf("call = %+v %v %v", got, started, ferr)
	}
	wantSent(t, d) // the call itself sends nothing
	svc.step()
	wantSent(t, d, "s1")
	d.verdict(driver.ResumeServed, "s1")
	svc.step()
	wantSent(t, d, "s1", "s2", "s3")
	if len(d.QuotaBlocks()) != 0 {
		t.Fatal("the block did not clear on the probe's answer")
	}
	d.verdict(driver.ResumeServed, "s2", "s3")
	svc.step()
	if r := latestRun(t, svc, "c"); r.Reason != fleet.QuotaResumeCompleted {
		t.Fatalf("run = %+v", r)
	}
}

func TestProbeOnAccountDialogIsReportedAndTheNextTried(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	loggedInAgain(d, 3)
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOff)
	if _, _, ferr := svc.startQuotaResume(context.Background(), "stub", "person", "c"); ferr != nil {
		t.Fatal(ferr)
	}
	svc.step()
	wantSent(t, d, "s1")
	d.setState("s1", fleet.SessionState{Status: fleet.StatusWaitingInput, Prompt: &fleet.SessionPrompt{Kind: fleet.PromptAccountChanged}})
	svc.step()
	wantSent(t, d, "s1", "s2")
	if got := sessionsOf(latestRun(t, svc, "c"))["s1"]; got != fleet.QuotaSessionAccountDialog {
		t.Fatalf("s1 = %q", got)
	}
	if !d.claimed("s1") {
		t.Fatal("the claim of a session on the dialog was dropped")
	}
	d.verdict(driver.ResumeServed, "s2")
	svc.step()
	wantSent(t, d, "s1", "s2", "s3")
}

// The setting is read at start and nothing cancels a run, so turning it off is
// the only way to stop one: an automatic run saved in either phase sends nothing
// more.
func TestOffEndsAnAutomaticRunLeftUnfinished(t *testing.T) {
	for _, phase := range []fleet.QuotaResumePhase{fleet.QuotaResumeProbing, fleet.QuotaResumeResuming} {
		clock := &resumeClock{t: resumeT0}
		d := newResumeDriver(clock)
		resetPassed(d, 10)
		st := resumeStore(t)
		svc := resumeRig(t, st, d, fleet.QuotaResumeOn)
		svc.step()
		if phase == fleet.QuotaResumeResuming {
			d.verdict(driver.ResumeServed, "s1")
			svc.step()
		}
		if r := latestRun(t, svc, "c"); r.Phase != phase {
			t.Fatalf("%s: setup: run = %+v", phase, r)
		}
		before := d.gotSent()
		_ = svc.Close()

		svc = resumeRig(t, st, d, fleet.QuotaResumeOff)
		for range 10 {
			d.verdict(driver.ResumeServed, d.gotSent()...)
			clock.add(time.Minute)
			svc.step()
		}
		wantSent(t, d, before...)
		if r := latestRun(t, svc, "c"); r.Phase != fleet.QuotaResumeDone || r.Reason != fleet.QuotaResumeSettingOff {
			t.Fatalf("%s: run = %+v", phase, r)
		}
		_ = svc.Close()
	}
}

// A run a person asked for goes on across a restart, whatever the setting.
func TestAPersonsRunContinuesWithTheSettingOff(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	loggedInAgain(d, 3)
	st := resumeStore(t)
	svc := resumeRig(t, st, d, fleet.QuotaResumeOff)
	if _, _, ferr := svc.startQuotaResume(context.Background(), "stub", "person", ""); ferr != nil {
		t.Fatal(ferr)
	}
	svc.step()
	wantSent(t, d, "s1")
	_ = svc.Close()

	svc = resumeRig(t, st, d, fleet.QuotaResumeOff)
	d.verdict(driver.ResumeServed, "s1")
	svc.step()
	wantSent(t, d, "s1", "s2", "s3")
}

// breakStore makes every save fail until the returned func is called.
func breakStore(t *testing.T, dir string) (mend func()) {
	t.Helper()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// A caller told "it was not started" is told the truth: nothing is left in
// memory to send once saving works again.
func TestARunThatCouldNotBeSavedNeverSends(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	loggedInAgain(d, 3)
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc := resumeRig(t, st, d, fleet.QuotaResumeOff)

	mend := breakStore(t, dir)
	_, started, ferr := svc.startQuotaResume(context.Background(), "stub", "person", "")
	if ferr == nil || ferr.Kind != fleet.ErrorUnreachable || started {
		t.Fatalf("call = %v %v, want it refused", started, ferr)
	}
	mend()
	svc.step()
	wantSent(t, d)
	if runs := svc.quotaResumeHealth().Runs; len(runs) != 0 {
		t.Fatalf("runs = %+v", runs)
	}
	got, _, ferr := svc.startQuotaResume(context.Background(), "stub", "person", "")
	if ferr != nil || len(got.Runs) != 1 || got.Runs[0].Joined {
		t.Fatalf("second call = %+v %v, want a run of its own", got, ferr)
	}
}

// A join that cannot be saved leaves the automatic run as it was.
func TestAJoinThatCouldNotBeSavedChangesNothing(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	resetPassed(d, 3)
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc := resumeRig(t, st, d, fleet.QuotaResumeOn)
	svc.step()
	mend := breakStore(t, dir)
	defer mend()
	if _, _, ferr := svc.startQuotaResume(context.Background(), "stub", "person", ""); ferr == nil {
		t.Fatal("the join was not refused")
	}
	if r := latestRun(t, svc, "c"); r.Trigger != fleet.QuotaResumeAuto {
		t.Fatalf("run = %+v", r)
	}
}

// A person's call that finds an automatic run keeps the reach of a person's
// call: it becomes theirs.
func TestACallTakesOverAnAutomaticRun(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	resetPassed(d, 1)
	d.cutOff("untimed", "c", time.Hour, time.Time{}) // never automatic
	st := resumeStore(t)
	svc := resumeRig(t, st, d, fleet.QuotaResumeOn)
	svc.step()
	wantSent(t, d, "s1")

	got, started, ferr := svc.startQuotaResume(context.Background(), "stub", "person", "")
	if ferr != nil || !started || len(got.Runs) != 1 || !got.Runs[0].Joined ||
		got.Runs[0].Trigger != fleet.QuotaResumeManual || got.Runs[0].Eligible != 2 {
		t.Fatalf("call = %+v %v %v", got, started, ferr)
	}
	_ = svc.Close()

	// And, a person having asked, it outlives the setting being turned off.
	svc = resumeRig(t, st, d, fleet.QuotaResumeOff)
	d.verdict(driver.ResumeServed, "s1")
	svc.step()
	wantSent(t, d, "s1", "untimed")
	if d.senders[1] != "person" {
		t.Fatalf("senders = %v", d.senders)
	}
}

// With a pass in progress, only a call that takes an automatic run over waits
// for it, and a caller gone by then changes nothing.
func TestOnlyATakeOverWaitsForThePass(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	resetPassed(d, 3)
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOn)
	svc.step() // "c" has an automatic run
	d.cutOff("other", "d", time.Hour, time.Time{})
	d.block("d", time.Hour, time.Time{})

	type answer struct {
		got  fleet.QuotaResumeStarted
		ferr *fleet.Error
	}
	call := func(ctx context.Context, credential string) <-chan answer {
		ch := make(chan answer, 1)
		go func() {
			got, _, ferr := svc.startQuotaResume(ctx, "stub", "person", credential)
			ch <- answer{got, ferr}
		}()
		return ch
	}

	svc.quotaResume.stepMu.Lock() // the pass in progress
	held := true
	release := func() {
		if held {
			held = false
			svc.quotaResume.stepMu.Unlock()
		}
	}
	defer release()

	select {
	case a := <-call(context.Background(), "d"):
		if a.ferr != nil || len(a.got.Runs) != 1 || a.got.Runs[0].Joined {
			t.Fatalf("a run of its own = %+v %v", a.got, a.ferr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a call with nothing to take over waited for the pass")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := call(ctx, "c")
	select {
	case a := <-waiting:
		t.Fatalf("a take-over did not wait for the pass: %+v %v", a.got, a.ferr)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	release()
	if a := <-waiting; a.ferr == nil || a.ferr.Kind != fleet.ErrorUnreachable || !a.ferr.Retryable {
		t.Fatalf("a caller that had gone = %+v %v", a.got, a.ferr)
	}
	if r := latestRun(t, svc, "c"); r.Trigger != fleet.QuotaResumeAuto {
		t.Fatalf("run = %+v, want it left alone", r)
	}
}

// A session that may not be sent to costs one read of itself, never a round of
// verdict reads.
func TestSkippedSessionsCostNoVerdictReads(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	resetPassed(d, 49)
	for i := 10; i <= 49; i++ {
		d.setState(fmt.Sprintf("s%d", i), fleet.SessionState{Status: fleet.StatusQuotaBlocked, ComposerDigest: "draft"})
	}
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOn)
	svc.step()
	d.verdict(driver.ResumeServed, "s1")
	for range 3 {
		svc.step()
		clock.add(resumePaceWindow + time.Second)
	}
	if n := len(d.gotSent()); n != 9 {
		t.Fatalf("setup: %d sends, want 9: the probe and eight unanswered", n)
	}
	d.mu.Lock()
	d.reads, d.verdictReads = 0, 0
	d.mu.Unlock()
	svc.step()
	d.mu.Lock()
	defer d.mu.Unlock()
	// Eight verdicts, each with a look for the account dialog, and one read of
	// each of the forty with a draft.
	if d.verdictReads != 8 || d.reads != 48 {
		t.Fatalf("one pass read %d verdicts and %d states, want 8 and 48", d.verdictReads, d.reads)
	}
}

// ---------------------------------------------------------------------------
// The route
// ---------------------------------------------------------------------------

func TestQuotaResumeRoute(t *testing.T) {
	clock := &resumeClock{t: resumeT0}
	d := newResumeDriver(clock)
	svc := resumeRig(t, resumeStore(t), d, fleet.QuotaResumeOff)
	if err := svc.RegisterLocalDriver("plain", &holdSession{Driver: stub.Driver{DeadlineMs: 500}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "sender", Token: "send-token", Grants: []Grant{GrantSend, GrantRead}},
		{Name: "reader", Token: "read-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)
	post := func(t *testing.T, runtime, token, body string) (int, fleet.QuotaResumeStarted) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/runtimes/"+runtime+"/quota/resume", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var got fleet.QuotaResumeStarted
		_ = json.NewDecoder(resp.Body).Decode(&got)
		return resp.StatusCode, got
	}

	if status, got := post(t, "stub", "send-token", ""); status != 200 || len(got.Runs) != 0 {
		t.Fatalf("nothing cut off: %d %+v", status, got)
	}
	// Before the reset time, with the setting off.
	loggedInAgain(d, 2)
	d.setState("s1", fleet.SessionState{Status: fleet.StatusWorking})
	d.setState("s2", fleet.SessionState{Status: fleet.StatusWorking})
	status, got := post(t, "stub", "send-token", "{}")
	if status != 200 || len(got.Runs) != 1 || got.Runs[0].Reason != fleet.QuotaResumeNothingEligible ||
		skippedOf(got.Runs[0])["s1"] != fleet.QuotaSkipWorking {
		t.Fatalf("nothing eligible: %d %+v", status, got)
	}
	for _, tc := range []struct {
		runtime, token, body string
		status               int
	}{
		{"stub", "read-token", "", http.StatusUnauthorized},
		{"stub", "send-token", `{"nope":1}`, http.StatusBadRequest},
		{"absent", "send-token", "", http.StatusNotFound},
		{"plain", "send-token", "", http.StatusNotImplemented},
	} {
		if status, _ := post(t, tc.runtime, tc.token, tc.body); status != tc.status {
			t.Errorf("%s %s %q: %d, want %d", tc.runtime, tc.token, tc.body, status, tc.status)
		}
	}

	d.setState("s1", fleet.SessionState{Status: fleet.StatusQuotaBlocked})
	d.setState("s2", fleet.SessionState{Status: fleet.StatusQuotaBlocked})
	status, got = post(t, "stub", "send-token", "")
	if status != 202 || len(got.Runs) != 1 || got.Runs[0].Eligible != 2 || got.Runs[0].Joined || got.Runs[0].ID == "" {
		t.Fatalf("start: %d %+v", status, got)
	}
	id := got.Runs[0].ID
	if status, got = post(t, "stub", "send-token", ""); status != 202 || len(got.Runs) != 1 || !got.Runs[0].Joined || got.Runs[0].ID != id {
		t.Fatalf("join: %d %+v", status, got)
	}

	d.block("refused-cred", time.Hour, time.Time{})
	d.blocks["refused-cred"].Cause = fleet.QuotaCauseCredentialRefused
	if status, _ = post(t, "stub", "send-token", `{"credential":"refused-cred"}`); status != http.StatusConflict {
		t.Errorf("refused credential: %d, want 409", status)
	}

	// Health names the mode and the run.
	code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/health", "read-token", nil, nil)
	var health struct {
		QuotaResume fleet.QuotaResumeHealth `json:"quotaResume"`
	}
	if err := json.Unmarshal(raw, &health); err != nil || code != 200 {
		t.Fatalf("health: %d %v", code, err)
	}
	if health.QuotaResume.Mode != fleet.QuotaResumeOff || len(health.QuotaResume.Runs) != 1 || health.QuotaResume.Runs[0].ID != id {
		t.Fatalf("health = %+v", health.QuotaResume)
	}

	// Without a state directory nothing could be remembered.
	bare := New("owner")
	if err := bare.RegisterLocalDriver("stub", newResumeDriver(clock)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bare.Close() })
	if _, _, ferr := bare.startQuotaResume(context.Background(), "stub", "person", ""); ferr == nil || ferr.Kind != fleet.ErrorUnsupported {
		t.Errorf("without a state directory: %v", ferr)
	}
}

func TestQuotaResumeRouteRefusesASessionCredential(t *testing.T) {
	d := newResumeDriver(&resumeClock{t: resumeT0})
	_, srv, store := sessionCredServer(t, d)
	token := mintBare(t, store, "s1")
	code, raw := labelCall(t, http.MethodPost, srv.URL+"/v1/runtimes/fake/quota/resume", token, nil, nil)
	if code != http.StatusUnauthorized || !strings.Contains(string(raw), fleet.ReasonSessionCredential) {
		t.Fatalf("session credential: %d %s", code, raw)
	}
}
