package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Bounding what the driver asks of one runtime (muster #562).
//
// A runtime that is slow to answer a message read must be asked LESS, not more:
// every caller that gives up and asks again adds a second whole-record
// serialisation to a process that is still doing the first (cancelling the
// driver's side does not stop the runtime's work). Two bounds, both applied in do
// and so to every request the driver makes of an engine except the /event stream,
// which is opened outside it:
//
//   - A read of a session's message list is shared. While one is in flight for a
//     path, a caller of the same path joins it instead of sending its own, and
//     each decodes the one answer into its own value. A caller's own deadline ends
//     only its wait, never the request, so the next caller joins rather than adds.
//   - At most engineMaxInflight requests of any kind are in flight to one runtime;
//     a caller past the cap waits for a place, bounded by its own context.
//
// # When a read may be joined
//
// Only a read that started after the last thing that could have changed the
// answer: the status cache's record generation moves on every bus event that says
// a record changed and on every write of the driver's own (statuscache.go), and a
// flight is joined only under the generation it started in. A caller that arrives
// after the generation moved is not handed an answer read before the change; it
// waits for the running read to end and shares ONE read started after it. So per
// path there is never more than one request running and one waiting to start,
// however fast the events come.

const (
	// engineMaxInflight is the most requests of one runtime in flight at once.
	engineMaxInflight = 16
	// engineFlightMax bounds one shared read. It is longer than any caller's own
	// bound, so the request is not what a caller's deadline cuts short, and is
	// the longest a request for a message list stays on a runtime.
	engineFlightMax = 30 * time.Second
)

// isMessageListPath reports whether path reads a session's whole message list (or
// a tail of it): /session/<id>/message, with or without a query, and not the
// route of one message under it.
func isMessageListPath(path string) bool {
	p := pathOnly(path)
	if !strings.HasPrefix(p, "/session/") || !strings.HasSuffix(p, "/message") {
		return false
	}
	return strings.Count(strings.TrimPrefix(p, "/"), "/") == 2
}

// msgFlight is one read of a message list on its way to every caller waiting on it.
type msgFlight struct {
	gen  uint64
	done chan struct{}
	raw  json.RawMessage
	err  error
}

// msgSlot is the reads of one path on one server: the one running, and the one
// that will start the moment it ends.
type msgSlot struct {
	cur, next *msgFlight
}

// joinMessageRead returns the flight a caller of path waits on, and whether this
// caller is the one that must start it (cur was empty).
func (c *statusCache) joinMessageRead(path string) (fl *msgFlight, start bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.msgSlots == nil {
		c.msgSlots = map[string]*msgSlot{}
	}
	s := c.msgSlots[path]
	if s == nil {
		s = &msgSlot{}
		c.msgSlots[path] = s
	}
	switch {
	case s.cur == nil:
		s.cur = &msgFlight{gen: c.recGen, done: make(chan struct{})}
		return s.cur, true
	case s.cur.gen == c.recGen:
		return s.cur, false
	case s.next != nil:
		// It starts after this caller arrived, which is all freshness asks.
		return s.next, false
	default:
		s.next = &msgFlight{done: make(chan struct{})}
		return s.next, false
	}
}

// endMessageRead empties the slot of fl and hands it to the flight waiting behind
// it, returning that flight when one has to be started. It does not announce
// anything: the caller closes fl.done AFTER this returns, so that a caller woken
// by the announcement finds the slot empty (or holding the read queued behind),
// never the finished read it was just handed (muster #681).
func (c *statusCache) endMessageRead(path string, fl *msgFlight) *msgFlight {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.msgSlots[path]
	if s == nil || s.cur != fl {
		return nil
	}
	s.cur = nil
	if s.next == nil {
		delete(c.msgSlots, path)
		return nil
	}
	s.cur, s.next = s.next, nil
	s.cur.gen = c.recGen
	return s.cur
}

// runMessageRead sends one shared read and then starts the one queued behind it.
func (d *Driver) runMessageRead(srv *server, path string, fl *msgFlight) {
	for fl != nil {
		fl.raw, fl.err = d.messageRead(srv, path)
		// Out of the slot first, announced second. The other order leaves a window
		// in which a caller still finds this finished read in its slot, joins it
		// under the unchanged record generation, and is handed an answer read
		// before it asked (muster #681).
		next := srv.status.endMessageRead(path, fl)
		close(fl.done)
		fl = next
	}
}

// messageRead is the request of one shared read, and on the 2.x line the
// translation of its answer.
//
// It runs on a goroutine of its own, so no caller's recovery covers it: a panic
// here would end the service (muster #808). It becomes the error every waiter on
// this read gets, and the slot is emptied as for any other failed read. The
// panic's value is logged, never answered: it can quote what was being read.
func (d *Driver) messageRead(srv *server, path string) (raw json.RawMessage, err error) {
	defer func() {
		if p := recover(); p != nil {
			d.sayPanic("the read of GET "+path, p)
			raw, err = nil, fmt.Errorf("opencode: the read of GET %s panicked; the service log has it", path)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), engineFlightMax)
	defer cancel()
	var answer json.RawMessage
	if err := d.exchangeBounded(ctx, srv, "GET", path, nil, &answer, false); err != nil {
		return nil, err
	}
	return answer, nil
}

// coalescedGet is do for a read of a message list.
func (d *Driver) coalescedGet(ctx context.Context, srv *server, path string, out any) error {
	started := time.Now()
	fl, start := srv.status.joinMessageRead(path)
	if start {
		go d.runMessageRead(srv, path, fl)
	}
	select {
	case <-fl.done:
	case <-ctx.Done():
		// The caller's own time ran out; the request goes on for whoever joins it.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && !errors.Is(context.Cause(ctx), context.Canceled) {
			d.noteTimeout(srv, time.Since(started))
		}
		return d.silent(ctx, fmt.Sprintf("no answer from the local opencode server: %v", ctx.Err()))
	}
	if fl.err != nil {
		return fl.err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(fl.raw, out); err != nil {
		return fmt.Errorf("opencode: decoding response from GET %s: %w", path, err)
	}
	return nil
}

// slots is the semaphore that caps requests in flight to this server.
func (s *server) slots() chan struct{} {
	s.slotOnce.Do(func() { s.slotCh = make(chan struct{}, engineMaxInflight) })
	return s.slotCh
}

// exchangeBounded is exchange under the per-runtime cap.
func (d *Driver) exchangeBounded(ctx context.Context, srv *server, method, path string, body, out any, note bool) error {
	slots := srv.slots()
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return d.silent(ctx, fmt.Sprintf("opencode: %s %s: waited for a place among the runtime's requests: %v", method, pathOnly(path), ctx.Err()))
	}
	return d.exchange(ctx, srv, method, path, body, out, note)
}
