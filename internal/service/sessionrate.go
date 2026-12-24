package service

import (
	"strconv"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// The interim bound on messages between sessions — muster #639, until #750.
//
// Two sessions that answer each other wake each other without end, and every
// wake is a paid turn. Once a session is started with the messaging tool there
// is nothing else in this service to stop that, so the machine that owns the
// receiving session accepts only so many messages from sessions into it within
// an hour.
//
// It is deliberately the smallest thing that bounds the loop, and #750 replaces
// it: the count is in memory, so a restart starts it again; a message over the
// bound is refused, not kept for the receiver's next turn; nothing a person does
// clears it; and only a send made with a session's own credential is counted,
// since a send through a shared token cannot be tied to a session.

const (
	// sessionMessagesPerHour is how many messages from sessions one session
	// accepts within sessionRateWindow. It is above the 20 #750 proposes as its
	// default because a message over this bound is refused and lost to the
	// receiver, where #750 will keep it.
	sessionMessagesPerHour = 30
	sessionRateWindow      = time.Hour
)

// sessionRate counts, per receiving session, the messages from sessions that
// were let through within the last window. The zero value is ready to use.
type sessionRate struct {
	mu   sync.Mutex
	seen map[string][]time.Time
	// now is time.Now unless a test replaced it.
	now func() time.Time
}

// reserve counts one message into the session named by key and reports whether
// it is within the bound. release takes the count back, for a message that was
// not accepted after all; it is safe to call when ok is false.
func (s *sessionRate) reserve(key string) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	if s.seen == nil {
		s.seen = map[string][]time.Time{}
	}
	// Every key is swept, not only this one, so a session that is gone does not
	// keep its entry for as long as the service runs.
	cut := now.Add(-sessionRateWindow)
	for k, times := range s.seen {
		kept := times[:0]
		for _, t := range times {
			if t.After(cut) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(s.seen, k)
			continue
		}
		s.seen[k] = kept
	}
	if len(s.seen[key]) >= sessionMessagesPerHour {
		return func() {}, false
	}
	s.seen[key] = append(s.seen[key], now)
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		times := s.seen[key]
		for i := len(times) - 1; i >= 0; i-- {
			if times[i].Equal(now) {
				s.seen[key] = append(times[:i], times[i+1:]...)
				return
			}
		}
	}, true
}

// sessionRateKey names a receiving session for the count: by its credential's
// handle where it has one, which follows a rename, and by runtime and id
// otherwise.
func (svc *Service) sessionRateKey(runtime fleet.RuntimeId, id string) string {
	if handle, ok := svc.sessionCredentialStore().HandleOf(runtime, id); ok {
		return "h\x00" + handle
	}
	return "i\x00" + string(runtime) + "\x00" + id
}

// sessionRateRefusal is the reason a message over the bound is refused with.
func sessionRateRefusal() string {
	return "this session has been sent " + strconv.Itoa(sessionMessagesPerHour) +
		" messages by other sessions within the last hour, the most it accepts: nothing was delivered. " +
		"Try again later, or ask a person to write to it"
}
