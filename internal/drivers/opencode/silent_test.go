package opencode

import (
	"context"
	"errors"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// These are the wider #673 oracle cases from the plan (its R- and C-series),
// beyond the Done-when trio in sendledger_test.go. They pin the rule that a
// read of a session whose own runtime does not answer is named as the RUNTIME
// being silent — never the machine — and the guards that keep a 5xx, a caller
// who hung up, and a session that was closed told apart from it.

// assertRuntimeSilent checks the answer a read of a silent session's runtime
// gets: unreachable, retryable, and naming the runtime behind the session.
func assertRuntimeSilent(t *testing.T, what string, err error) {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("%s: err = %v (%T), want a *fleet.Error", what, err, err)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("%s: err = %+v, want unreachable and retryable", what, fe)
	}
	if fe.Reason != fleet.ReasonRuntimeSilent {
		t.Fatalf("%s: Reason = %q, want %q — the runtime behind the session is the silent part",
			what, fe.Reason, fleet.ReasonRuntimeSilent)
	}
	if fe.Machine != "test-machine" {
		t.Errorf("%s: Machine = %q, want the driver's machine", what, fe.Machine)
	}
}

// muster #673, plan R2: the session read answers, but the message list never
// does — the read ends within its deadline naming the runtime as the silent part.
func TestSilent_SessionAnswersButTheMessageListNeverDoes(t *testing.T) {
	f := newFakeServer(t)
	f.messagesHold = make(chan struct{}) // never closed: the list never answers
	t.Cleanup(func() { close(f.messagesHold) })
	d, err := newDriverWithOptions(t, f, WithDeadline(200))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-673-r2")

	_, rerr := d.Record(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
	assertRuntimeSilent(t, "Record of a session whose message list is silent", rerr)
}

// muster #673, plan R4: the runtime answers the message list with headers and a
// stalled body. That is the same silence — ended within the deadline, named as
// the runtime, never a bare wrapped decode error.
func TestSilent_AStalledMessageBodyIsTheRuntimeGoingSilent(t *testing.T) {
	f := newFakeServer(t)
	f.messagesStall = make(chan struct{}) // headers first, then the body never comes
	t.Cleanup(func() { close(f.messagesStall) })
	d, err := newDriverWithOptions(t, f, WithDeadline(200))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-673-r4")

	_, rerr := d.Record(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
	assertRuntimeSilent(t, "Record of a session whose message body stalls", rerr)
}

// muster #673, plan R5 (guard): a runtime that ANSWERED a 5xx is the unchanged
// retryable unreachable, with NO reason — the runtime answered, badly; it was not
// silent, and no session's runtime is named.
func TestSilent_A5xxIsUnreachableWithNoReason(t *testing.T) {
	f := newFakeServer(t)
	d, err := newDriverWithOptions(t, f, WithDeadline(200))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-673-r5")
	f.failAll = true // the session exists; now every request answers 500

	_, rerr := d.Record(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
	var fe *fleet.Error
	if !errors.As(rerr, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", rerr, rerr)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("err = %+v, want unreachable and retryable", fe)
	}
	if fe.Reason != "" {
		t.Errorf("Reason = %q, want empty: the runtime answered with a failure, it was not silent", fe.Reason)
	}
}

// muster #673, plan R6 (guard): a caller who hangs up learned nothing about the
// runtime, so the read is the old bare unreachable — no reason naming a runtime
// the caller never waited for.
func TestSilent_ACallerWhoHungUpGetsNoReason(t *testing.T) {
	f := newFakeServer(t)
	f.getHoldOnce = make(chan struct{}) // the read stalls until the caller gives up
	d, err := newDriverWithOptions(t, f, WithDeadline(5000))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-673-r6")

	ctx, cancel := context.WithCancel(context.Background())
	type res struct {
		page fleet.RecordPage
		err  error
	}
	done := make(chan res, 1)
	go func() {
		p, rerr := d.Record(ctx, fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
		done <- res{p, rerr}
	}()
	waitFor(t, "the read to reach the runtime", func() bool { return countGets(f, ref.ID) >= 1 })
	cancel()

	r := <-done
	var fe *fleet.Error
	if !errors.As(r.err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", r.err, r.err)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("err = %+v, want unreachable and retryable", fe)
	}
	if fe.Reason != "" {
		t.Errorf("Reason = %q, want empty: the caller hung up, which says nothing about the runtime", fe.Reason)
	}
}

// muster #673, plan R7: every reader of a session whose runtime is silent names
// that runtime — the turn list, a media read, and the state read.
func TestSilent_EveryReaderNamesTheSilentRuntime(t *testing.T) {
	f := newFakeServer(t)
	f.messagesHold = make(chan struct{})
	t.Cleanup(func() { close(f.messagesHold) })
	f.statusDown = true
	d, err := newDriverWithOptions(t, f, WithDeadline(200))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-673-r7")

	if _, rerr := d.Turns(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.TurnsQuery{}); rerr != nil {
		assertRuntimeSilent(t, "Turns of a session whose message list is silent", rerr)
	} else {
		t.Error("Turns answered without the runtime's message list")
	}

	_, serr := d.State(context.Background(), fleet.RequestFrom(ledgerCaller), ref)
	assertRuntimeSilent(t, "State of a session whose status read is silent", serr)
}

// muster #673, plan C2: a State read of a session whose runtime no longer has it
// answers the session is DEAD — the session is gone, so the read is never
// unreachable and never names a silent runtime. (A read of an id the driver
// never held is ErrNoSuchSession; this is the read that had already seen it.)
func TestSilent_AStateReadOfASessionRemovedWhileItWaitedAnswersDead(t *testing.T) {
	f := newFakeServer(t)
	f.getHoldOnce = make(chan struct{}) // the confirming read stalls here
	d, err := newDriverWithOptions(t, f, WithDeadline(5000))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-673-c2")

	type res struct {
		st  fleet.SessionState
		err error
	}
	done := make(chan res, 1)
	go func() {
		st, serr := d.State(context.Background(), fleet.RequestFrom(ledgerCaller), ref)
		done <- res{st, serr}
	}()
	waitFor(t, "the state read to reach the runtime", func() bool { return countGets(f, ref.ID) >= 1 })

	if _, cerr := d.Close(context.Background(), fleet.RequestFrom(ledgerCaller), ref); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}
	close(f.getHoldOnce)

	r := <-done
	if r.err != nil {
		t.Fatalf("a state read of a session removed while it waited: err = %v, want an inferred state, not an error", r.err)
	}
	if r.st.Status != fleet.StatusDead {
		t.Fatalf("Status = %q, want %q: the session is gone, not a silent runtime",
			r.st.Status, fleet.StatusDead)
	}
}

// muster #673, plan C3b: a record read after the driver has been shut down is
// NOT not_found — the session outlives a restart — even though shutdown emptied
// the record that would have named it.
func TestSilent_ARecordReadAfterShutdownIsNotNotFound(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-673-c3b")
	if err := d.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	_, rerr := d.Record(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
	if errors.Is(rerr, fleet.ErrNoSuchSession) {
		t.Fatalf("a read after shutdown: err = %v, want an unreachable, not not_found", rerr)
	}
	var fe *fleet.Error
	if !errors.As(rerr, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("a read after shutdown: err = %v, want a plain retryable unreachable", rerr)
	}
}
