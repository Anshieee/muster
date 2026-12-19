package opencode

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A runtime that is busy is not a runtime that is stuck (muster #596).
//
// #563 replaces a runtime whose requests keep running out of time with no answer
// between them, and #583 spared one that writes on its event bus. Measured on the
// release that carried #583, runtimes were still stopped at one full core of CPU, and
// as often at a few percent: a turn that holds the runtime's one thread for minutes (a
// large context being compacted, a long synchronous step) neither answers an HTTP
// read nor writes an event, and is not stuck. Two things made it look so:
//
//   - the CPU figure in the cause was `ps`'s `pcpu`, which on Linux is the CPU the
//     process used over its WHOLE LIFE divided by its age: a runtime that had just
//     spent a minute at one core read as a few percent, and one that had idled for
//     hours before read the same. It said nothing about the silence being judged;
//   - nothing was done with the figure but print it, after the stop was decided.
//
// # What decides busy
//
// The CPU time of the runtime's process, sampled when a run of timeouts starts and at
// every later timeout that could decide it. Busy is the share of one core it used
// between two samples at least wedgeCPUWindow apart (or the whole run, when it is
// younger): the silence being judged, not the process's history. A share of
// wedgeBusyShare or more is busy. A sample that cannot be taken says nothing, and the
// run is judged as before.
//
// # What a busy runtime still gets
//
// Not a free pass: a runtime that answers nothing and writes nothing for
// wedgeBusySpan is stopped however much CPU it uses, because a runaway loop is one
// too, and it is the case the replacement exists for. Busy only moves the point where
// silence decides from wedgeTimeoutSpan (a minute) to wedgeBusySpan (a quarter of an
// hour). A runtime that is quiet — no CPU used over the window — and silent is what it
// was: replaced at the old threshold. Any answer or event ends the run and its samples
// as before.

const (
	// wedgeBusyShare is the fraction of one core, over the window, at or above which a
	// silent runtime is busy rather than stuck.
	wedgeBusyShare = 0.20
	// wedgeCPUWindow is how far back the share is taken, when the run is that old.
	wedgeCPUWindow = 30 * time.Second
	// wedgeBusySpan is how long a busy runtime may stay silent before it is replaced
	// anyway.
	wedgeBusySpan = 15 * time.Minute
)

// cpuSample is the CPU time a process had used when it was read at a moment.
type cpuSample struct {
	at  time.Time
	cpu time.Duration
}

// noteCPU adds a sample to the run's, newest last, and drops what no window needs.
func (h *wedgeHealth) noteCPU(s cpuSample) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cpu = append(h.cpu, s)
	// Keep the newest sample at least wedgeCPUWindow older than s, and everything
	// after it: nothing older can be the start of a window again.
	keep := 0
	for i := len(h.cpu) - 2; i >= 0; i-- {
		if s.at.Sub(h.cpu[i].at) >= wedgeCPUWindow {
			keep = i
			break
		}
	}
	h.cpu = append([]cpuSample(nil), h.cpu[keep:]...)
}

// cpuShare is the share of one core the process used between the start of the window
// that ends at the newest sample and that sample. ok is false when there is no window
// yet (one sample) or the process's CPU time went backwards (another process now).
func (h *wedgeHealth) cpuShare() (share float64, over time.Duration, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.cpu) < 2 {
		return 0, 0, false
	}
	last := h.cpu[len(h.cpu)-1]
	first := h.cpu[0]
	over = last.at.Sub(first.at)
	if over <= 0 || last.cpu < first.cpu {
		return 0, 0, false
	}
	return float64(last.cpu-first.cpu) / float64(over), over, true
}

// resetBusy forgets the run's CPU samples and what was said about it.
func (h *wedgeHealth) resetBusy() {
	h.cpu, h.busyNoted, h.waitingNoted = nil, false, false
}

// sampleCPU reads the CPU time of srv's process at now into its run's samples.
func (d *Driver) sampleCPU(srv *server, now time.Time) {
	if srv.proc == nil {
		return
	}
	pid := srv.proc.pid()
	if pid == 0 {
		return
	}
	if cpu, ok := d.measureCPU(pid); ok {
		srv.health.noteCPU(cpuSample{at: now, cpu: cpu})
	}
}

// busyNow samples srv and reports whether it used at least wedgeBusyShare of a core
// over the window, and how it says so in a log line and a cause.
func (d *Driver) busyNow(srv *server, now time.Time) (busy bool, note string) {
	d.sampleCPU(srv, now)
	share, over, ok := srv.health.cpuShare()
	if !ok {
		return false, ""
	}
	return share >= wedgeBusyShare, fmt.Sprintf("cpu %.0f%% over the last %s", share*100, over.Round(time.Second))
}

func (d *Driver) measureCPU(pid int) (time.Duration, bool) {
	if d.cpuOf != nil {
		return d.cpuOf(pid)
	}
	return processCPU(pid)
}

// withCPU is a test seam.
func withCPU(f func(pid int) (time.Duration, bool)) Option {
	return func(d *Driver) { d.cpuOf = f }
}

// parsePsTime reads the CPU time `ps -o time` prints: [[DD-]HH:]MM:SS with an
// optional fraction of a second, as on Linux and macOS.
func parsePsTime(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	var days int64
	if d, rest, ok := strings.Cut(s, "-"); ok {
		n, err := strconv.ParseInt(d, 10, 64)
		if err != nil {
			return 0, false
		}
		days, s = n, rest
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	var total time.Duration
	for i, p := range parts {
		last := i == len(parts)-1
		if last {
			f, err := strconv.ParseFloat(p, 64)
			if err != nil || f < 0 {
				return 0, false
			}
			total += time.Duration(f * float64(time.Second))
			continue
		}
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil || n < 0 {
			return 0, false
		}
		// Two parts are MM:SS, three are HH:MM:SS.
		unit := time.Minute
		if len(parts) == 3 && i == 0 {
			unit = time.Hour
		}
		total += time.Duration(n) * unit
	}
	return total + time.Duration(days)*24*time.Hour, true
}
