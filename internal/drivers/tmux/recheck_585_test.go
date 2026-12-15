package tmux

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// #585. The terminal path used to end `unknown` at two points and then do
// nothing: the text had not rendered when the first landed-check window ran
// out, or the submit keystroke went nowhere while the composer still held the
// text. Both are acted on once, inside the same send, without relaxing the rule
// that submit is pressed only on text attributed to this delivery.

// A long, many-line message whose FIRST submit is dropped: the composer still
// holds it, so the submit is pressed once more and confirmed. Two keystrokes,
// one paste, a queued receipt — never a success while the text sits there.
func TestLongMultilineFirstSubmitDroppedIsRetriedOnce(t *testing.T) {
	f := twoSessions()
	f.collapsePastes = true
	f.swallowSubmits = 1
	d := newTestDriver(f)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}

	got, err := d.Send(context.Background(), testCaller, ref, briefText(20), driver.SendOptions{Submit: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeQueued {
		t.Fatalf("outcome = %s (%s), want queued after one retry", got.Outcome, got.Reason)
	}
	if !strings.Contains(got.Reason, "pressed once more") {
		t.Errorf("reason does not say the submit was retried: %q", got.Reason)
	}
	calls := f.callsSnapshot()
	if n := submitsIn(calls); n != 2 {
		t.Errorf("submit keystrokes = %d, want 2", n)
	}
	if n := pastesIn(calls); n != 1 {
		t.Errorf("pastes = %d, want 1 — the retry must not paste again", n)
	}
	c := d.counters.Snapshot()
	if c[counterSubmitUnconfirmedRetried] != 1 || c[counterSubmitUnconfirmedRetryConfirmed] != 1 {
		t.Errorf("counters retried=%d confirmed=%d, want 1 and 1",
			c[counterSubmitUnconfirmedRetried], c[counterSubmitUnconfirmedRetryConfirmed])
	}
	if _, kept := d.strandedRecordFor(ref.ID, "/work/alpha"); kept {
		t.Error("a confirmed retry left a stranded record")
	}
}

// Both submits dropped: not a success, not a third keystroke. The receipt is
// unknown, names the composer digest, and the record stays for a later resume.
func TestSubmitDroppedTwiceAnswersUnknownWithTheComposerDigest(t *testing.T) {
	f := twoSessions()
	f.collapsePastes = true
	f.swallowSubmit = true
	d := newTestDriver(f)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}

	got, err := d.Send(context.Background(), testCaller, ref, briefText(20), driver.SendOptions{Submit: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("outcome = %s (%s), want unknown", got.Outcome, got.Reason)
	}
	if n := submitsIn(f.callsSnapshot()); n != 2 {
		t.Errorf("submit keystrokes = %d, want exactly 2 (the send's own and one retry)", n)
	}
	rec, kept := d.strandedRecordFor(ref.ID, "/work/alpha")
	if !kept {
		t.Fatal("no stranded record kept for text still in the composer")
	}
	if rec.ComposerDigest == "" || !strings.Contains(got.Reason, "composer digest "+rec.ComposerDigest) {
		t.Errorf("reason %q does not quote the composer digest %q", got.Reason, rec.ComposerDigest)
	}
	if !strings.Contains(got.Reason, "did not register either") {
		t.Errorf("reason does not say the retry also failed: %q", got.Reason)
	}
}

// A submit that registered late leaves the composer empty; the last look then
// finds no composer holding this text, and nothing is pressed a second time.
func TestRegisteredSubmitIsNeverRetried(t *testing.T) {
	f := twoSessions()
	d := newTestDriver(f)
	got, err := d.Send(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"},
		"the instruction", driver.SendOptions{Submit: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeQueued {
		t.Fatalf("outcome = %s (%s)", got.Outcome, got.Reason)
	}
	if n := submitsIn(f.callsSnapshot()); n != 1 {
		t.Errorf("submit keystrokes = %d, want 1", n)
	}
	if n := d.counters.Snapshot()[counterSubmitUnconfirmedRetried]; n != 0 {
		t.Errorf("retried = %d, want 0", n)
	}
}

// A text that never renders is looked for once more, and when it still does
// not render nothing is submitted: the no-submit-on-unattributed-landing rule
// is unchanged.
func TestNeverRenderedTextIsRecheckedOnceAndNeverSubmitted(t *testing.T) {
	f := twoSessions()
	f.noEcho = true
	d := newTestDriver(f)
	got, err := d.Send(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"},
		"the instruction", driver.SendOptions{Submit: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("outcome = %s (%s), want unknown", got.Outcome, got.Reason)
	}
	if n := submitsIn(f.callsSnapshot()); n != 0 {
		t.Errorf("submit keystrokes = %d, want 0", n)
	}
	c := d.counters.Snapshot()
	if c[counterLandRechecked] != 1 || c[counterLandRecheckLanded] != 0 {
		t.Errorf("rechecked=%d landed=%d, want 1 and 0", c[counterLandRechecked], c[counterLandRecheckLanded])
	}
}

// The text renders after the first window ran out — the turn start-up shape
// from the incident. The second window attributes it, and only then is it
// submitted, exactly once.
func TestLateRenderIsFoundByTheSecondWindowAndSubmitted(t *testing.T) {
	f := twoSessions()
	f.noEcho = true
	const text = "the instruction"
	var afterPaste, flipped atomic.Int32
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "load-buffer" {
			afterPaste.Store(1)
		}
		if len(args) > 0 && args[0] == "capture-pane" && afterPaste.Load() > 0 && flipped.Load() == 0 {
			// The first look after the paste still sees an empty composer;
			// every later one sees the text.
			if afterPaste.Add(1) > 2 {
				flipped.Store(1)
				f.setCapture("%1", composerHolding(text))
			}
		}
		return f.exec(ctx, name, args...)
	}
	d := New("testbox", withExec(exec), withNonce(func() string { return testNonce }), withClock(newTestDriver(f).now))
	got, err := d.Send(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"},
		text, driver.SendOptions{Submit: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeQueued {
		t.Fatalf("outcome = %s (%s), want queued; counters %v", got.Outcome, got.Reason, d.counters.Snapshot())
	}
	if n := submitsIn(f.callsSnapshot()); n != 1 {
		t.Errorf("submit keystrokes = %d, want 1", n)
	}
	c := d.counters.Snapshot()
	if c[counterLandRechecked] != 1 || c[counterLandRecheckLanded] != 1 {
		t.Errorf("rechecked=%d landed=%d, want 1 and 1", c[counterLandRechecked], c[counterLandRecheckLanded])
	}
}
