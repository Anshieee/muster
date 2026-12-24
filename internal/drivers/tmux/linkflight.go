package tmux

import (
	"bufio"
	"io"
	"os"
	"sync"
	"time"
)

// A record read while the send that wrote an entry is still running (muster
// #738).
//
// The runtime can record a message before the send has checked which line it
// became. A read in between would have to answer `unknown`, and a client that
// follows the record by cursor never reads that entry again. So a page ends just
// before such an entry, and a session.record event says so once the send has
// finished. Only the send's own check attaches a sender: a second check at read
// time could name an entry that the first then refuses.

// linkHoldLimit bounds how long pages end before such an entry, from the first
// read that meets it: a message can wait far longer than this for its turn, with
// no line to hold yet. A send still not finished then is not going to prove
// anything soon, and the entry is served as the record stands. The send's own
// deadline bounds the flight itself.
const linkHoldLimit = 10 * time.Second

// linkFlight is one write whose send has not finished.
type linkFlight struct {
	id, conv, sha string
	// offset is where the conversation file ended when the link was made.
	offset  int64
	written time.Time
	// until and timer are the hold's bound. The first read that meets the entry
	// sets them, so a timer also says that somebody is owed an event.
	until time.Time
	timer *time.Timer
}

// linkFlights is the driver's writes in flight.
type linkFlights struct {
	mu     sync.Mutex
	open   map[string]*linkFlight
	served map[string]uint64 // by conversation: holds that have ended
}

// trackLink marks a write as in flight until settleLink. Called before the text
// is written. A write whose conversation file is not known is not tracked: its
// send has nothing to prove it from either.
func (d *Driver) trackLink(w linkWrite) {
	if w.link.ID == "" || w.link.Conversation == "" || w.src.path == "" {
		return
	}
	d.flights.mu.Lock()
	defer d.flights.mu.Unlock()
	if d.flights.open == nil {
		d.flights.open = map[string]*linkFlight{}
	}
	d.flights.open[w.link.ID] = &linkFlight{
		id: w.link.ID, conv: w.link.Conversation, sha: w.link.TextSHA256,
		offset: w.src.offset, written: w.link.Written,
	}
}

// settleLink ends a write's flight: whatever the send could prove is on its link
// now. It announces a change when a read had been held for it.
func (d *Driver) settleLink(id string) {
	d.flights.mu.Lock()
	f := d.flights.open[id]
	delete(d.flights.open, id)
	held := f != nil && f.timer != nil
	if held {
		f.timer.Stop()
		if d.flights.served == nil {
			d.flights.served = map[string]uint64{}
		}
		d.flights.served[f.conv]++
	}
	d.flights.mu.Unlock()
	if held {
		d.watchHubFor().poke(f.conv)
	}
}

// holdsEnded counts the holds of a conversation that have ended, so the event
// stream can tell a record that did not grow but now reads differently.
func (d *Driver) holdsEnded(conv string) uint64 {
	d.flights.mu.Lock()
	defer d.flights.mu.Unlock()
	return d.flights.served[conv]
}

// inFlight is the writes still running into a conversation whose hold, if one
// has started, is within its bound.
func (d *Driver) inFlight(conv string) []linkFlight {
	d.flights.mu.Lock()
	defer d.flights.mu.Unlock()
	now := d.now()
	var out []linkFlight
	for _, f := range d.flights.open {
		if f.conv == conv && (f.timer == nil || now.Before(f.until)) {
			out = append(out, *f)
		}
	}
	return out
}

// armHold starts the bound of a held write. False means the send finished in the
// meantime, so there is nothing to hold for.
func (d *Driver) armHold(id string) bool {
	d.flights.mu.Lock()
	defer d.flights.mu.Unlock()
	f, ok := d.flights.open[id]
	if !ok {
		return false
	}
	if f.timer == nil {
		f.until = d.now().Add(linkHoldLimit)
		f.timer = time.AfterFunc(linkHoldLimit, func() { d.settleLink(id) })
	}
	return true
}

// linkHorizon is where a read of the first size bytes of a conversation file must
// stop: the start of the first line that is the entry of a write still in flight.
func (d *Driver) linkHorizon(path string, size int64) (int64, bool) {
	conv := conversationOfPath(path)
	flights := d.inFlight(conv)
	if len(flights) == 0 {
		return 0, false
	}
	from := flights[0].offset
	for _, f := range flights[1:] {
		from = min(from, f.offset)
	}
	if from >= size {
		return 0, false
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false // the read that asked will say so
	}
	defer f.Close()
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, size-from), 64<<10)
	for pos := from; ; {
		line, n, complete, _ := readBoundedLine(r, recordEntryLineLimit)
		if !complete {
			return 0, false
		}
		if line != nil {
			probe := &recLinks{probe: flights}
			classifyRecordLineQ(line, recScope{conv: conv, links: probe, ref: func(string) string { return "" }})
			if probe.hit != "" && d.armHold(probe.hit) {
				return pos, true
			}
		}
		pos += int64(n)
	}
}
