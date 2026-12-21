package tmux

import (
	"context"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/driver"
)

// session.record from a file-change watch (muster #650). The oracles here are the
// issue's own: an append reaches a subscriber inside 250 ms with no listing pass
// in between, an idle subscription adds no watches, and a record whose watch
// could not be opened is still emitted from the pass.

// watched reports whether this build actually has a file-change backend, so a
// test that needs the OS notification can skip where there is none instead of
// failing a platform the feature does not claim to cover.
func watched(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("no file-change backend on " + runtime.GOOS)
	}
}

// fakeWatchBackend is a watchBackend a test drives by hand, so the stream's
// watch bookkeeping can be asserted without the OS.
type fakeWatchBackend struct {
	mu     sync.Mutex
	added  []string
	closed bool
	stop   chan struct{}
	wakeC  chan struct{}
}

func newFakeWatchBackend() *fakeWatchBackend {
	return &fakeWatchBackend{stop: make(chan struct{}), wakeC: make(chan struct{}, 1)}
}

func (b *fakeWatchBackend) add(path string) error {
	b.mu.Lock()
	b.added = append(b.added, path)
	b.mu.Unlock()
	return nil
}

func (b *fakeWatchBackend) remove(path string) {}

func (b *fakeWatchBackend) wait() ([]string, error) {
	select {
	case <-b.stop:
		return nil, nil
	case <-b.wakeC:
		return nil, nil
	}
}

func (b *fakeWatchBackend) wake() {
	select {
	case b.wakeC <- struct{}{}:
	default:
	}
}

func (b *fakeWatchBackend) close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		close(b.stop)
	}
	return nil
}

func (b *fakeWatchBackend) addedPaths() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.added))
	copy(out, b.added)
	return out
}

// The first oracle: an append to a watched record is one session.record inside
// 250 ms, and the listing pass did not run to produce it.
func TestSubscribeEmitsRecordEventFromTheWatchWithoutAListingPass(t *testing.T) {
	watched(t)
	rig := newRecordEventRig(t)
	s := rig.subscribe()

	before := len(rig.mux.callsSnapshot())
	appendRecord(t, rig.path, user(t, 1, "a question from the watch", nil))

	p, ok := rig.nextRecordEvent(s, 250*time.Millisecond)
	if !ok {
		t.Fatal("no session.record within 250 ms of an append to a watched record")
	}
	if p.Ref.ID != "alpha💬" || p.Cursor == "" {
		t.Fatalf("payload = %+v, want alpha💬 and a cursor", p)
	}
	if after := len(rig.mux.callsSnapshot()); after != before {
		t.Fatalf("a listing pass ran between the append and the event (%d -> %d execs); "+
			"the watch must emit on its own", before, after)
	}
}

// The rework's first oracle: the watch is served DURING the pacing wait, so a
// record that changes while the engine is holding off the next listing still
// reaches a subscriber inside 250 ms. The gap is stretched to 30 s so the engine
// is provably inside that wait, not merely between passes.
func TestSubscribeServesTheWatchDuringThePacingWait(t *testing.T) {
	watched(t)
	rig := newRecordEventRig(t)
	rig.d.relistGap = func(cost time.Duration) time.Duration { return 30 * time.Second }
	s := rig.subscribe()

	// The first pass runs, and its cost sets a 30 s gap before the next one.
	base := listPanesCalls(rig.mux)
	fire(rig.r.contentFor("alpha💬"), "output")
	waitListings(t, rig.mux, base+1)

	// A second change puts the engine into the wait before the next listing,
	// where it must still be serving the watch.
	fire(rig.r.contentFor("alpha💬"), "output")
	time.Sleep(50 * time.Millisecond)

	appendRecord(t, rig.path, user(t, 1, "a question during the pacing gap", nil))

	p, ok := rig.nextRecordEvent(s, 250*time.Millisecond)
	if !ok {
		t.Fatal("no session.record within 250 ms of an append made while the engine paced the next listing")
	}
	if p.Ref.ID != "alpha💬" || p.Cursor == "" {
		t.Fatalf("payload = %+v, want alpha💬 and a cursor", p)
	}
}

// The rework's second oracle: the watch is served while the listing itself is in
// flight. The fake holds the listing open, so the engine's goroutine is provably
// inside List when the record changes.
func TestSubscribeServesTheWatchWhileAListingIsInFlight(t *testing.T) {
	watched(t)
	rig := newRecordEventRig(t)
	s := rig.subscribe()

	entered, release := rig.mux.holdListings()
	t.Cleanup(release)

	fire(rig.r.contentFor("alpha💬"), "output")
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the listing never reached the gate")
	}

	appendRecord(t, rig.path, user(t, 1, "a question while the listing is in flight", nil))

	p, ok := rig.nextRecordEvent(s, 250*time.Millisecond)
	if !ok {
		t.Fatal("no session.record within 250 ms of an append made while a listing was in flight")
	}
	if p.Ref.ID != "alpha💬" || p.Cursor == "" {
		t.Fatalf("payload = %+v, want alpha💬 and a cursor", p)
	}
}

// waitListings blocks until the fake has seen want list-panes -a calls, so a
// test can act on the engine's state once a pass has actually listed.
func waitListings(t *testing.T, f *fakeMux, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if listPanesCalls(f) >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("waited for %d listings, saw %d", want, listPanesCalls(f))
}

// A burst of writes is one event, and a later write is the next one: the window
// is per session, not per subscription and not per write.
func TestSubscribeCoalescesRecordGrowthIntoOneEventPerWindow(t *testing.T) {
	watched(t)
	rig := newRecordEventRig(t)
	s := rig.subscribe()

	// One open/write/close, as the runtime appends a turn: the events it makes
	// are microseconds apart, so the window is what makes this one event.
	appendRecord(t, rig.path,
		user(t, 1, "first", nil),
		assistant(t, 2, textBlock("answer")))

	if _, ok := rig.nextRecordEvent(s, 250*time.Millisecond); !ok {
		t.Fatal("no session.record after a burst of appends")
	}
	if extra, again := rig.nextRecordEvent(s, 400*time.Millisecond); again {
		t.Fatalf("a burst inside one window produced a second event: %+v", extra)
	}

	appendRecord(t, rig.path, user(t, 3, "another", nil))
	if _, ok := rig.nextRecordEvent(s, 250*time.Millisecond); !ok {
		t.Fatal("a later append produced no event: one per window, not one per subscription")
	}
}

// The second oracle: a subscription that matches nothing adds no watch. The
// positive control is beside it — a matching session does add one — so a zero
// here is the filter, not a feature that never ran.
func TestSubscribeAddsNoWatchWhenNoRecordMatches(t *testing.T) {
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", recordEventConv, "alpha💬", sessionStart.Add(4*time.Second))

	match := newFakeWatchBackend()
	matched := New("testbox",
		withExec(twoSessions().exec),
		withCtlDialer((&ctlRegistry{}).dial),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(root),
		withWatchBackend(func() (watchBackend, error) { return match, nil }),
	)
	ms, err := matched.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{Sessions: []string{"alpha💬"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ms.Close() })
	if got := match.addedPaths(); len(got) == 0 {
		t.Fatal("a matching session added no watch: the positive control proved nothing")
	}

	noMatch := newFakeWatchBackend()
	unmatched := New("testbox",
		withExec(twoSessions().exec),
		withCtlDialer((&ctlRegistry{}).dial),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(root),
		withWatchBackend(func() (watchBackend, error) { return noMatch, nil }),
	)
	us, err := unmatched.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{Sessions: []string{"nobody"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = us.Close() })

	if got := noMatch.addedPaths(); len(got) != 0 {
		t.Fatalf("a subscription matching no session added watches: %v", got)
	}
	if paths := us.(*eventStream).watchPaths; len(paths) != 0 {
		t.Fatalf("a subscription matching no session recorded watches: %v", paths)
	}
}

// The third oracle: a watch that cannot be opened does not lose the event. The
// pass still emits for the record, and the failing mechanism is not retried.
func TestSubscribeFallsBackToThePassWhenTheWatchCannotOpen(t *testing.T) {
	rig := newRecordEventRig(t)
	var mu sync.Mutex
	calls := 0
	d := New("testbox",
		withExec(rig.mux.exec),
		withCtlDialer(rig.r.dial),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(rig.root),
		withWatchBackend(func() (watchBackend, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return nil, errWatchUnsupported
		}),
	)
	s, err := d.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{Sessions: []string{"alpha💬"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if !s.(*eventStream).watchFailed {
		t.Fatal("a backend that reported the watch unsupported did not stop the retries")
	}

	appendRecord(t, rig.path, user(t, 1, "a question with no watch", nil))
	fire(rig.r.contentFor("alpha💬"), "output") // wake the pass, the fallback

	p, ok := rig.nextRecordEvent(s, 3*time.Second)
	if !ok {
		t.Fatal("a record whose watch failed produced no event from the pass")
	}
	if p.Ref.ID != "alpha💬" || p.Cursor == "" {
		t.Fatalf("payload = %+v, want alpha💬 and a cursor", p)
	}

	mu.Lock()
	got := calls
	mu.Unlock()
	if got != 1 {
		t.Fatalf("the watch backend was built %d times; a failed backend must be tried once", got)
	}
}

// The backend itself, against the real OS notification: a change to a watched
// file is reported, and after remove it is not.
func TestRecordWatcherReportsAddedAndRemovedPaths(t *testing.T) {
	watched(t)
	path := writeTempRecord(t)
	w := newRecordWatcher(nil)
	t.Cleanup(func() { _ = w.close() })

	if err := w.add(path); err != nil {
		t.Fatalf("add: %v", err)
	}
	appendRecord(t, path, user(t, 1, "a watched append", nil))
	if got, ok := nextChangedPath(t, w, 2*time.Second); !ok {
		t.Fatal("a change to a watched file was not reported")
	} else if got != path {
		t.Fatalf("reported %q, want %q", got, path)
	}

	// Let any further event from that write (the kernel reports a write and a
	// close) land before removing, so the "after remove" assertion below is
	// about the state now, not about an event still in flight.
	settleWatch(w, 100*time.Millisecond)
	w.remove(path)
	settleWatch(w, 100*time.Millisecond)
	appendRecord(t, path, user(t, 2, "after remove", nil))
	if got, ok := nextChangedPath(t, w, 400*time.Millisecond); ok {
		t.Fatalf("a change after remove was reported: %q", got)
	}
}

// The rework's third oracle: a record REPLACED at the same path is watched
// again. The kernel drops the watch when the file it names is replaced, and the
// stream's own map still says the path is watched — so a short-circuit there
// would leave the new file unwatched and its growth to the listing pass alone.
func TestSubscribeRewatchesARecordReplacedAtTheSamePath(t *testing.T) {
	watched(t)
	rig := newRecordEventRig(t)
	s := rig.subscribe()

	// Replace the conversation with a DIFFERENT file at the same path, as a
	// rotation or a /clear does: a valid record, but a different size, so the
	// stream reports it as growth of the same conversation.
	replacement := rig.path + ".replacement"
	orig, err := os.ReadFile(rig.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replacement, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	appendRecord(t, replacement,
		user(t, 9, "a replacement record", nil),
		assistant(t, 10, textBlock("a replacement answer")))
	if err := os.Rename(replacement, rig.path); err != nil {
		t.Fatal(err)
	}

	// The replacement is itself reported — the watch says the old inode went
	// away. Consuming it confirms the stream re-synced and re-added the path.
	if _, ok := rig.nextRecordEvent(s, 2*time.Second); !ok {
		t.Fatal("the replacement at the watched path produced no event")
	}

	// Now growth of the NEW file at that path must be watched too. If the path
	// was not re-watched, nothing wakes the engine and only a listing pass would
	// ever catch it — which never runs without a screen change.
	appendRecord(t, rig.path, user(t, 11, "growth after the replacement", nil))
	if _, ok := rig.nextRecordEvent(s, 250*time.Millisecond); !ok {
		t.Fatal("growth of a record replaced at the same path was not watched; the path was not re-watched")
	}
}

func writeTempRecord(t *testing.T) string {
	t.Helper()
	path := t.TempDir() + "/conv.jsonl"
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	appendRecord(t, path, user(t, 1, "seed", nil))
	return path
}

func nextChangedPath(t *testing.T, w *recordWatcher, within time.Duration) (string, bool) {
	t.Helper()
	select {
	case p := <-w.changes():
		return p, true
	case <-time.After(within):
		return "", false
	}
}

// settleWatch drains a watcher's changes until a quiet period passes, so an
// assertion that follows is about the state now, not about an event still in
// flight from an earlier change.
func settleWatch(w *recordWatcher, quiet time.Duration) {
	deadline := time.Now().Add(quiet)
	for time.Now().Before(deadline) {
		select {
		case <-w.changes():
			deadline = time.Now().Add(quiet)
		case <-time.After(5 * time.Millisecond):
		}
	}
}
