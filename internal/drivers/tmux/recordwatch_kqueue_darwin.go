//go:build darwin

package tmux

import (
	"sync"
	"syscall"
)

// The macOS file-change watch (muster #650): kqueue, one vnode event per
// watched path, woken by a self-pipe so close is immediate.
//
// kqueue is the OS's own edge, so the driver never wakes on a timer. The
// self-pipe exists only so a blocked kevent can be interrupted when the stream
// closes. A watched directory gets NOTE_WRITE when its entries change (a new
// sub-task file appearing); growth of an existing sub-task file is caught by
// the listing pass, and a conversation file is watched directly, so its growth
// is the fast path.

// recordWatchNotes is what counts as a change to a watched path. NOTE_WRITE and
// NOTE_EXTEND catch a write; NOTE_DELETE, NOTE_RENAME and NOTE_REVOKE catch a
// file or directory going away or being replaced, which the stream handles by
// re-syncing its watches.
const recordWatchNotes = syscall.NOTE_WRITE | syscall.NOTE_EXTEND |
	syscall.NOTE_DELETE | syscall.NOTE_RENAME | syscall.NOTE_REVOKE

// recordWatchGone is the subset of recordWatchNotes that means the inode the
// watch's descriptor names is no longer the file at that path. The descriptor
// stays registered against the old inode, so it must be closed and forgotten
// before the stream's re-sync re-opens the path — otherwise the watch would sit
// on a file nothing writes again while the new file at that path goes unwatched
// (#650, rework).
const recordWatchGone = syscall.NOTE_DELETE | syscall.NOTE_RENAME | syscall.NOTE_REVOKE

// kqueueBackend watches paths with one kqueue instance and a wake pipe. Each
// watched path holds an open descriptor, because a vnode event is registered
// against the descriptor and closing it removes the event.
type kqueueBackend struct {
	kq  int // kqueue descriptor
	rfd int // read end of the wake pipe
	wfd int // write end of the wake pipe

	mu     sync.Mutex
	files  map[string]int // path -> open descriptor
	fdPath map[int]string // open descriptor -> path
	once   sync.Once
}

func newWatchBackend() (watchBackend, error) {
	kq, err := syscall.Kqueue()
	if err != nil {
		return nil, err
	}
	var p [2]int
	if err := syscall.Pipe(p[:]); err != nil {
		_ = syscall.Close(kq)
		return nil, err
	}
	_ = syscall.SetNonblock(p[0], true)
	_ = syscall.SetNonblock(p[1], true)
	syscall.CloseOnExec(p[0])
	syscall.CloseOnExec(p[1])
	// Register the wake pipe's read end before anything else, so a wake can
	// always interrupt the wait.
	ch := syscall.Kevent_t{
		Ident:  uint64(p[0]),
		Filter: syscall.EVFILT_READ,
		Flags:  syscall.EV_ADD | syscall.EV_CLEAR,
	}
	if _, err := syscall.Kevent(kq, []syscall.Kevent_t{ch}, nil, nil); err != nil {
		_ = syscall.Close(kq)
		_ = syscall.Close(p[0])
		_ = syscall.Close(p[1])
		return nil, err
	}
	return &kqueueBackend{
		kq: kq, rfd: p[0], wfd: p[1],
		files:  map[string]int{},
		fdPath: map[int]string{},
	}, nil
}

func (b *kqueueBackend) add(path string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.files[path]; ok {
		return nil
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	ch := syscall.Kevent_t{
		Ident:  uint64(fd),
		Filter: syscall.EVFILT_VNODE,
		Flags:  syscall.EV_ADD | syscall.EV_CLEAR,
		Fflags: recordWatchNotes,
	}
	if _, err := syscall.Kevent(b.kq, []syscall.Kevent_t{ch}, nil, nil); err != nil {
		_ = syscall.Close(fd)
		return err
	}
	b.files[path] = fd
	b.fdPath[fd] = path
	return nil
}

func (b *kqueueBackend) remove(path string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fd, ok := b.files[path]
	if !ok {
		return
	}
	delete(b.files, path)
	delete(b.fdPath, fd)
	// Closing the descriptor drops its kevent registration.
	_ = syscall.Close(fd)
}

func (b *kqueueBackend) wake() {
	// Best effort: the pipe is non-blocking, so a full pipe is already a
	// pending wake.
	_, _ = syscall.Write(b.wfd, []byte{0})
}

// wait blocks in kevent until a watched path changes or the wake pipe is
// readable. A wake yields no change, so the caller can re-check whether it was
// asked to stop.
func (b *kqueueBackend) wait() ([]string, error) {
	events := make([]syscall.Kevent_t, 16)
	for {
		n, err := syscall.Kevent(b.kq, nil, events, nil)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			return nil, err
		}
		if n == 0 {
			continue
		}
		var out []string
		seen := map[string]bool{}
		woken := false
		for i := 0; i < n; i++ {
			ident := int(events[i].Ident)
			if ident == b.rfd {
				woken = true
				continue
			}
			b.mu.Lock()
			path, ok := b.fdPath[ident]
			if ok && events[i].Fflags&recordWatchGone != 0 {
				// The inode this descriptor names went away or was replaced.
				// Drop it, so the stream's re-sync re-opens the path — which
				// names the new file by then — instead of trusting a
				// descriptor on a dead inode.
				delete(b.files, path)
				delete(b.fdPath, ident)
				_ = syscall.Close(ident)
			}
			b.mu.Unlock()
			if !ok || seen[path] {
				continue
			}
			seen[path] = true
			out = append(out, path)
		}
		if woken {
			b.drainWake()
			if len(out) == 0 {
				return nil, nil
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
}

// drainWake empties the wake pipe. It is non-blocking, so the read returns
// EAGAIN once there is nothing left.
func (b *kqueueBackend) drainWake() {
	var buf [64]byte
	for {
		n, err := syscall.Read(b.rfd, buf[:])
		if n <= 0 || err != nil {
			return
		}
	}
}

func (b *kqueueBackend) close() error {
	b.once.Do(func() {
		b.mu.Lock()
		for _, fd := range b.files {
			_ = syscall.Close(fd)
		}
		b.files = map[string]int{}
		b.fdPath = map[int]string{}
		b.mu.Unlock()
		_ = syscall.Close(b.kq)
		_ = syscall.Close(b.rfd)
		_ = syscall.Close(b.wfd)
	})
	return nil
}
