package service

// muster #775 at the routes: a switch the runtime applies after the call has
// returned is recorded from what the runtime answered, read when the session is.

import (
	"context"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// settleDriver types a switch and confirms nothing: what the runtime answers
// later is verdict.
type settleDriver struct {
	*switchingDriver
	verdict driver.SwitchVerdict
	asked   int
}

func (d *settleDriver) SwitchModel(_ context.Context, _ fleet.Request, ref fleet.SessionRef, model string) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeUnknown, Reason: "fixture",
		TypedSwitch: &fleet.TypedSwitch{Kind: "model", Value: model,
			StartedAt: *d.sessions[ref.ID].StartedAt, TypedAt: time.Now().Truncate(time.Millisecond)}}, nil
}

func (d *settleDriver) SettleSwitch(_ context.Context, p fleet.TypedSwitch, _ fleet.AbsolutePath, _ string) (driver.SwitchVerdict, fleet.TypedSwitch) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked++
	return d.verdict, p
}

func (d *settleDriver) answers(v driver.SwitchVerdict) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.verdict = v
}

// newLateRig is newModelRig over a settleDriver, after one switch to m2.
func newLateRig(t *testing.T) (*modelRig, *settleDriver) {
	t.Helper()
	r := newModelRig(t)
	late := &settleDriver{switchingDriver: r.d}
	r.srv.Close()
	r.bootWith(late)
	r.post("model", map[string]any{"model": "m2"})
	return r, late
}

func TestSettle_ASwitchAppliedLaterIsReported(t *testing.T) {
	r, late := newLateRig(t)
	r.reads("m1", "high") // the runtime has not answered
	r.bootWith(late)      // the command waits over a restart
	r.reads("m1", "high")
	late.answers(driver.SwitchApplied)
	r.reads("m2", "high")
	r.bootWith(late)
	r.reads("m2", "high")
}

func TestSettle_ADeclinedSwitchChangesNothing(t *testing.T) {
	r, late := newLateRig(t)
	late.answers(driver.SwitchNotApplied)
	r.reads("m1", "high")
	// It is answered: nothing asks about it again.
	late.answers(driver.SwitchApplied)
	r.reads("m1", "high")
}

func TestSettle_AReadByIDSettlesOnItsOwn(t *testing.T) {
	r, late := newLateRig(t)
	late.answers(driver.SwitchApplied)
	code, raw := labelCall(t, "GET", r.srv.URL+"/v1/machines/test-machine/sessions/"+r.id, testToken, nil, nil)
	if got := decodeSession(t, raw); code != 200 || got.Model != "m2" {
		t.Fatalf("read by id: %d %s, want model m2", code, raw)
	}
}

func TestSettle_AnAnswerNotYetReadReachesTheClosedRecord(t *testing.T) {
	r, late := newLateRig(t)
	late.answers(driver.SwitchApplied)
	closeSession(t, r.srv, r.id)
	r.closedWith("m2", "high")
}

func TestSettle_AReplacedSessionRecordsNothing(t *testing.T) {
	r, late := newLateRig(t)
	r.reads("m1", "high")

	late.mu.Lock()
	s := late.sessions[r.id]
	later := fleet.Timestamp(time.Now().Add(time.Hour).Truncate(time.Second))
	s.StartedAt = &later
	late.sessions[r.id] = s
	late.verdict = driver.SwitchApplied
	late.mu.Unlock()

	r.reads("", "") // another session under the id
	r.closedWith("m1", "high")
}

// An answer read late never replaces the value of a command typed after it.
func TestSettle_ALaterTypedCommandWins(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	at := r.tick()
	first := fleet.TypedSwitch{Kind: "model", Value: "first", StartedAt: *row.StartedAt, TypedAt: at}
	second := fleet.TypedSwitch{Kind: "model", Value: "second", StartedAt: *row.StartedAt, TypedAt: at.Add(time.Second)}

	r.awaitSwitch(runKind, "a", first, at)
	r.switchedAt(runKind, "a", row.StartedAt, switchModel, "second", second.TypedAt, at)
	if got := r.unanswered(runKind, ""); len(got) != 0 {
		t.Fatalf("an earlier command still waits after a later one was confirmed: %+v", got)
	}
	// The earlier call returns last, and its answer is read last.
	r.awaitSwitch(runKind, "a", first, at)
	if r.answered(runKind, "a", first, first, driver.SwitchApplied) || r.said(row).Model != "second" {
		t.Fatalf("model = %q, want the later-typed command's", r.said(row).Model)
	}

	// An earlier confirmation leaves a later command waiting.
	third := fleet.TypedSwitch{Kind: "model", Value: "third", StartedAt: *row.StartedAt, TypedAt: at.Add(3 * time.Second)}
	r.awaitSwitch(runKind, "a", third, at)
	r.switchedAt(runKind, "a", row.StartedAt, switchModel, "between", at.Add(2*time.Second), at)
	if !r.answered(runKind, "a", third, third, driver.SwitchApplied) || r.said(row).Model != "third" {
		t.Fatalf("model = %q, want third", r.said(row).Model)
	}
}
