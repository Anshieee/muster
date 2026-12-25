package lowprio

import (
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// Whether a call to Go lands on the main thread is the scheduler's choice, and a
// test goroutine cannot steer it. TestMain can: the runtime starts the main
// goroutine on the main thread, and a lock taken in init is still held there.
// With one processor, a goroutine started just before the main goroutine gives
// that thread up and blocks is the next thing the thread runs.
func init() { runtime.LockOSThread() }

// onTheMainThread is what one call to Go did when it started on the main thread.
var onTheMainThread struct {
	placed         bool // the control: a plain goroutine started this way ran there
	before, after  int  // the main thread's priority, as getpriority(2) returns it
	low            bool // fn ran at background priority
	ranOnMain, ran bool
	err            error
}

func TestMain(m *testing.M) {
	runOnTheMainThread()
	os.Exit(m.Run())
}

func runOnTheMainThread() {
	r := &onTheMainThread
	procs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(procs)

	// next starts a goroutine with start and lets the main thread go to it.
	next := func(start func(done chan<- struct{})) bool {
		done := make(chan struct{})
		runtime.LockOSThread()
		start(done)
		runtime.UnlockOSThread()
		select {
		case <-done:
			return true
		case <-time.After(5 * time.Second):
			return false
		}
	}
	// init's lock is one level; next takes and drops its own on top of it.
	runtime.UnlockOSThread()

	next(func(done chan<- struct{}) {
		go func() {
			r.placed = syscall.Gettid() == syscall.Getpid()
			close(done)
		}()
	})
	if r.before, r.err = syscall.Getpriority(syscall.PRIO_PROCESS, syscall.Getpid()); r.err != nil {
		return
	}
	r.ran = next(func(done chan<- struct{}) {
		Go(func() {
			r.ranOnMain = syscall.Gettid() == syscall.Getpid()
			r.low, r.err = current()
			close(done)
		})
	})
	if r.ran && r.err == nil {
		r.after, r.err = syscall.Getpriority(syscall.PRIO_PROCESS, syscall.Getpid())
	}
}

// Go never retires the main thread: a goroutine that exits locked to it parks it
// for good, at whatever priority it was left with, and a process listing reports
// that one thread's priority as the whole process's (muster #761).
func TestGo_LeavesTheMainThreadAtItsPriority(t *testing.T) {
	r := onTheMainThread
	if !r.placed {
		t.Fatal("the test could not put a goroutine on the main thread, so it proves nothing")
	}
	if !r.ran {
		t.Fatal("the function never ran")
	}
	if r.err != nil {
		t.Fatalf("getpriority: %v", r.err)
	}
	if r.after != r.before {
		t.Errorf("the main thread's getpriority value went from %d to %d, want it unchanged", r.before, r.after)
	}
	if r.ranOnMain || !r.low {
		t.Errorf("the function ran on the main thread=%v, at background priority=%v; want another thread, at background priority", r.ranOnMain, r.low)
	}
}
