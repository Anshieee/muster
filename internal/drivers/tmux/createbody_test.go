package tmux

import (
	"context"
	"errors"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #758: a key belongs to the body it was first used with.

func bodyCaller(digest string) fleet.Request {
	req := testCaller
	req.BodyDigest = digest
	return req
}

func assertKeyReused(t *testing.T, err error) {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("answer = %v, want the 409 for a key used with another body", err)
	}
	if fe.Kind != fleet.ErrorConflict || fe.Reason != fleet.ReasonIdempotencyKeyReused ||
		fe.Kind.DefaultHTTPStatus() != 409 || fe.Retryable || !fe.AskedNothing {
		t.Errorf("answer = %+v, want a 409 %q that asked for nothing", fe, fleet.ReasonIdempotencyKeyReused)
	}
}

func gammaSession() fakeSession {
	return fakeSession{name: "gamma", paneID: "%gamma", cwd: "/work/new", pid: 900, created: 1785760000, title: "2_1_220"}
}

func TestASecondBodyUnderAKeyIsRefused(t *testing.T) {
	dir := t.TempDir()
	f := twoSessions()
	d := stateDriver(t, f, dir)
	spec := fleet.SessionSpec{Cwd: "/work/new", Name: "gamma"}
	if _, err := d.Create(context.Background(), bodyCaller("one"), "key-1", spec); err != nil {
		t.Fatal(err)
	}
	f.addSession(gammaSession(), idleFixtureFor("gamma"))
	started := countCalls(f, "new-session")

	// The same process, then the next one over the same state directory.
	for _, d := range []*Driver{d, stateDriver(t, f, dir)} {
		_, err := d.Create(context.Background(), bodyCaller("two"), "key-1",
			fleet.SessionSpec{Cwd: "/work/other", Name: "delta", Prompt: "something else"})
		assertKeyReused(t, err)
		again, err := d.Create(context.Background(), bodyCaller("one"), "key-1", spec)
		if err != nil || again.ID != "gamma" || !again.Replayed {
			t.Errorf("an exact repeat = %q replayed=%v, %v; want the first session", again.ID, again.Replayed, err)
		}
	}
	if got := countCalls(f, "new-session"); got != started {
		t.Errorf("the key started %d more sessions", got-started)
	}
}

func TestASecondBodyWaitingOnAKeyIsRefused(t *testing.T) {
	e := newCleanupEnv(t)
	inside, release := make(chan struct{}), make(chan struct{})
	started := startingMux(e, func(n int) error {
		if n == 1 {
			close(inside)
			<-release
		}
		return nil
	})
	first := make(chan error, 1)
	go func() {
		_, err := e.d.Create(context.Background(), bodyCaller("one"), "one-key", e.spec("gamma"))
		first <- err
	}()
	<-inside
	time.AfterFunc(200*time.Millisecond, func() { close(release) })
	_, err := e.d.Create(context.Background(), bodyCaller("two"), "one-key", e.spec("delta"))
	if ferr := <-first; ferr != nil {
		t.Fatalf("first create: %v", ferr)
	}
	assertKeyReused(t, err)
	if got := started(); len(got) != 1 {
		t.Errorf("one key started %v", got)
	}
}

// A key whose start gave no answer is kept, and so is its body: another body is
// neither started nor answered with what the first one may have started.
func TestASecondBodyUnderAnUnsettledKeyIsRefused(t *testing.T) {
	e := newCleanupEnv(t)
	calls := 0
	startingMux(e, func(int) error {
		calls++
		return errors.New("server exited unexpectedly")
	})
	_, err := e.d.Create(context.Background(), bodyCaller("one"), "lost", e.spec("gamma"))
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Reason != fleet.ReasonCreateOutcomeUnknown {
		t.Fatalf("setup: the first create = %v, want an unknown outcome", err)
	}
	_, err = e.d.Create(context.Background(), bodyCaller("two"), "lost", e.spec("delta"))
	assertKeyReused(t, err)
	if calls != 1 {
		t.Errorf("new-session was asked %d times, want the first call's alone", calls)
	}
}

// Another body is refused as that, also once the first body's session is gone:
// the ended-session answer is for the same body.
func TestASecondBodyAfterTheSessionEndedIsRefusedAsAnotherBody(t *testing.T) {
	d := stateDriver(t, twoSessions(), t.TempDir())
	spec := fleet.SessionSpec{Cwd: "/work/new", Name: "gamma"}
	if _, err := d.Create(context.Background(), bodyCaller("one"), "key-1", spec); err != nil {
		t.Fatal(err)
	}
	_, err := d.Create(context.Background(), bodyCaller("two"), "key-1", spec)
	assertKeyReused(t, err)
}

// A record from before digests were stored holds none, and answers as it did.
func TestAKeyRecordedWithoutABodyStillAnswers(t *testing.T) {
	t.Run("completed", func(t *testing.T) {
		dir := t.TempDir()
		f := twoSessions()
		first := stateDriver(t, f, dir)
		spec := fleet.SessionSpec{Cwd: "/work/new", Name: "gamma"}
		// A create with no digest writes the record an older build wrote.
		if _, err := first.Create(context.Background(), testCaller, "key-1", spec); err != nil {
			t.Fatal(err)
		}
		f.addSession(gammaSession(), idleFixtureFor("gamma"))
		again, err := stateDriver(t, f, dir).Create(context.Background(), bodyCaller("one"), "key-1", spec)
		if err != nil || again.ID != "gamma" || !again.Replayed {
			t.Errorf("repeat = %q replayed=%v, %v; want the recorded session", again.ID, again.Replayed, err)
		}
	})
	t.Run("pending", func(t *testing.T) {
		dir := t.TempDir()
		f := twoSessions()
		d := stateDriver(t, f, dir)
		if err := d.idem.reserve("key-c", "alpha💬", "/work/alpha"); err != nil {
			t.Fatal(err)
		}
		again, err := d.Create(context.Background(), bodyCaller("one"), "key-c",
			fleet.SessionSpec{Cwd: "/work/alpha", Name: "alpha💬"})
		if err != nil || again.ID != "alpha💬" {
			t.Errorf("repeat = %q, %v; want the session the old create started", again.ID, err)
		}
	})
}
