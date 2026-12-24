package opencode

import (
	"context"
	"fmt"
	"time"

	fleet "github.com/futurelastic/muster"
)

// session.record on this driver's stream (muster #444): a session's record grew,
// said with a cursor and never content.
//
// # Where growth is noticed
//
// In the subscription, off the runtime's own bus, which pushes the change itself.
// Five events mean the record moved: message.updated, message.removed,
// message.part.updated, message.part.removed and message.part.delta — every one
// carries the session under properties.sessionID (read off a real 1.18.3 server's
// OpenAPI document). They are hints, not payloads: nothing about a message is
// decoded here, so a release that reshapes a part costs nothing.
//
// # The window
//
// The first hint for a session opens a window of recordWindow; further hints
// inside it add nothing; at its end one event is minted. So a model streaming
// tokens is one event per window, never one per token and never starved by a
// debounce that keeps being reset. Two events for one session are never closer
// than a window apart, and a client must not rely on the number.
//
// # The cursor
//
// What Record(since="") answers as `next` at the end of the window, read by
// recordHead, the same code Record runs. The runtime's record is read in the
// driver and discarded; only the cursor leaves. This cursor is deterministic (it
// is a position in the message list, with no clock in it), so an event whose
// cursor equals the last one this subscription sent for the session is dropped:
// a token streaming into a part that has not settled changes nothing a client
// could read, and a client told to pull would pull an empty page. The first window
// of a session in a subscription has no earlier cursor to compare with and is
// always sent.
//
// A session that is parked, gone or unreadable at the window's end produces no
// event: there is no cursor to give, and the next hint opens the next window.
//
// A read that panics is one that could not be read (muster #808). Nothing above a
// timer's goroutine would recover it, so it is recovered here, and the service and
// the subscription go on.

// recordWindow is the longest a session's growth waits to be said. It is short
// enough that a viewer follows a live session, and long enough that a burst of
// part updates is one read.
const recordWindow = 250 * time.Millisecond

// recordWindowMax is the longest the window grows to while the runtime's reads take
// longer than it (muster #562): a slow runtime is asked less often, not more.
const recordWindowMax = 5 * time.Second

// recordGrew opens a session's window if none is open. While the read a window
// ended in is still in flight it opens nothing: it notes that the record moved
// again, and the read's end opens the one window that says so.
func (s *subscription) recordGrew(ref fleet.SessionRef) {
	s.mu.Lock()
	t := s.track[ref.ID]
	if t == nil {
		t = &sessionTrack{}
		s.track[ref.ID] = t
	}
	if t.recordReading {
		t.recordDirty = true
		s.mu.Unlock()
		return
	}
	if t.recordArmed {
		s.mu.Unlock()
		return
	}
	t.recordArmed = true
	delay := t.recordDelay
	if delay < recordWindow {
		delay = recordWindow
	}
	s.mu.Unlock()
	time.AfterFunc(delay, func() { s.recordWindowEnd(ref) })
}

// recordWindowEnd closes a session's window: it mints the cursor and says so.
func (s *subscription) recordWindowEnd(ref fleet.SessionRef) {
	// At most one read per session is in flight (muster #562). The window is
	// disarmed and the read marked in one step, so a hint that arrives while the
	// runtime is being asked is held as dirty and opens the next window when the
	// read ends, rather than a window of its own whose read would overlap this one.
	s.mu.Lock()
	t := s.track[ref.ID]
	if t == nil {
		t = &sessionTrack{}
		s.track[ref.ID] = t
	}
	t.recordArmed = false
	t.recordReading = true
	s.mu.Unlock()

	began := time.Now()
	cursor, started, ok := s.readRecordHead(ref)

	s.mu.Lock()
	took := time.Since(began)
	t.recordReading = false
	// A read slower than the window backs the next window off to that long, up to a
	// ceiling; a quick one brings it back.
	switch {
	case took > recordWindow:
		t.recordDelay = took
		if t.recordDelay > recordWindowMax {
			t.recordDelay = recordWindowMax
		}
	default:
		t.recordDelay = 0
	}
	again := t.recordDirty && s.ctx.Err() == nil
	t.recordDirty = false
	send := false
	if ok && s.ctx.Err() == nil && t.recordLast != cursor {
		t.recordLast = cursor
		send = true
	}
	s.mu.Unlock()

	if send {
		s.push(fleet.Event{
			Machine: s.d.machine,
			Kind:    fleet.EventSessionRecord,
			Payload: fleet.SessionRecordPayload{Ref: ref, StartedAt: &started, Cursor: cursor},
		})
	}
	if again {
		s.recordGrew(ref)
	}
}

// readRecordHead is the read a window ends in. ok is false when there is no cursor
// to give: the session is parked, gone or unreadable, the read panicked, or the
// subscription ended.
func (s *subscription) readRecordHead(ref fleet.SessionRef) (cursor string, started time.Time, ok bool) {
	// muster #808: returning normally is what lets recordWindowEnd clear the
	// in-flight mark; a session left marked would never be read again.
	defer func() {
		if p := recover(); p != nil {
			s.d.sayPanic(fmt.Sprintf("the record read for session %s's event", ref.ID), p)
			cursor, started, ok = "", time.Time{}, false
		}
	}()
	if s.ctx.Err() != nil {
		return "", time.Time{}, false
	}
	if _, seen := s.d.wasSeen(ref.ID); !seen {
		return "", time.Time{}, false
	}
	ctx, cancel := context.WithTimeout(s.ctx, busReadTimeout)
	defer cancel()
	cursor, started, err := s.d.recordHead(ctx, ref)
	if err != nil || cursor == "" || s.ctx.Err() != nil {
		return "", time.Time{}, false
	}
	return cursor, started, true
}
