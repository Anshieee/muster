package tmux

import (
	"errors"
	"log"
	"os"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// session.record from a file-change watch (muster #650).
//
// Before this, growth of a session's record was noticed only in the stream's
// full listing pass (recordevent.go), and that pass runs when a pane repaints
// and then waits relistDutyFactor·t after an expensive one. A turn appended to
// the conversation file therefore reached a viewer one whole listing later —
// measured at 3-5 s at p50 and 8-10 s at p90 — and a record that grew behind a
// static screen waited for an unrelated repaint.
//
// So the conversation file (and the sub-task directory beside it) of every
// session whose record this subscription watches is watched with the OS's own
// file-change notification. Growth is coalesced over recordWatchWindow per
// session and emitted apart from the listing pass, which keeps its own check as
// the fallback: a platform with no notification mechanism, or a watch that
// could not be added, loses only the latency, never the event.

// recordWatchWindow coalesces a burst of file changes in one session's record
// into one session.record event (#650). The runtime appends a conversation as
// one line per entry and may touch the file several times per entry; a viewer
// wants a cursor, not one event per write. 100 ms is short enough that a turn
// reaches a subscriber well inside the 250 ms the issue asks for, and long
// enough that a burst is one event.
const recordWatchWindow = 100 * time.Millisecond

// errWatchUnsupported is returned when no file-change notification is available
// on this platform. The stream then keeps the listing pass's own check as the
// fallback and adds no watches.
var errWatchUnsupported = errors.New("tmux: file-change watch is not supported on this platform")

// watchBackend is the OS file-change notification a recordWatcher is built on:
// one backend watches many paths and reports the paths that changed.
type watchBackend interface {
	// add starts watching path, which must exist. Adding a path already
	// watched is a no-op.
	add(path string) error
	// remove stops watching path. Removing a path not watched is a no-op.
	remove(path string)
	// wait blocks until a watched path changes, wake is called, or an error
	// occurs. It returns the changed paths, which may be empty when it was
	// woken for another reason (wake, or a stop), and an error, if any.
	wait() ([]string, error)
	// wake interrupts a blocked wait without reporting a change.
	wake()
	// close releases the backend's resources. Idempotent.
	close() error
}

// watchHub is the ONE file-change backend a driver shares between all of its
// event streams (#650, round 3).
//
// Why shared: the notification mechanism is a per-user resource with a small
// limit (inotify instances: 128 by default), and a service with one stream per
// open viewer would otherwise spend one instance per stream, taking a limit it
// shares with every other program of the same user. So the hub builds a backend
// when the first path is added, counts the users of each path, sends a change to
// every stream that watches it, and closes the backend when the last stream
// leaves.
//
// A failure to build the backend is returned to the caller, real error and all,
// and NOT remembered: the next add tries again, so a machine that had no free
// instance a minute ago gets its watch as soon as one is free. Only
// errWatchUnsupported (a platform with no mechanism) is final, and that is the
// stream's decision, not the hub's.
type watchHub struct {
	factory func() (watchBackend, error)

	mu    sync.Mutex
	subs  map[*recordWatcher]bool
	paths map[string]map[*recordWatcher]bool
	gen   *watchGen // the live backend, nil until the first add succeeds
}

// watchGen is one backend and the goroutine that forwards its changes. A hub
// builds a new generation after the last one was closed or failed.
type watchGen struct {
	backend watchBackend
	stop    chan struct{}
	done    chan struct{}
}

func newWatchHub(factory func() (watchBackend, error)) *watchHub {
	if factory == nil {
		factory = newWatchBackend
	}
	return &watchHub{
		factory: factory,
		subs:    map[*recordWatcher]bool{},
		paths:   map[string]map[*recordWatcher]bool{},
	}
}

// attach registers one stream's view of the hub. It builds nothing: the backend
// is built by the first add, so a subscription that watches no record costs no
// descriptor.
func (h *watchHub) attach() *recordWatcher {
	w := &recordWatcher{hub: h, pending: map[string]bool{}, sig: make(chan struct{}, 1)}
	h.mu.Lock()
	h.subs[w] = true
	h.mu.Unlock()
	return w
}

// add starts watching path for w. It always reaches the backend, even for a path
// w already holds: a record replaced at the same path loses its kernel watch and
// the backend's own add is what restores it (a no-op while the watch is live).
func (h *watchHub) add(w *recordWatcher, path string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.subs[w] {
		return errWatcherClosed
	}
	if h.gen == nil {
		b, err := h.factory()
		if err != nil {
			return err
		}
		g := &watchGen{backend: b, stop: make(chan struct{}), done: make(chan struct{})}
		h.gen = g
		go h.forward(g)
	}
	if err := h.gen.backend.add(path); err != nil {
		return err
	}
	if h.paths[path] == nil {
		h.paths[path] = map[*recordWatcher]bool{}
	}
	h.paths[path][w] = true
	return nil
}

// remove stops watching path for w, and releases it from the backend once no
// stream watches it.
func (h *watchHub) remove(w *recordWatcher, path string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removeLocked(w, path)
}

func (h *watchHub) removeLocked(w *recordWatcher, path string) {
	users := h.paths[path]
	if !users[w] {
		return
	}
	delete(users, w)
	if len(users) == 0 {
		delete(h.paths, path)
		if h.gen != nil {
			h.gen.backend.remove(path)
		}
	}
}

// detach removes w and everything it watched. The last stream out closes the
// backend, so an idle service holds no notification instance at all.
func (h *watchHub) detach(w *recordWatcher) {
	h.mu.Lock()
	if !h.subs[w] {
		h.mu.Unlock()
		return
	}
	delete(h.subs, w)
	for path := range h.paths {
		h.removeLocked(w, path)
	}
	var g *watchGen
	if len(h.subs) == 0 {
		g, h.gen = h.gen, nil
	}
	h.mu.Unlock()
	if g == nil {
		return
	}
	// stop is closed before the wake, so the forwarder that the wake releases
	// sees it. Not under mu: the forwarder takes mu to deliver.
	close(g.stop)
	g.backend.wake()
	<-g.done
	_ = g.backend.close()
}

// forward is the only reader of one backend generation. It hands each changed
// path to every stream watching it.
func (h *watchHub) forward(g *watchGen) {
	defer close(g.done)
	for {
		paths, err := g.backend.wait()
		select {
		case <-g.stop:
			return
		default:
		}
		if err != nil {
			h.fail(g, err)
			return
		}
		h.mu.Lock()
		for _, p := range paths {
			for w := range h.paths[p] {
				w.push(p)
			}
		}
		h.mu.Unlock()
	}
}

// poke tells every stream watching a conversation's file that it is worth
// another look although nothing was written to it (muster #738).
func (h *watchHub) poke(conv string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for path, watchers := range h.paths {
		if conversationOfPath(path) != conv {
			continue
		}
		for w := range watchers {
			w.push(path)
		}
	}
}

// fail retires a backend whose wait broke. Every stream is told about every path
// it held, so each re-syncs: the re-add builds a new backend, and the watches
// come back without a restart.
func (h *watchHub) fail(g *watchGen, err error) {
	log.Printf("tmux: the record file-change watch stopped (%v); watches are re-added on the next change or pass", err)
	h.mu.Lock()
	if h.gen == g {
		h.gen = nil
	}
	for path, users := range h.paths {
		for w := range users {
			w.push(path)
		}
	}
	h.paths = map[string]map[*recordWatcher]bool{}
	h.mu.Unlock()
	_ = g.backend.close()
}

// errWatcherClosed is returned by a watch used after its stream closed it.
var errWatcherClosed = errors.New("tmux: record watch is closed")

// recordWatcher is one event stream's handle on the shared hub: its own set of
// changed paths, so one slow stream never holds up another, and a path that
// changes twice before the engine reads is reported once.
type recordWatcher struct {
	hub *watchHub

	mu      sync.Mutex
	pending map[string]bool
	sig     chan struct{}
}

// newRecordWatcher builds a hub of its own over factory (nil: the platform's
// backend) and attaches one handle. Tests use it for a watcher apart from a
// driver.
func newRecordWatcher(factory func() (watchBackend, error)) *recordWatcher {
	return newWatchHub(factory).attach()
}

func (w *recordWatcher) push(path string) {
	w.mu.Lock()
	w.pending[path] = true
	w.mu.Unlock()
	select {
	case w.sig <- struct{}{}:
	default:
	}
}

// ready signals that take has something. Lossless: a path is held in the set
// until taken, so nothing is dropped however slowly the engine reads.
func (w *recordWatcher) ready() <-chan struct{} { return w.sig }

// take returns and clears the changed paths.
func (w *recordWatcher) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.pending))
	for p := range w.pending {
		out = append(out, p)
	}
	w.pending = map[string]bool{}
	return out
}

func (w *recordWatcher) add(path string) error { return w.hub.add(w, path) }
func (w *recordWatcher) remove(path string)    { w.hub.remove(w, path) }

// close leaves the hub. Idempotent.
func (w *recordWatcher) close() error {
	w.hub.detach(w)
	return nil
}

// watchPathsFor returns the paths this stream should watch for a session: its
// conversation file, and the sub-task directory beside it when that exists.
//
// The directory is watched only once it is there: a watch cannot be added to a
// path that does not exist, and the runtime creates it when the session first
// delegates. The pass's syncWatches adds it on the pass that follows its
// creation. Individual sub-task files are NOT watched one by one: on kqueue
// that would cost a descriptor per file, and the issue asks for the sub-task
// directory. Growth of an existing sub-task file is caught by the pass, and a
// new one by the directory watch.
func (s *eventStream) watchPathsFor(sess fleet.Session) []string {
	path, ok := s.d.recordPathOf(sess)
	if !ok {
		return nil
	}
	paths := []string{path}
	if fi, err := os.Stat(subTaskDir(path)); err == nil && fi.IsDir() {
		paths = append(paths, subTaskDir(path))
	}
	return paths
}

// seedWatches starts watching the record of every session Subscribe seeded,
// before it returns.
//
// It runs where seedRecordMarks runs and for the same reason: a watch added
// after Subscribe returned would miss an append made in the gap, which is the
// silent hole at the front of the stream §7.3 forbids. The engine goroutine is
// started after this, so the maps it later owns are safe to touch here.
func (s *eventStream) seedWatches(seed map[string]fleet.Session) {
	for _, sess := range seed {
		s.syncWatches(sess)
	}
}

// syncWatches makes the set of watched paths match what a session's record
// needs now: its conversation file, and its sub-task directory once that
// exists. It also drops a path no longer needed — a conversation replaced by a
// /clear has a new file, and the old watch would otherwise stay on a file
// nothing writes again.
//
// Owned by the engine goroutine alone, except the seed call Subscribe makes
// before starting it.
func (s *eventStream) syncWatches(sess fleet.Session) {
	want := map[string]bool{}
	for _, p := range s.watchPathsFor(sess) {
		want[p] = true
	}
	for p := range s.watchPaths[sess.ID] {
		if !want[p] {
			s.watchRemove(sess.ID, p)
		}
	}
	// A path that failed and is no longer wanted must not stay remembered: if
	// the same path comes back later, that is a new failure to report. A failed
	// path is never in watchPaths, so watchRemove above never sees it.
	for p := range s.watchWarned[sess.ID] {
		if !want[p] {
			s.forgetWatchWarning(sess.ID, p)
		}
	}
	for p := range want {
		s.watchAdd(sess.ID, p)
	}
}

// watchAdd starts watching path for a session. It is idempotent, and it must
// actually call the backend rather than trust this stream's own bookkeeping: a
// record replaced at the same path (a /clear, a rotation) loses its kernel
// watch, and the OS reports that, but watchPaths still says the path is
// watched — so a short-circuit here would leave the path permanently unwatched
// and its growth to the listing pass alone (#650, rework). The backend's add is
// itself a no-op for a path it is still watching, so the re-add is cheap.
func (s *eventStream) watchAdd(id, path string) {
	if !s.ensureWatcher() {
		return
	}
	if err := s.watcher.add(path); err != nil {
		// The pass still covers this session's record, so a watch that cannot
		// be added must not take the stream down; it costs latency, not the
		// event. Said once per path, and an unsupported platform stops the
		// retries.
		s.warnWatch(id, path, err)
		return
	}
	if s.watchPaths[id] == nil {
		s.watchPaths[id] = map[string]bool{}
	}
	s.forgetWatchWarning(id, path) // a later failure is news again
	s.watchPaths[id][path] = true
	if s.pathSessions[path] == nil {
		s.pathSessions[path] = map[string]bool{}
	}
	s.pathSessions[path][id] = true
}

// watchRemove stops watching path for a session, and releases the path from the
// backend once no session watches it.
func (s *eventStream) watchRemove(id, path string) {
	if !s.watchPaths[id][path] {
		return
	}
	delete(s.watchPaths[id], path)
	if len(s.watchPaths[id]) == 0 {
		delete(s.watchPaths, id)
	}
	delete(s.pathSessions[path], id)
	if len(s.pathSessions[path]) == 0 {
		delete(s.pathSessions, path)
		if s.watcher != nil {
			s.watcher.remove(path)
		}
	}
}

// dropWatches stops watching everything a session had, for a session observed
// gone.
func (s *eventStream) dropWatches(id string) {
	for path := range s.watchPaths[id] {
		s.watchRemove(id, path)
	}
	delete(s.watchWarned, id)
}

// ensureWatcher creates the watcher on first use, and reports whether a backend
// is available. A platform with no notification mechanism sets watchFailed (see
// warnWatch) so the stream stops trying and keeps the pass's fallback; any other
// failure is retried by the next sync.
func (s *eventStream) ensureWatcher() bool {
	if s.watchFailed {
		return false
	}
	if s.watcher == nil {
		s.watcher = s.d.watchHubFor().attach()
	}
	return true
}

// warnWatch says once per path, with the real error, that a record watch could
// not be set up. Only an unsupported platform is remembered as final; any other
// failure (no free notification instance, a path that vanished) is tried again
// on the next pass and logged again only after that path has been added, or
// after it stops being wanted (see forgetWatchWarning).
func (s *eventStream) warnWatch(id, path string, err error) {
	if errors.Is(err, errWatchUnsupported) {
		s.watchFailed = true
	}
	if s.watchWarned[id][path] {
		return
	}
	if s.watchWarned == nil {
		s.watchWarned = map[string]map[string]bool{}
	}
	if s.watchWarned[id] == nil {
		s.watchWarned[id] = map[string]bool{}
	}
	s.watchWarned[id][path] = true
	log.Printf("tmux: cannot watch %s for file-change notifications (%v); "+
		"session.record is emitted from the listing pass only, so a record that grows "+
		"behind a static screen waits for the next repaint", path, err)
}

// forgetWatchWarning drops the record that a path's watch failure was already
// logged, so a later failure is news again. It is called when the path is added
// (the failure is over) and when the path stops being wanted.
func (s *eventStream) forgetWatchWarning(id, path string) {
	delete(s.watchWarned[id], path)
	if len(s.watchWarned[id]) == 0 {
		delete(s.watchWarned, id)
	}
}

// watchHubFor is the driver's shared hub, created on first use. The factory is
// read when a backend is built, not now, so an option applied after New still
// takes effect.
func (d *Driver) watchHubFor() *watchHub {
	d.hubOnce.Do(func() {
		d.watchHub = newWatchHub(func() (watchBackend, error) {
			if d.newWatch == nil {
				return newWatchBackend()
			}
			return d.newWatch()
		})
	})
	return d.watchHub
}
