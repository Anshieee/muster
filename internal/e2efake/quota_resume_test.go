//go:build !windows

package e2efake

// The resume after a usage limit (muster #623) with both halves in one process:
// the service's runner, and the terminal driver's facts and claims (#814).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// quotaProbeHeld is how long the probe's answer is held back while nobody else
// may be sent to: two of the runner's passes over an active run, which are 5
// seconds apart, and a margin.
const quotaProbeHeld = 12 * time.Second

// ownTerminal is the terminal runtime with the real driver as it is: several
// sessions share the case, so the order between the driver and a stand-in's turn
// is the case's to keep, not the one-session wrapper's.
type ownTerminal struct{ termRuntime }

func (r ownTerminal) Start(t *testing.T, sc Scenario) Backend {
	return ownBackend{r.termRuntime.Start(t, sc).(*termBackend)}
}

type ownBackend struct{ *termBackend }

func (b ownBackend) Driver(t *testing.T) (driver.Driver, func()) {
	d, stop := b.termBackend.Driver(t)
	return d.(*termDriver).Driver, stop
}

// scripted is one session of the case: the harness aimed at it.
type scripted struct {
	*harness
	name string
}

// openScripted starts a session that plays turns, from a working directory of
// its own.
func (h *harness) openScripted(name string, turns ...[]Step) scripted {
	h.t.Helper()
	view := *h
	view.cwd = filepath.Join(h.be.Root(), name)
	if err := os.MkdirAll(view.cwd, 0o700); err != nil {
		h.t.Fatal(err)
	}
	raw, err := json.Marshal(Scenario{Turns: turns})
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(view.cwd, termScript), raw, 0o600); err != nil {
		h.t.Fatal(err)
	}
	var sess fleet.Session
	view.into(view.request("POST", "/v1/machines/"+contractMachine+"/sessions",
		map[string]any{"cwd": view.cwd, "name": name, "runtime": view.be.RuntimeID()},
		"Idempotency-Key", "quota-"+name), "create "+name, &sess)
	view.id = sess.ID
	view.await(fleet.StatusIdle)
	return scripted{harness: &view, name: name}
}

// release lets the stand-in play its turn n.
func (s scripted) release(n string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.cwd, termProceed+n), nil, 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// settled waits until the stand-in's turn n has gone as far as it can.
func (s scripted) settled(n string) {
	s.t.Helper()
	waitFor(s.t, s.name+" turn "+n, func() bool {
		_, err := os.Stat(filepath.Join(s.cwd, termSettled+n))
		return err == nil
	})
}

// prompts is every message the stand-in was given.
func (s scripted) prompts() []string { return readLines(s.t, filepath.Join(s.cwd, termPrompts)) }

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("waited for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// listed is one listing of this machine: what moves the driver's facts, so a
// refusal becomes a cut-off and a block.
func (h *harness) listed() map[string]fleet.SessionState {
	h.t.Helper()
	var list struct {
		Items []fleet.Session `json:"items"`
	}
	h.into(h.request("GET", "/v1/sessions?scope=local", nil), "listing", &list)
	out := map[string]fleet.SessionState{}
	for _, s := range list.Items {
		out[s.ID] = s.State
	}
	return out
}

func (h *harness) resumeHealth() fleet.QuotaResumeHealth {
	h.t.Helper()
	var health struct {
		QuotaResume fleet.QuotaResumeHealth `json:"quotaResume"`
	}
	h.into(h.request("GET", "/v1/health", nil), "health", &health)
	return health.QuotaResume
}

// TestQuotaResumeTerminal: one credential, two sessions a usage limit cut off
// and one it did not, the reset time passed. The runner's own tests use a fake
// driver and the driver's tests run no runner; this is the one place the two
// meet.
func TestQuotaResumeTerminal(t *testing.T) {
	h := newHarness(t, ownTerminal{}, Scenario{})

	// The words of a refusal whose reset passed 5 minutes ago. The rows are
	// dated back past it: the runner leaves a block younger than 15 minutes
	// alone.
	words := "You’ve hit your session limit · resets " +
		time.Now().Add(-5*time.Minute).UTC().Format("3:04pm") + " (UTC)"
	answered := Step{Kind: stepAssistant, Text: "carried on"}

	// The one not cut off answered before the limit was met, so its answer says
	// nothing about the account now.
	before := Step{Kind: stepAssistant, Text: "done", Ago: 30 * time.Minute}
	spared := h.openScripted("alpha", turn(echo(), before, idle()), turn(echo(), answered, idle()))
	// The older refusal is on the name that sorts later, so the order can only
	// come from the refusals' own times.
	newer := h.openScripted("bravo", turn(echo(), limited(words, 20*time.Minute), idle()), turn(echo(), answered, idle()))
	older := h.openScripted("charlie", turn(echo(), limited(words, 25*time.Minute), idle()), turn(echo(), answered, idle()))

	for _, s := range []scripted{spared, older, newer} {
		s.sendQueued("work on it")
		s.release("1")
		s.settled("1")
		want := fleet.StatusQuotaBlocked
		if s.name == spared.name {
			want = fleet.StatusIdle
		}
		waitFor(t, s.name+" to read "+string(want), func() bool { return h.listed()[s.id].Status == want })
	}

	states := h.listed()
	for _, s := range []scripted{older, newer} {
		if st := states[s.id]; st.Status != fleet.StatusQuotaBlocked {
			t.Fatalf("%s is %q (%s), want it cut off", s.name, st.Status, st.Evidence)
		}
	}
	if q := states[spared.id].Quota; q == nil || q.CutOffAt != nil || q.State != fleet.QuotaResetDue {
		t.Fatalf("the session not cut off reads %+v (%s), want the account's block past its reset, and no cut-off",
			q, states[spared.id].Evidence)
	}
	nobodySent := func(when string) {
		t.Helper()
		for _, s := range []scripted{spared, older, newer} {
			if got := s.prompts(); len(got) != 1 {
				t.Fatalf("%s: %s was given %q", when, s.name, got)
			}
		}
	}

	// Off: the loop is asked for, and nothing goes to anybody. A runner that
	// sent with the setting off would do it in the pass it starts with.
	h.svc.SetQuotaResume(fleet.QuotaResumeOff, "")
	h.svc.ResumeQuota()
	time.Sleep(2 * time.Second)
	nobodySent("with the setting off")
	if got := h.resumeHealth(); got.Mode != fleet.QuotaResumeOff || len(got.Runs) != 0 {
		t.Fatalf("with the setting off the health block reads %+v", got)
	}

	// On: the oldest refusal is asked first, and alone.
	h.svc.SetQuotaResume(fleet.QuotaResumeOn, "")
	h.svc.ResumeQuota()
	waitFor(t, "the probe", func() bool { return len(older.prompts()) == 2 })
	time.Sleep(quotaProbeHeld)
	for _, s := range []scripted{spared, newer} {
		if got := s.prompts(); len(got) != 1 {
			t.Fatalf("while the probe was unanswered, %s was given %q", s.name, got)
		}
	}
	if q := h.listed()[spared.id].Quota; q == nil {
		t.Fatal("the block cleared before the probe was answered")
	}

	// Its answer is recorded: the block clears, and the other is resumed. Its
	// own answer is still held back, so the block cleared on the first one.
	older.release("2")
	older.settled("2")
	waitFor(t, "the second resume", func() bool { return len(newer.prompts()) == 2 })
	for id, st := range h.listed() {
		if st.Quota != nil && !st.Quota.Lifted {
			t.Errorf("after the first answer %s still reads the block: %+v (%s)", id, st.Quota, st.Evidence)
		}
	}
	newer.release("2")
	newer.settled("2")

	var run fleet.QuotaResumeRun
	waitFor(t, "the run to end", func() bool {
		runs := h.resumeHealth().Runs
		if len(runs) != 1 || runs[0].Phase != fleet.QuotaResumeDone {
			return false
		}
		run = runs[0]
		return true
	})
	if run.Trigger != fleet.QuotaResumeAuto || run.Reason != fleet.QuotaResumeCompleted || len(run.Sessions) != 2 {
		t.Fatalf("the run ended as %+v", run)
	}
	for i, want := range []struct{ id, role string }{{older.id, "probe"}, {newer.id, "paced"}} {
		if got := run.Sessions[i]; got.ID != want.id || got.Role != want.role || got.State != fleet.QuotaSessionResumed {
			t.Errorf("send %d was %+v, want %s as %s, resumed", i+1, got, want.id, want.role)
		}
	}
	for _, s := range []scripted{older, newer} {
		if got := s.prompts(); len(got) != 2 {
			t.Errorf("%s was given %q, want its task and one resume", s.name, got)
		}
	}
	if got := spared.prompts(); len(got) != 1 {
		t.Errorf("the session not cut off was given %q", got)
	}
}

// TestRefusalAfterAnAnswerTerminal: a session that answered once and was then
// refused reads quota_blocked, with its answer still on the screen above the
// notice (muster#826).
func TestRefusalAfterAnAnswerTerminal(t *testing.T) {
	h := newHarness(t, ownTerminal{}, Scenario{})
	const words = "You’ve hit your session limit · resets 3:40pm (UTC)"
	s := h.openScripted("delta",
		turn(echo(), Step{Kind: stepAssistant, Text: "done", Ago: 30 * time.Minute}, idle()),
		turn(echo(), limited(words, 20*time.Minute), idle()))

	s.sendQueued("work on it")
	s.release("1")
	s.settled("1")
	waitFor(t, "the answer", func() bool { return h.listed()[s.id].Status == fleet.StatusIdle })

	s.sendQueued("carry on")
	s.release("2")
	s.settled("2")
	waitFor(t, "the refusal", func() bool { return h.listed()[s.id].Status == fleet.StatusQuotaBlocked })
	if st := h.listed()[s.id]; st.Quota == nil || st.Quota.CutOffAt == nil || !strings.Contains(st.Quota.ResetHint, "3:40pm") {
		t.Fatalf("the refused session reads %+v (%s), want its cut-off and reset words", st.Quota, st.Evidence)
	}
}
