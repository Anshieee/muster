package opencode

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// ledgerCaller is a caller with a stable principal, so repeated sends in these
// tests really are "the same sender" as the ledger keys them.
var ledgerCaller = fleet.Caller{Principal: "caller-1"}

// countGets is how many GET /session/{id} reads the fake has seen — one per read
// that reached the runtime, held or not.
func countGets(f *fakeServer, id string) int {
	n := 0
	for _, r := range f.requestsSnapshot() {
		if r.method == "GET" && r.path == "/session/"+id {
			n++
		}
	}
	return n
}

// muster #670, Done-when (1): a runtime that reads a message and answers only
// after the caller gave up must not be sent the same words three times. The three
// callers each give up only AFTER the request was on the wire (a 504 that invites
// a retry is the defect); each is answered `unknown`, and the runtime receives
// exactly one prompt — one turn.
func TestSend_ThreeAttemptsTheRuntimeWasHandedMakeOneTurn(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{}) // the runtime reads the prompt and goes silent
	d := newTestDriver(t, f)
	d.sendBound = 2 * time.Second
	ref := createOne(t, d, "/work/x", "k-670-1")

	for i := 1; i <= 3; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		type res struct {
			rec fleet.DeliveryReceipt
			err error
		}
		done := make(chan res, 1)
		go func() {
			rec, err := d.Send(ctx, fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID},
				"the same words", driver.SendOptions{Submit: true})
			done <- res{rec, err}
		}()
		// Give up only once the request is provably on the wire.
		waitFor(t, "the prompt to reach the runtime", func() bool { return len(f.promptsFor(ref.ID)) >= 1 })
		cancel()
		r := <-done
		if r.err != nil {
			t.Fatalf("attempt %d: err = %v, want an answer, not a retry-inviting failure", i, r.err)
		}
		if r.rec.Outcome != fleet.OutcomeUnknown {
			t.Errorf("attempt %d: Outcome = %q, want %q — the message was handed over and may still run",
				i, r.rec.Outcome, fleet.OutcomeUnknown)
		}
	}

	// The one post the runtime did receive now settles.
	close(f.promptHold)
	if got := len(f.promptsFor(ref.ID)); got != 1 {
		t.Fatalf("the runtime received %d prompts, want exactly 1: a repeat must join the first send, not add a turn", got)
	}
}

// muster #670, Done-when (2): a runtime that cannot be connected to at all is
// still the unchanged, retryable unreachable — nothing was sent, so the caller's
// remedy really is to try again. It is never `unknown` (nothing was handed over)
// and never `not_found`.
func TestSend_ARuntimeThatCannotBeConnectedToIsStillRetryableUnreachable(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-670-2")
	f.srv.Close() // nothing is listening: the request cannot be written

	_, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
		fleet.SessionRef{ID: ref.ID}, "hello", driver.SendOptions{Submit: true})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("err = %+v, want unreachable and retryable — nothing was written", fe)
	}
	if fe.Reason != fleet.ReasonRuntimeSilent {
		t.Errorf("Reason = %q, want %q — the machine is up and the runtime behind the session is not taking the request",
			fe.Reason, fleet.ReasonRuntimeSilent)
	}
	if errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("err = %v, want unreachable, not not_found", err)
	}
	if got := len(f.promptsFor(ref.ID)); got != 0 {
		t.Fatalf("the runtime received %d prompts, want 0: nothing was sent", got)
	}
}

// muster #673, Done-when (1): a record read of a session whose runtime accepts
// requests and never answers ends within its own deadline, with the RUNTIME named
// as the silent part — not the machine. The machine answered for other sessions,
// and the reason says so.
func TestRecord_ASilentRuntimeIsNamedAsTheSilentPart(t *testing.T) {
	f := newFakeServer(t)
	f.getHoldOnce = make(chan struct{}) // never closed: the runtime reads and never answers
	d, err := newDriverWithOptions(t, f, WithDeadline(200))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-673-1")

	_, rerr := d.Record(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
	var fe *fleet.Error
	if !errors.As(rerr, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", rerr, rerr)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("err = %+v, want unreachable and retryable", fe)
	}
	if fe.Reason != fleet.ReasonRuntimeSilent {
		t.Errorf("Reason = %q, want %q — the runtime behind the session is the silent part, not the machine",
			fe.Reason, fleet.ReasonRuntimeSilent)
	}
	if fe.Machine != "test-machine" {
		t.Errorf("Machine = %q, want the driver's machine", fe.Machine)
	}
	if !strings.Contains(fe.Message, "opencode server") {
		t.Errorf("Message = %q, want it to name the runtime that gave no answer", fe.Message)
	}
}

// muster #673, Done-when (2): a record read of a session that is CLOSED while the
// read waits on a silent runtime answers not_found — the session is gone, not the
// runtime's machine unreachable. Without the close-race handling this read would
// answer unreachable (and the service's resolution probe would 400 about
// `?runtime=`, both wrong).
func TestRecord_AReadOfASessionClosedWhileItWaitedAnswersNotFound(t *testing.T) {
	f := newFakeServer(t)
	f.getHoldOnce = make(chan struct{}) // the read stalls here until released
	d, err := newDriverWithOptions(t, f, WithDeadline(5000))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ref := createOne(t, d, "/work/x", "k-673-2")

	type res struct {
		page fleet.RecordPage
		err  error
	}
	done := make(chan res, 1)
	go func() {
		p, rerr := d.Record(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
		done <- res{p, rerr}
	}()
	waitFor(t, "the read to reach the runtime", func() bool { return countGets(f, ref.ID) >= 1 })

	if _, cerr := d.Close(context.Background(), fleet.RequestFrom(ledgerCaller), ref); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}
	// Let the stalled read finish: it now reads a session this driver no longer holds.
	close(f.getHoldOnce)

	r := <-done
	if !errors.Is(r.err, fleet.ErrNoSuchSession) {
		t.Fatalf("a read of a session closed while it waited: err = %v, want ErrNoSuchSession", r.err)
	}
}

// muster #673, Done-when (3): a runtime that really does not answer — nothing
// listening — is still the plain retryable unreachable the caller had before, not
// not_found and not a silent-runtime answer about a session that is fine.
func TestRecord_ARuntimeThatDoesNotAnswerIsStillRetryableUnreachable(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-673-3")
	f.srv.Close()

	_, err := d.Record(context.Background(), fleet.RequestFrom(ledgerCaller), ref, fleet.RecordQuery{})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("err = %+v, want unreachable and retryable", fe)
	}
	if errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("err = %v, want unreachable, not not_found", err)
	}
}

// muster #670 rework (2): a runtime that ANSWERED a refusal (here a 400) is the
// runtime's own answer, carrying its words — never the "nothing was sent, retry"
// row, which is for a post that never reached the wire. Before the reorder the
// mayHaveSent check ran first and swallowed the refusal.
func TestSend_ARefusalFromTheRuntimeIsNotReportedAsNothingSent(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-670-refuse")
	f.promptStatus = 400

	_, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
		fleet.SessionRef{ID: ref.ID}, "hello", driver.SendOptions{Submit: true})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorInvalid {
		t.Fatalf("a 400 refusal: err = %+v, want the runtime's own refusal, not an unreachable", fe)
	}
	if strings.Contains(fe.Message, "nothing was sent") {
		t.Fatalf("a 400 refusal must not be reported as nothing-was-sent: %q", fe.Message)
	}
	if got := len(f.promptsFor(ref.ID)); got != 1 {
		t.Fatalf("the runtime received %d prompts, want 1: the request DID reach it", got)
	}
}

// muster #670 rework (2): a 404 the runtime answered is not_found, not a retry,
// however the POST looked. Judged before the nothing-sent row.
func TestSend_A404FromTheRuntimeAnswersNotFoundNotRetry(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-670-404")
	f.promptStatus = 404

	_, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
		fleet.SessionRef{ID: ref.ID}, "hello", driver.SendOptions{Submit: true})
	if !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("a 404 from the runtime: err = %v, want ErrNoSuchSession", err)
	}
}

// muster #670 rework (1): a settled entry (here an accepted send nobody waited
// for) must be dropped when the session is forgotten. Before the fix, forget
// skipped every settled entry, so a repeat of the same text about a session that
// is gone was still answered from the stale entry instead of not_found.
func TestSend_ASessionForgottenAfterASendIsNotAnsweredFromTheStaleEntry(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newTestDriver(t, f)
	d.sendBound = 2 * time.Second
	ref := createOne(t, d, "/work/x", "k-670-forget")

	ctx, cancel := context.WithCancel(context.Background())
	type res struct {
		rec fleet.DeliveryReceipt
		err error
	}
	done := make(chan res, 1)
	go func() {
		rec, err := d.Send(ctx, fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID},
			"the same words", driver.SendOptions{Submit: true})
		done <- res{rec, err}
	}()
	waitFor(t, "the prompt to reach the runtime", func() bool { return len(f.promptsFor(ref.ID)) >= 1 })
	cancel()
	if r := <-done; r.rec.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("the first send: Outcome = %q (%v), want unknown", r.rec.Outcome, r.err)
	}

	// The runtime now answers 204 with nobody waiting: the entry settles and is
	// KEPT, so a repeat would be answered from it — until the session is forgotten.
	close(f.promptHold)
	waitFor(t, "the accepted send to settle", func() bool {
		d.sends.mu.Lock()
		defer d.sends.mu.Unlock()
		for _, e := range d.sends.ents {
			if e.id == ref.ID && e.settled {
				return true
			}
		}
		return false
	})

	d.forgetSeen(ref.ID)

	rec, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
		fleet.SessionRef{ID: ref.ID}, "the same words", driver.SendOptions{Submit: true})
	if !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("a repeat after the session was forgotten: err = %v, rec = %+v, want ErrNoSuchSession (the stale entry must be gone)", err, rec)
	}
	if got := len(f.promptsFor(ref.ID)); got != 1 {
		t.Fatalf("the runtime received %d prompts, want 1: a forgotten id must not post again", got)
	}
}

// muster #670 rework (3): once the ledger is shut down a send is refused
// outright — nothing was sent, plain retryable, no new post. This is the guard
// that keeps a send arriving mid-shutdown from outliving the sweep.
func TestSend_AfterShutdownASendIsRefusedWithoutPosting(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-670-shut")
	d.sends.shutdown()

	_, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller),
		fleet.SessionRef{ID: ref.ID}, "hello", driver.SendOptions{Submit: true})
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("after shutdown: err = %+v, want a plain retryable unreachable", fe)
	}
	if fe.Reason != "" {
		t.Errorf("Reason = %q, want empty: the service is stopping, not the runtime silent", fe.Reason)
	}
	if got := len(f.promptsFor(ref.ID)); got != 0 {
		t.Fatalf("the runtime received %d prompts, want 0: a send after shutdown must not post", got)
	}
}

// muster #673 rework (4): a read that meets a driver that has been shut down is
// a plain retryable unreachable — the session is still there after a restart —
// even when the emptied record made the read answer ErrNoSuchSession. Before the
// reorder, goneSince returned ErrNoSuchSession first, so a read after shutdown
// wrongly claimed the session was gone.
func TestRecord_AShutDownDriverAnswersRetryableUnreachableNotNotFound(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	if err := d.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	err := d.goneSince("ses_gone", fleet.ErrNoSuchSession)
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v (%T), want a *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("after shutdown: err = %+v, want a plain retryable unreachable", fe)
	}
	if errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("err = %v, want unreachable, not not_found: the session is still there after a restart", err)
	}

	// The same ErrNoSuchSession for an id this driver never saw, with no shutdown,
	// is still not_found: the ordinary gone case (#673 Done-when (2)).
	d2 := newTestDriver(t, f)
	if err := d2.goneSince("ses_never", fleet.ErrNoSuchSession); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("an id this driver never saw: err = %v, want ErrNoSuchSession", err)
	}
}

// muster #670 rework (5): the "nothing was sent" answer names the RUNTIME as the
// silent part (retryable, but about the runtime, not the machine), and drops the
// reason only when the caller hung up — because that says nothing about the
// runtime. The underlying cause is kept in the message.
func TestNothingSentError_NamesTheRuntimeSilentUnlessTheCallerHungUp(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)

	waited, cancelWaited := context.WithTimeout(context.Background(), time.Hour)
	defer cancelWaited()
	fe := d.nothingSentError(waited, "ses_x", errors.New("connection refused"))
	if fe.Kind != fleet.ErrorUnreachable || !fe.Retryable {
		t.Fatalf("err = %+v, want unreachable and retryable", fe)
	}
	if fe.Reason != fleet.ReasonRuntimeSilent {
		t.Errorf("Reason = %q, want %q — the runtime behind the session did not take the request",
			fe.Reason, fleet.ReasonRuntimeSilent)
	}
	if !strings.Contains(fe.Message, "connection refused") {
		t.Errorf("Message = %q, want the underlying cause kept", fe.Message)
	}

	hung, cancelHung := context.WithCancel(context.Background())
	cancelHung()
	if fe2 := d.nothingSentError(hung, "ses_x", nil); fe2.Reason != "" {
		t.Errorf("Reason = %q, want empty — the caller hung up, which says nothing about the runtime", fe2.Reason)
	}
}

// muster #738: two proven people who send the same words are two messages, even
// while the first post is unanswered and no person line is printed.
func TestSend_TwoPeopleUnansweredPostTwice(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newTestDriver(t, f)
	d.sendBound = 2 * time.Second
	ref := createOne(t, d, "/work/x", "k-738-1")

	var wg sync.WaitGroup
	for i, person := range []string{"boss", "other"} {
		ctx, cancel := context.WithCancel(context.Background())
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = d.Send(ctx, fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID},
				"the same words", driver.SendOptions{Submit: true, PersonID: person})
		}()
		if i == 0 {
			waitFor(t, "the first prompt", func() bool { return len(f.promptsFor(ref.ID)) == 1 })
			cancel()
			continue
		}
		defer cancel()
	}
	close(f.promptHold)
	wg.Wait()
	if got := len(f.promptsFor(ref.ID)); got != 2 {
		t.Fatalf("the runtime received %d prompts, want both people's", got)
	}
}
