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

// recordWatcher turns one backend's changed paths into a stream of paths on a
// channel the stream's engine reads. It exists so the engine never blocks on a
// syscall and so closing the watcher is one place: stop, wake, wait, release.
type recordWatcher struct {
	backend watchBackend
	out     chan string
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
}

// newRecordWatcher starts a watcher over a backend from factory. A nil factory
// uses the platform's own backend (newWatchBackend). A factory that fails
// leaves a watcher with no backend: add reports errWatchUnsupported and close
// is a no-op, so the caller keeps the pass's fallback without special-casing.
func newRecordWatcher(factory func() (watchBackend, error)) *recordWatcher {
	if factory == nil {
		factory = newWatchBackend
	}
	w := &recordWatcher{
		out:  make(chan string, 128),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	if b, err := factory(); err == nil {
		w.backend = b
	}
	go w.run()
	return w
}

// run forwards changed paths until the watcher is closed. It is the only reader
// of the backend, so the backend needs no lock of its own beyond protecting its
// path tables against add/remove from the engine goroutine.
func (w *recordWatcher) run() {
	defer close(w.done)
	if w.backend == nil {
		return
	}
	for {
		paths, err := w.backend.wait()
		if err != nil {
			return
		}
		for _, p := range paths {
			select {
			case w.out <- p:
			case <-w.stop:
				return
			}
		}
		select {
		case <-w.stop:
			return
		default:
		}
	}
}

// changes is the channel of changed paths the engine reads.
func (w *recordWatcher) changes() <-chan string { return w.out }

// add starts watching path.
func (w *recordWatcher) add(path string) error {
	if w.backend == nil {
		return errWatchUnsupported
	}
	return w.backend.add(path)
}

// remove stops watching path.
func (w *recordWatcher) remove(path string) {
	if w.backend == nil {
		return
	}
	w.backend.remove(path)
}

// close stops the forwarding goroutine and releases the backend. Idempotent.
func (w *recordWatcher) close() error {
	w.once.Do(func() {
		close(w.stop)
		if w.backend != nil {
			w.backend.wake()
		}
	})
	<-w.done
	if w.backend != nil {
		return w.backend.close()
	}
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
		// event. Said once, and an unsupported platform stops the retries.
		s.warnWatch(err)
		return
	}
	if s.watchPaths[id] == nil {
		s.watchPaths[id] = map[string]bool{}
	}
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
}

// ensureWatcher creates the watcher on first use, and reports whether a backend
// is available. A platform with no notification mechanism sets watchFailed so
// the stream stops trying and keeps the pass's fallback.
func (s *eventStream) ensureWatcher() bool {
	if s.watchFailed {
		return false
	}
	if s.watcher == nil {
		s.watcher = newRecordWatcher(s.d.newWatch)
	}
	return true
}

// warnWatch says once that a record watch could not be set up. An unsupported
// platform is remembered, because retrying a mechanism that does not exist
// would warn on every pass.
func (s *eventStream) warnWatch(err error) {
	if errors.Is(err, errWatchUnsupported) {
		s.watchFailed = true
	}
	if s.watchWarned {
		return
	}
	s.watchWarned = true
	log.Printf("tmux: cannot watch a record for file-change notifications (%v); "+
		"session.record is emitted from the listing pass only, so a record that grows "+
		"behind a static screen waits for the next repaint", err)
}
