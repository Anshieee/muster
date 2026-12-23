package tmux

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #86: a create-time prompt gets no delivery receipt directly on
// create, so a caller cannot tell "not delivered yet" from "never
// delivered". These tests exercise the fix through the real driver path —
// delivery_test.go in the root package already covers the fleet.PromptDelivery
// type's own round-trip and refusal-to-encode discipline.

// A create with no prompt must leave PromptDelivery absent — never a claim
// that a prompt was carried and delivered.
func TestCreate_NoPromptLeavesDeliveryAbsent(t *testing.T) {
	f := twoSessions()
	d := newTestDriver(f)
	sess, err := d.Create(context.Background(), testCaller, "key-quiet",
		fleet.SessionSpec{Name: "quiet", Cwd: "/work/x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if sess.PromptDelivery != nil {
		t.Errorf("PromptDelivery = %+v, want nil (no prompt was carried)", sess.PromptDelivery)
	}
}

// A create carrying a prompt must report it as pending immediately, on the
// 201 body itself — before the async settle goroutine has had any real
// chance to run. The session it targets never becomes ready (no composer
// ever paints), so this is not a race against the goroutine: pending is the
// only value it can ever produce here.
func TestCreate_PromptDeliveryPendingWhenNotYetDelivered(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = "  loading...\n" // no composer painted — never "ready"
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }))

	sess, err := d.Create(context.Background(), testCaller, "key-1",
		fleet.SessionSpec{Name: "alpha", Cwd: "/work/alpha", Prompt: "do the thing"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if sess.PromptDelivery == nil {
		t.Fatal("PromptDelivery is nil on a create that carried a prompt")
	}
	if sess.PromptDelivery.Outcome != nil {
		t.Errorf("Outcome = %v, want nil (not yet delivered) — this is exactly the "+
			"ambiguity #86 measured: idle-and-never-sent must not be confused with "+
			"idle-and-not-yet-delivered", *sess.PromptDelivery.Outcome)
	}
	if sess.PromptDelivery.Evidence == "" {
		t.Error("a pending delivery must still explain itself")
	}
}

// The invariant that matters most: every settleNewSession/deliverInitialPrompt
// exit that could otherwise leave a create's own prompt record unresolved
// forever must write a terminal outcome. A permanently-pending record is a
// worse false negative than the ambiguity #86 measured, because unlike an
// ordinary poll it never clears.
//
// #711 carves out exactly one exception, and only one: a refusal Send issues
// before writing anything for a cause the wait already handles (a dialog on
// screen, no composer yet, other text in the composer) is recorded PENDING,
// not refused, because settleNewSession keeps polling and delivers once the
// session is ready. Every other exit — including a refusal for a cause that
// waiting cannot fix, such as a dead session — still resolves terminally.
func TestPromptDeliveryAlwaysResolves(t *testing.T) {
	const cwd = "/work/alpha"
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}

	// seedRecord mimics what Create itself does (noteCreateRecord) without
	// going through the full create path — these tests drive
	// deliverInitialPrompt/settleNewSession directly, the same technique
	// TestDeliverInitialPromptCountsAStrandTheRetryCannotClear and
	// TestSettleNewSessionRecoversFromASwallowedInitialPromptSubmit already
	// use, for the same reason: pinning the exact exit under test rather
	// than routing it through Create's own naming/argv machinery.
	seedRecord := func(d *Driver, prompt string) {
		d.noteCreateRecord(ref.ID, cwd, fleet.SessionSpec{Cwd: cwd, Prompt: prompt})
	}

	t.Run("first attempt resolves without a retry", func(t *testing.T) {
		f := twoSessions()
		f.captures["%1"] = idleFixtureFor("alpha") // empty composer, ready
		d := newTestDriver(f)
		seedRecord(d, "hello")

		d.deliverInitialPrompt(context.Background(), testCaller, ref, "hello")

		rec, ok := d.createRecordFor(ref.ID, cwd)
		if !ok {
			t.Fatal("create record vanished")
		}
		if rec.PromptOutcome == "" {
			t.Fatal("PromptOutcome never resolved")
		}
		if rec.PromptOutcome == string(fleet.OutcomeUnknown) {
			t.Errorf("PromptOutcome = unknown on a delivery this substrate never needed to retry")
		}
		if rec.PromptEvidence == "" {
			t.Error("a resolved delivery must still carry evidence")
		}
	})

	t.Run("first attempt refused outright", func(t *testing.T) {
		// A dead session: Send refuses before writing anything, and readiness
		// reports the process has exited — a cause waiting cannot fix, so the
		// refusal is final (#711 keeps this path terminal; the waitable causes
		// are exercised separately below).
		ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
		f := twoSessions()
		f.sessions[0].dead = true
		d := newTestDriver(f)
		d.noteCreateRecord(ref.ID, cwd, fleet.SessionSpec{Cwd: cwd, Prompt: "hi"})

		d.deliverInitialPrompt(context.Background(), testCaller, ref, "hi")

		rec, ok := d.createRecordFor(ref.ID, cwd)
		if !ok || rec.PromptOutcome != string(fleet.OutcomeRefused) {
			t.Errorf("record = %+v (found=%v), want resolved refused", rec, ok)
		}
		if rec.PromptEvidence == "" {
			t.Error("a refusal must still explain itself in the evidence")
		}
	})

	t.Run("a pre-write refusal on a waitable cause stays pending", func(t *testing.T) {
		// #711: "beta" (paneID %2) already holds unsent text, so Send refuses
		// before writing. That is a cause settleNewSession's loop already waits
		// out, so deliverInitialPrompt must leave the prompt pending with the
		// machine-readable class rather than record a final refusal.
		betaRef := fleet.SessionRef{Machine: "testbox", ID: "beta"}
		f := twoSessions()
		d := newTestDriver(f)
		d.noteCreateRecord(betaRef.ID, "/work/beta", fleet.SessionSpec{Cwd: "/work/beta", Prompt: "hi"})

		resolved, wait := d.deliverInitialPrompt(context.Background(), testCaller, betaRef, "hi")
		if resolved {
			t.Error("deliverInitialPrompt reported the delivery resolved, want unresolved (still waiting)")
		}
		if wait.waitingOn != fleet.WaitingUnsentInput {
			t.Errorf("waitingOn = %q, want %q (the composer holds other text)", wait.waitingOn, fleet.WaitingUnsentInput)
		}

		rec, ok := d.createRecordFor(betaRef.ID, "/work/beta")
		if !ok {
			t.Fatal("create record vanished")
		}
		if rec.PromptOutcome != "" {
			t.Errorf("PromptOutcome = %q, want empty (pending, not a final refusal)", rec.PromptOutcome)
		}
		if rec.PromptWaitingOn != string(fleet.WaitingUnsentInput) {
			t.Errorf("PromptWaitingOn = %q, want %q", rec.PromptWaitingOn, fleet.WaitingUnsentInput)
		}
		if rec.PromptEvidence == "" {
			t.Error("a pending prompt must still explain itself in the evidence")
		}
	})

	t.Run("unknown then queued on the one retry", func(t *testing.T) {
		// #101: the retry's own submit must be genuinely confirmed now, not
		// reported blind — so the swallow that manufactures the strand must
		// be transient (swallowFirstSubmits: the first send's own press and the
		// one retry #585 gives it, both swallowed), matching #44's own measured
		// recovery ("receptive again seconds later, nothing changed but
		// time"), not a permanent swallow that would strand the retry too.
		f := twoSessions()
		f.captures["%1"] = idleFixtureFor("alpha")
		d := New("testbox", withExec(swallowFirstSubmits(f, 2)), withNonce(func() string { return testNonce }),
			withClock(func() time.Time { return time.Unix(1785760000, 0) }))
		const text = "the work it was created for, long enough to strand"
		seedRecord(d, text)

		d.deliverInitialPrompt(context.Background(), testCaller, ref, text)

		rec, ok := d.createRecordFor(ref.ID, cwd)
		if !ok || rec.PromptOutcome != string(fleet.OutcomeQueued) {
			t.Errorf("record = %+v (found=%v), want resolved queued (delivered on retry; this "+
				"substrate cannot confirm agent receipt on either attempt)", rec, ok)
		}
		if !strings.Contains(rec.PromptEvidence, "second attempt") {
			t.Errorf("evidence = %q, does not say this was the retry", rec.PromptEvidence)
		}
	})

	t.Run("unknown after the retry too (stranded)", func(t *testing.T) {
		f := twoSessions()
		f.captures["%1"] = idleFixtureFor("alpha")
		f.swallowSubmit = true
		exec := promptDeliveredThenInterrupted(f, "%1", "starting up\nloading configuration\n")
		d := New("testbox", withExec(exec), withNonce(func() string { return testNonce }),
			withClock(func() time.Time { return time.Unix(1785760000, 0) }))
		const text = "an instruction that must not vanish silently"
		seedRecord(d, text)

		d.deliverInitialPrompt(context.Background(), testCaller, ref, text)

		rec, ok := d.createRecordFor(ref.ID, cwd)
		if !ok || rec.PromptOutcome != string(fleet.OutcomeUnknown) {
			t.Errorf("record = %+v (found=%v), want resolved unknown (still stranded after the retry)", rec, ok)
		}
		if !strings.Contains(rec.PromptEvidence, "unsent") {
			t.Errorf("evidence = %q, does not say the text may be sitting there unsent", rec.PromptEvidence)
		}
		// #180 M1: and it says what the retry itself answered, rather than
		// asserting a cause the retry never established.
		if !strings.Contains(rec.PromptEvidence, "the retry answered refused") {
			t.Errorf("evidence = %q, does not carry the retry's own answer", rec.PromptEvidence)
		}
	})

	t.Run("a transport error on the first attempt", func(t *testing.T) {
		failing := func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "list-panes" {
				return nil, errors.New("boom: multiplexer unreachable")
			}
			return nil, nil
		}
		d := New("testbox", withExec(failing), withNonce(func() string { return testNonce }),
			withClock(func() time.Time { return time.Unix(1785760000, 0) }))
		seedRecord(d, "hello")

		d.deliverInitialPrompt(context.Background(), testCaller, ref, "hello")

		rec, ok := d.createRecordFor(ref.ID, cwd)
		if !ok || rec.PromptOutcome != string(fleet.OutcomeUnknown) {
			t.Errorf("record = %+v (found=%v), want resolved unknown (a transport failure is "+
				"not a refusal — nothing declined the delivery)", rec, ok)
		}
		if !strings.Contains(rec.PromptEvidence, "boom") {
			t.Errorf("evidence = %q, does not carry the underlying error", rec.PromptEvidence)
		}
	})

	// #125: there is no timer any more — settleNewSession tries as hard as
	// possible, bounded by the session's own lifetime. This exercises that
	// bound directly: the session never becomes ready AND is then confirmed
	// gone, which is the only way this exit is reached now.
	t.Run("the session is confirmed gone before it was ever ready", func(t *testing.T) {
		f := twoSessions()
		f.captures["%1"] = "  loading...\n" // no composer ever paints
		d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
			withClock(func() time.Time { return time.Unix(1785760000, 0) }))
		const text = "never delivered"
		seedRecord(d, text)

		done := make(chan struct{})
		go func() {
			defer close(done)
			d.settleNewSession(testCaller, ref, fleet.SessionSpec{Cwd: cwd, Prompt: text})
		}()
		// Give the loop at least one poll against the still-starting session
		// before pulling it out from under itself — proving this exit is
		// reached by absence, not by racing the very first check.
		time.Sleep(2 * promptPollInterval)
		f.dropSession(ref.ID)

		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("settleNewSession never returned")
		}

		rec, ok := d.createRecordFor(ref.ID, cwd)
		if !ok || rec.PromptOutcome != string(fleet.OutcomeUnknown) {
			t.Errorf("record = %+v (found=%v), want resolved unknown (session gone)", rec, ok)
		}
		if !strings.Contains(rec.PromptEvidence, "no longer exists") {
			t.Errorf("evidence = %q, does not explain the session is gone", rec.PromptEvidence)
		}
	})
}

// #711: the failing-first oracle. A startup dialog is drawn in the gap
// between settleNewSession's own readiness read and Send's read of the same
// screen. The first batched capture — the readiness read — sees an empty
// composer, so the loop believes the session is ready; every read after it
// sees a selection menu. Send refuses the prompt before writing anything, and
// the fix must leave it PENDING on that dialog, not record a refusal, then
// deliver it exactly once after the dialog is answered.
func TestSettleNewSessionWaitsThroughADialogDrawnAfterTheReadinessRead(t *testing.T) {
	const text = "the work this session was created for"

	f := twoSessions()
	f.captures["%1"] = idleFixtureFor("alpha") // the readiness read sees this

	var mu sync.Mutex
	var delivered []string
	var reads atomic.Int32
	var answered atomic.Bool

	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 3 && args[0] == "load-buffer" {
			if raw, err := os.ReadFile(args[3]); err == nil {
				mu.Lock()
				delivered = append(delivered, string(raw))
				mu.Unlock()
			}
		}
		out, err := f.exec(ctx, name, args...)
		// The batched enumeration is the only display-message carrying a
		// chained command line (len > 5; the single-pane queries are len == 5).
		// The FIRST one is settleNewSession's readiness read, so it is served
		// the empty composer above; from the read after it the pane shows the
		// dialog, until the test answers.
		if len(args) > 0 && args[0] == "display-message" && len(args) > 5 {
			if reads.Add(1) == 1 && !answered.Load() {
				f.setCapture("%1", fixtureMenu)
			}
		}
		return out, err
	}
	d := New("testbox", withExec(exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }))

	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	const cwd = "/work/alpha"
	spec := fleet.SessionSpec{Cwd: cwd, Prompt: text}
	d.noteCreateRecord(ref.ID, cwd, spec)

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.settleNewSession(testCaller, ref, spec)
	}()

	// While the dialog is up, the prompt must be recorded pending ON the
	// dialog — never refused, and never left without a machine-readable class.
	waitFor(t, "the prompt to be recorded pending on the dialog", func() bool {
		rec, ok := d.createRecordFor(ref.ID, cwd)
		return ok && rec.PromptOutcome == "" && rec.PromptWaitingOn == string(fleet.WaitingPrompt)
	})

	// A human answers the dialog; the session becomes ready and the loop
	// delivers the prompt it was holding.
	answered.Store(true)
	f.setCapture("%1", idleFixtureFor("alpha"))

	select {
	case <-done:
	case <-time.After(waitForTimeout):
		t.Fatal("settleNewSession never returned after the dialog was answered")
	}

	rec, ok := d.createRecordFor(ref.ID, cwd)
	if !ok {
		t.Fatal("create record vanished")
	}
	if rec.PromptOutcome == "" {
		t.Fatalf("the prompt never resolved after the dialog was answered (evidence %q)", rec.PromptEvidence)
	}
	if rec.PromptOutcome == string(fleet.OutcomeRefused) {
		t.Fatalf("the prompt resolved refused (%q); want it delivered once the dialog was answered", rec.PromptEvidence)
	}
	mu.Lock()
	n := len(delivered)
	mu.Unlock()
	if n != 1 {
		t.Errorf("the prompt was delivered %d time(s); want exactly once", n)
	}
}

// The resolved outcome on the create record must be the same value send()
// itself would have answered with — no separate vocabulary, no lossy
// mapping. A dead session is used because its refusal is final (#711): a
// waitable refusal is deliberately NOT resolved on the record, so it has no
// send()-answered counterpart to match yet.
func TestPromptDeliveryOutcomeMatchesSendReceipt(t *testing.T) {
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	f := twoSessions()
	f.sessions[0].dead = true // Send refuses: the process has exited
	d := newTestDriver(f)

	direct, err := d.Send(context.Background(), testCaller, ref, "hi", driver.SendOptions{Submit: true})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if direct.Outcome != fleet.OutcomeRefused {
		t.Fatalf("Send on a dead session = %q, want refused", direct.Outcome)
	}

	f2 := twoSessions()
	f2.sessions[0].dead = true
	d2 := newTestDriver(f2)
	d2.noteCreateRecord(ref.ID, "/work/alpha", fleet.SessionSpec{Cwd: "/work/alpha", Prompt: "hi"})
	d2.deliverInitialPrompt(context.Background(), testCaller, ref, "hi")
	rec, ok := d2.createRecordFor(ref.ID, "/work/alpha")
	if !ok {
		t.Fatal("create record vanished")
	}
	if rec.PromptOutcome != string(direct.Outcome) {
		t.Errorf("create-record outcome %q does not match what send() itself answers (%q) "+
			"for the identical delivery", rec.PromptOutcome, direct.Outcome)
	}
}

// promptDeliveryFor's own three states, exercised directly against a
// createRecord rather than through the driver — the mapping from stored
// record to fleet.PromptDelivery is itself worth pinning.
func TestPromptDeliveryFor(t *testing.T) {
	if got := promptDeliveryFor(createRecord{PromptCarried: false}); got != nil {
		t.Errorf("no prompt carried: got %+v, want nil", got)
	}
	pending := promptDeliveryFor(createRecord{PromptCarried: true})
	if pending == nil || pending.Outcome != nil || pending.Evidence == "" {
		t.Errorf("prompt carried, not yet resolved: got %+v, want pending with evidence", pending)
	}
	if pending.WaitingOn != "" {
		t.Errorf("muster #126: no PromptWaitingOn was ever written, want WaitingOn empty "+
			"(unclassified), got %q", pending.WaitingOn)
	}
	resolved := promptDeliveryFor(createRecord{
		PromptCarried: true, PromptOutcome: string(fleet.OutcomeSubmitted), PromptEvidence: "e",
	})
	if resolved == nil || resolved.Outcome == nil || *resolved.Outcome != fleet.OutcomeSubmitted || resolved.Evidence != "e" {
		t.Errorf("resolved delivery: got %+v, want submitted/e", resolved)
	}
	if resolved.WaitingOn != "" {
		t.Errorf("muster #126: a resolved delivery must not carry a class, got %q", resolved.WaitingOn)
	}

	// #126: PromptWaitingOn travels alongside PromptEvidence while pending.
	pendingClassified := promptDeliveryFor(createRecord{
		PromptCarried: true, PromptEvidence: "parked on a dialog",
		PromptWaitingOn: string(fleet.WaitingPrompt),
	})
	if pendingClassified == nil || pendingClassified.WaitingOn != fleet.WaitingPrompt {
		t.Errorf("pending, classified: got %+v, want WaitingOn = %q", pendingClassified, fleet.WaitingPrompt)
	}
}
