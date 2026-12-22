package tmux

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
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
		skipOrFailWatch(t, "no file-change backend on "+runtime.GOOS)
	}
	// A busy machine can have no notification instance free (the per-user limit
	// is small). That is the machine, not the code: skip here and let a runner
	// with free instances judge the live tests. The hub tests below inject their
	// backends and never depend on this.
	b, err := newWatchBackend()
	if err != nil {
		if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOSPC) {
			skipOrFailWatch(t, "no free file-change instance on this machine: "+err.Error())
		}
		t.Fatalf("newWatchBackend: %v", err)
	}
	_ = b.close()
}

// skipOrFailWatch skips a live watch test the platform or the machine cannot
// run — unless MUSTER_TMUX_WATCH_REQUIRE=1, the macOS runner's lane, where a
// skip would hide the very backend the step exists to exercise (#685).
func skipOrFailWatch(t *testing.T, why string) {
	t.Helper()
	if os.Getenv("MUSTER_TMUX_WATCH_REQUIRE") == "1" {
		t.Fatalf("%s, and MUSTER_TMUX_WATCH_REQUIRE=1 says this lane must run the watch", why)
	}
	t.Skip(why)
}

// fakeWatchBackend is a watchBackend a test drives by hand, so the stream's
// watch bookkeeping can be asserted without the OS: it records what was added,
// removed and closed, reports the paths a test hands to fire, and can refuse
// named paths.
type fakeWatchBackend struct {
	mu      sync.Mutex
	added   []string
	removed []string
	closed  bool
	failAdd func(path string) error
	changed chan []string
	stop    chan struct{}
	wakeC   chan struct{}
}

func newFakeWatchBackend() *fakeWatchBackend {
	return &fakeWatchBackend{
		changed: make(chan []string, 16),
		stop:    make(chan struct{}),
		wakeC:   make(chan struct{}, 1),
	}
}

// setFailAdd makes the backend refuse the paths fn names, and accept the rest.
// A nil fn accepts every path.
func (b *fakeWatchBackend) setFailAdd(fn func(path string) error) {
	b.mu.Lock()
	b.failAdd = fn
	b.mu.Unlock()
}

func (b *fakeWatchBackend) add(path string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failAdd != nil {
		if err := b.failAdd(path); err != nil {
			return err
		}
	}
	b.added = append(b.added, path)
	return nil
}

func (b *fakeWatchBackend) remove(path string) {
	b.mu.Lock()
	b.removed = append(b.removed, path)
	b.mu.Unlock()
}

func (b *fakeWatchBackend) wait() ([]string, error) {
	select {
	case <-b.stop:
		return nil, nil
	case <-b.wakeC:
		return nil, nil
	case p := <-b.changed:
		return p, nil
	}
}

// fire makes the backend report paths as changed, as the OS would.
func (b *fakeWatchBackend) fire(paths ...string) { b.changed <- paths }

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

func (b *fakeWatchBackend) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func (b *fakeWatchBackend) addedPaths() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.added))
	copy(out, b.added)
	return out
}

func (b *fakeWatchBackend) removedPaths() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.removed))
	copy(out, b.removed)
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
	deadline := time.After(within)
	for {
		if got := w.take(); len(got) > 0 {
			return got[0], true
		}
		select {
		case <-w.ready():
		case <-deadline:
			return "", false
		}
	}
}

// settleWatch drains a watcher's changes until a quiet period passes, so an
// assertion that follows is about the state now, not about an event still in
// flight from an earlier change.
func settleWatch(w *recordWatcher, quiet time.Duration) {
	deadline := time.Now().Add(quiet)
	for time.Now().Before(deadline) {
		select {
		case <-w.ready():
			w.take()
			deadline = time.Now().Add(quiet)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Round 3 (the ruling on #650): one backend per driver, shared by every stream.
// These four oracles use injected backends, so none of them depends on how many
// notification instances the machine has free.

// Several subscriptions on one hub open ONE backend, and a change to a shared
// path reaches every one of them.
func TestWatchHubSharesOneBackendAndFansOutAChange(t *testing.T) {
	fb := newFakeWatchBackend()
	var mu sync.Mutex
	built := 0
	h := newWatchHub(func() (watchBackend, error) {
		mu.Lock()
		built++
		mu.Unlock()
		return fb, nil
	})
	a, b, c := h.attach(), h.attach(), h.attach()
	t.Cleanup(func() { _ = a.close(); _ = b.close(); _ = c.close() })

	for _, w := range []*recordWatcher{a, b} {
		if err := w.add("/rec/one"); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.add("/rec/other"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := built
	mu.Unlock()
	if got != 1 {
		t.Fatalf("three streams built %d backends, want one shared", got)
	}

	fb.fire("/rec/one")
	for name, w := range map[string]*recordWatcher{"a": a, "b": b} {
		if p, ok := nextChangedPath(t, w, 2*time.Second); !ok || p != "/rec/one" {
			t.Fatalf("stream %s got (%q, %v), want /rec/one", name, p, ok)
		}
	}
	if p, ok := nextChangedPath(t, c, 100*time.Millisecond); ok {
		t.Fatalf("stream c, which does not watch /rec/one, was told about %q", p)
	}
}

// Closing one subscription leaves the others watching; the backend closes with
// the last one, and a path is released only when no stream still watches it.
func TestWatchHubClosingOneLeavesTheOthersWatching(t *testing.T) {
	fb := newFakeWatchBackend()
	h := newWatchHub(func() (watchBackend, error) { return fb, nil })
	a, b := h.attach(), h.attach()
	for _, w := range []*recordWatcher{a, b} {
		if err := w.add("/rec/shared"); err != nil {
			t.Fatal(err)
		}
	}

	_ = a.close()
	if got := fb.removedPaths(); len(got) != 0 {
		t.Fatalf("a path another stream still watches was released: %v", got)
	}
	if fb.isClosed() {
		t.Fatal("the backend closed while a stream still used it")
	}
	fb.fire("/rec/shared")
	if p, ok := nextChangedPath(t, b, 2*time.Second); !ok || p != "/rec/shared" {
		t.Fatalf("the remaining stream got (%q, %v), want /rec/shared", p, ok)
	}

	_ = b.close()
	if got := fb.removedPaths(); len(got) != 1 || got[0] != "/rec/shared" {
		t.Fatalf("released paths = %v, want the shared path once", got)
	}
	if !fb.isClosed() {
		t.Fatal("the last stream leaving did not close the backend")
	}
}

// A backend that fails once with "too many open files" is tried again, and the
// real error is what the caller sees — not "unsupported".
func TestWatchHubRetriesABackendThatFailedForWantOfAnInstance(t *testing.T) {
	fb := newFakeWatchBackend()
	var mu sync.Mutex
	calls := 0
	h := newWatchHub(func() (watchBackend, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return nil, syscall.EMFILE
		}
		return fb, nil
	})
	w := h.attach()
	t.Cleanup(func() { _ = w.close() })

	err := w.add("/rec/x")
	if !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("first add = %v, want the real EMFILE", err)
	}
	if errors.Is(err, errWatchUnsupported) {
		t.Fatal("a full instance table was reported as an unsupported platform")
	}
	if err := w.add("/rec/x"); err != nil {
		t.Fatalf("the retry failed: %v", err)
	}
	fb.fire("/rec/x")
	if p, ok := nextChangedPath(t, w, 2*time.Second); !ok || p != "/rec/x" {
		t.Fatalf("after the retry got (%q, %v), want /rec/x", p, ok)
	}
}

// The same through a stream: a subscription whose first backend build fails with
// EMFILE does not give up (watchFailed stays false), and the next sync adds the
// watch.
func TestSubscribeRetriesTheWatchAfterATransientFailure(t *testing.T) {
	rig := newRecordEventRig(t)
	fb := newFakeWatchBackend()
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
			defer mu.Unlock()
			calls++
			if calls == 1 {
				return nil, syscall.EMFILE
			}
			return fb, nil
		}),
	)
	s, err := d.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{Sessions: []string{"alpha💬"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.(*eventStream).watchFailed {
		t.Fatal("a full instance table made the stream give up on watching for good")
	}

	appendRecord(t, rig.path, user(t, 1, "a question after the failure", nil))
	fire(rig.r.contentFor("alpha💬"), "output") // a pass re-syncs the watches
	if _, ok := rig.nextRecordEvent(s, 3*time.Second); !ok {
		t.Fatal("no event after the transient failure")
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(fb.addedPaths()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(fb.addedPaths()) == 0 {
		t.Fatal("the watch was never added once the backend could be built")
	}
}

// A watch that keeps failing is logged once, not on every pass (#686). One
// path is refused and another accepted, so the stream has a success each pass;
// the old code cleared the one flag on that success and logged the same failure
// again. The fix remembers the failure per path.
func TestSubscribeLogsAFailedWatchOncePerPathAcrossPasses(t *testing.T) {
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", "conv-a", "alpha💬", sessionStart)
	convPath := filepath.Join(root, recordDirFor("/work/alpha"), "conv-a.jsonl")
	subDir := subTaskDir(convPath)
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	fb := newFakeWatchBackend()
	refuse := func(path string) error {
		if path == convPath {
			return syscall.EMFILE
		}
		return nil
	}
	fb.setFailAdd(refuse)
	d := New("testbox",
		WithRecordRoot(root),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		withWatchBackend(func() (watchBackend, error) { return fb, nil }),
	)
	s := &eventStream{
		d:            d,
		watchPaths:   map[string]map[string]bool{},
		pathSessions: map[string]map[string]bool{},
	}
	t.Cleanup(func() {
		if s.watcher != nil {
			_ = s.watcher.close()
		}
	})
	sess := fleet.Session{
		SessionRef:   fleet.SessionRef{Machine: "testbox", ID: "alpha💬"},
		Cwd:          "/work/alpha",
		Conversation: &fleet.ConversationRef{Known: true, ID: "conv-a"},
	}

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	logged := func() int { return strings.Count(buf.String(), "cannot watch") }

	// Several passes, as the listing pass and a batch of file changes both run
	// syncWatches. The accepted path succeeds every time; the refused one never
	// does, and must be logged once.
	for i := 0; i < 5; i++ {
		s.syncWatches(sess)
	}
	if got := logged(); got != 1 {
		t.Fatalf("a path that keeps failing was logged %d times over 5 passes, want once", got)
	}
	if !s.watchPaths["alpha💬"][subDir] {
		t.Fatalf("the accepted path was not watched: %v", s.watchPaths)
	}
	if s.watchPaths["alpha💬"][convPath] {
		t.Fatalf("the refused path was recorded as watched: %v", s.watchPaths)
	}

	// The refused path is added at last: the failure is over, so a later one is
	// news again.
	fb.setFailAdd(nil)
	s.syncWatches(sess)
	if !s.watchPaths["alpha💬"][convPath] {
		t.Fatal("the path was not watched once the backend accepted it")
	}
	fb.setFailAdd(refuse)
	s.syncWatches(sess)
	if got := logged(); got != 2 {
		t.Fatalf("a path that failed, was added, and failed again was logged %d times, want twice", got)
	}
}

// A path that failed and is no longer wanted is forgotten, so a later
// re-appearance of the same path is a new failure to report (#686). A failed
// path is never in watchPaths, so forgetting it cannot ride on watchRemove.
func TestSubscribeForgetsAFailedWatchOnceThePathIsNoLongerWanted(t *testing.T) {
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", "conv-a", "alpha💬", sessionStart)
	convPath := filepath.Join(root, recordDirFor("/work/alpha"), "conv-a.jsonl")

	fb := newFakeWatchBackend()
	fb.setFailAdd(func(string) error { return syscall.EMFILE })
	d := New("testbox",
		WithRecordRoot(root),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		withWatchBackend(func() (watchBackend, error) { return fb, nil }),
	)
	s := &eventStream{
		d:            d,
		watchPaths:   map[string]map[string]bool{},
		pathSessions: map[string]map[string]bool{},
	}
	t.Cleanup(func() {
		if s.watcher != nil {
			_ = s.watcher.close()
		}
	})
	sess := fleet.Session{
		SessionRef:   fleet.SessionRef{Machine: "testbox", ID: "alpha💬"},
		Cwd:          "/work/alpha",
		Conversation: &fleet.ConversationRef{Known: true, ID: "conv-a"},
	}

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	logged := func() int { return strings.Count(buf.String(), "cannot watch") }

	s.syncWatches(sess)
	if got := logged(); got != 1 {
		t.Fatalf("the first failure was logged %d times, want once", got)
	}
	// The record goes away: the path is no longer wanted, and its remembered
	// failure must go with it.
	if err := os.Remove(convPath); err != nil {
		t.Fatal(err)
	}
	s.syncWatches(sess)
	// The record comes back at the same path and fails again: a new line.
	if err := os.WriteFile(convPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.syncWatches(sess)
	if got := logged(); got != 2 {
		t.Fatalf("a path that failed, went away, and failed again was logged %d times, want twice", got)
	}
}

// A record renamed away and recreated at the same path is watched again. The
// real inotify backend would lose it without IN_MOVE_SELF; this uses it live
// where an instance is free, and the hub-level behaviour with the fake
// regardless.
func TestWatchHubReAddsAPathAfterTheBackendDroppedIt(t *testing.T) {
	fb := newFakeWatchBackend()
	h := newWatchHub(func() (watchBackend, error) { return fb, nil })
	w := h.attach()
	t.Cleanup(func() { _ = w.close() })
	if err := w.add("/rec/r"); err != nil {
		t.Fatal(err)
	}
	// The backend reports the path (its watch was dropped); the stream re-adds,
	// and the re-add must reach the backend again rather than be short-circuited.
	fb.fire("/rec/r")
	if _, ok := nextChangedPath(t, w, 2*time.Second); !ok {
		t.Fatal("the drop was not reported")
	}
	if err := w.add("/rec/r"); err != nil {
		t.Fatal(err)
	}
	if got := fb.addedPaths(); len(got) != 2 {
		t.Fatalf("backend adds = %v, want the path added again", got)
	}
}

func TestRecordWatcherSeesARecordRenamedAwayAndRecreated(t *testing.T) {
	watched(t)
	path := writeTempRecord(t)
	w := newRecordWatcher(nil)
	t.Cleanup(func() { _ = w.close() })
	if err := w.add(path); err != nil {
		if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENOSPC) {
			skipOrFailWatch(t, "no free notification instance here: "+err.Error())
		}
		t.Fatalf("add: %v", err)
	}

	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if got, ok := nextChangedPath(t, w, 2*time.Second); !ok || got != path {
		t.Fatalf("a record renamed away reported (%q, %v), want %q", got, ok, path)
	}
	// Recreate and re-add, as the stream's sync does; then growth must be seen.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.add(path); err != nil {
		t.Fatalf("re-add: %v", err)
	}
	settleWatch(w, 100*time.Millisecond)
	appendRecord(t, path, user(t, 1, "growth after the recreate", nil))
	if got, ok := nextChangedPath(t, w, 2*time.Second); !ok || got != path {
		t.Fatalf("growth of the recreated record reported (%q, %v), want %q", got, ok, path)
	}
}
