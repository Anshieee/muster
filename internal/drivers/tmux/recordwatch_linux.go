//go:build linux

package tmux

import (
	"sync"
	"syscall"
	"unsafe"
)

// The Linux file-change watch (muster #650): inotify, woken by a self-pipe so
// close is immediate.
//
// inotify is chosen over a poll of the file's size because it is the OS's own
// edge: the kernel says when a watched file changed, this driver never wakes on
// a timer, and an idle fleet costs nothing. The self-pipe exists only so a
// blocked epoll wait can be interrupted when the stream closes; a plain
// blocking read on the inotify descriptor would have no way to return.

// recordWatchMask is what counts as a change to a session's record. IN_MODIFY
// and IN_CLOSE_WRITE catch a write in progress and a writer closing; IN_CREATE,
// IN_MOVED_TO and IN_MOVED_FROM catch a sub-task file appearing or a
// conversation being rotated in; IN_DELETE catches one going away. IN_IGNORED
// is how the kernel says a watch was removed (its file was deleted), which this
// backend reports like any other change so the stream can re-sync.
//
// IN_MOVE_SELF is the other half: a record renamed AWAY keeps its watch on the
// old inode, and the kernel says nothing more, so a file recreated at the path
// is never seen. On IN_MOVE_SELF the backend drops the watch and reports the
// path, exactly as it does for IN_IGNORED, and the stream's re-add finds the new
// file (#650).
const recordWatchMask = uint32(syscall.IN_MODIFY | syscall.IN_CLOSE_WRITE |
	syscall.IN_CREATE | syscall.IN_MOVED_TO | syscall.IN_MOVED_FROM |
	syscall.IN_DELETE | syscall.IN_IGNORED | syscall.IN_MOVE_SELF)

// inotifyBackend watches paths with one inotify instance and a wake pipe, both
// watched by one epoll instance.
//
// epoll, not select: select(2) carries a descriptor into a fixed-size FdSet
// whose size is FD_SETSIZE (1024), so a descriptor at or above it is a memory
// corruption waiting to happen — and this process holds a descriptor per
// multiplexer client, per content pump and per watched path, so a busy machine
// can reach a high number. epoll takes any descriptor. The wake pipe stays
// registered in the epoll set, so a wake still interrupts a blocked wait.
type inotifyBackend struct {
	fd   int // inotify descriptor
	rfd  int // read end of the wake pipe
	wfd  int // write end of the wake pipe
	epfd int // epoll descriptor watching fd and rfd

	mu     sync.Mutex
	paths  map[string]int // path -> watch descriptor
	wdPath map[int]string // watch descriptor -> path
	once   sync.Once
}

func newWatchBackend() (watchBackend, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	var p [2]int
	if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK); err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	epfd, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		_ = syscall.Close(fd)
		_ = syscall.Close(p[0])
		_ = syscall.Close(p[1])
		return nil, err
	}
	for _, watch := range []int{fd, p[0]} {
		if err := epollAdd(epfd, watch); err != nil {
			_ = syscall.Close(epfd)
			_ = syscall.Close(fd)
			_ = syscall.Close(p[0])
			_ = syscall.Close(p[1])
			return nil, err
		}
	}
	return &inotifyBackend{
		fd: fd, rfd: p[0], wfd: p[1], epfd: epfd,
		paths:  map[string]int{},
		wdPath: map[int]string{},
	}, nil
}

// epollAdd registers fd for readable events in the epoll set epfd.
func epollAdd(epfd, fd int) error {
	ev := syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(fd)}
	return syscall.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, fd, &ev)
}

func (b *inotifyBackend) add(path string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.paths[path]; ok {
		return nil
	}
	wd, err := syscall.InotifyAddWatch(b.fd, path, recordWatchMask)
	if err != nil {
		return err
	}
	b.paths[path] = wd
	b.wdPath[wd] = path
	return nil
}

func (b *inotifyBackend) remove(path string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	wd, ok := b.paths[path]
	if !ok {
		return
	}
	delete(b.paths, path)
	delete(b.wdPath, wd)
	_, _ = syscall.InotifyRmWatch(b.fd, uint32(wd))
}

func (b *inotifyBackend) wake() {
	// Best effort: the pipe is non-blocking, so a full pipe is already a
	// pending wake.
	_, _ = syscall.Write(b.wfd, []byte{0})
}

// wait blocks in epoll until the inotify descriptor is readable or the wake
// pipe is. The wake pipe yields no change, so the caller can re-check whether
// it was asked to stop.
func (b *inotifyBackend) wait() ([]string, error) {
	var events [4]syscall.EpollEvent
	for {
		n, err := syscall.EpollWait(b.epfd, events[:], -1)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			return nil, err
		}
		woken := false
		changed := false
		for i := 0; i < n; i++ {
			switch int(events[i].Fd) {
			case b.rfd:
				woken = true
			case b.fd:
				changed = true
			}
		}
		if woken {
			// A wake wins: the caller re-checks whether it was asked to stop,
			// and any inotify events still queued are read on the next wait.
			b.drainWake()
			return nil, nil
		}
		if changed {
			return b.parse()
		}
	}
}

// parse drains the inotify descriptor and returns the changed paths, one entry
// per path however many events named it.
func (b *inotifyBackend) parse() ([]string, error) {
	var buf [4096]byte
	n, err := syscall.Read(b.fd, buf[:])
	if err != nil {
		if err == syscall.EAGAIN {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	for off := 0; off+syscall.SizeofInotifyEvent <= n; {
		raw := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
		size := syscall.SizeofInotifyEvent + int(raw.Len)
		if off+size > n {
			break
		}
		off += size

		b.mu.Lock()
		path, ok := b.wdPath[int(raw.Wd)]
		if ok && raw.Mask&(syscall.IN_IGNORED|syscall.IN_MOVE_SELF) != 0 {
			// The kernel removed the watch (its file is gone), or the file it
			// names was renamed away and the watch followed the old inode.
			// Forget the path here and report it, so the stream re-syncs and
			// re-adds whatever is at the path now.
			delete(b.paths, path)
			delete(b.wdPath, int(raw.Wd))
			if raw.Mask&syscall.IN_IGNORED == 0 {
				_, _ = syscall.InotifyRmWatch(b.fd, uint32(raw.Wd))
			}
		}
		b.mu.Unlock()
		if !ok || seen[path] {
			continue
		}
		seen[path] = true
		out = append(out, path)
	}
	return out, nil
}

// drainWake empties the wake pipe. It is non-blocking, so the read returns
// EAGAIN once there is nothing left.
func (b *inotifyBackend) drainWake() {
	var buf [64]byte
	for {
		n, err := syscall.Read(b.rfd, buf[:])
		if n <= 0 || err != nil {
			return
		}
	}
}

func (b *inotifyBackend) close() error {
	b.once.Do(func() {
		b.mu.Lock()
		for _, wd := range b.paths {
			_, _ = syscall.InotifyRmWatch(b.fd, uint32(wd))
		}
		b.paths = map[string]int{}
		b.wdPath = map[int]string{}
		b.mu.Unlock()
		_ = syscall.Close(b.epfd)
		_ = syscall.Close(b.fd)
		_ = syscall.Close(b.rfd)
		_ = syscall.Close(b.wfd)
	})
	return nil
}
