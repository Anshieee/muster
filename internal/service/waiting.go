package service

// Messages that wait for a session's next turn — muster #749. See
// docs/adr/749-a-waiting-message-joins-the-next-turn.md and api-http.md §3.3.
//
// # A second queue, not a kind of hold
//
// A waiting message is kept like a deferred send (holds.go) and has the same
// rules — persisted, expiring, cancellable, following a rename — but it lives in
// a queue and a file of its own. That is what keeps it from ever holding back an
// ordinary send, whose order is judged by the hold queue alone; and it is what
// keeps an older build, which would not know the difference, from releasing one
// as an ordinary send after a downgrade.
//
// # The service does not write it
//
// It hands the labelled message to the driver (driver.NextTurnDeliverer), which
// delivers it inside a turn that something else starts, and reports how it
// ended. Nothing here reads a screen or asks whether the session is idle.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf16"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// waitingStateName is this queue's document in the state directory.
const waitingStateName = "waiting"

// The values of a send's `turn` field.
const (
	turnStart = "start"
	turnNext  = "next"
)

// waitingReason is what a waiting message's receipt says.
const waitingReason = "waiting for the session's next turn: it is delivered inside a turn that something else starts, " +
	"and never starts one"

// waitingEndedFor is how long an ended waiting message stays listed, so its
// sender can read how it ended.
const waitingEndedFor = 24 * time.Hour

// waitingMaxEnded bounds the ended list, oldest dropped first.
const waitingMaxEnded = 500

// waitingExpiryGrace is how long past its expiry a message the driver has
// already taken is given to report before it is ended `unknown`.
const waitingExpiryGrace = time.Minute

// endedHold is a waiting message that ended, without its text.
type endedHold struct {
	Principal string     `json:"principal,omitempty"`
	EndedAt   time.Time  `json:"endedAt"`
	Hold      fleet.Hold `json:"hold"`
}

func newWaitingStore() *holdStore {
	hs := newHoldStore()
	hs.name = waitingStateName
	return hs
}

// noteEnded records how a waiting message ended.
func (hs *holdStore) noteEnded(e endedHold) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.ended = append(hs.ended, e)
	hs.pruneEndedLocked()
	hs.saveLocked()
}

func (hs *holdStore) pruneEndedLocked() {
	now := hs.now()
	hs.ended = slices.DeleteFunc(hs.ended, func(e endedHold) bool { return now.Sub(e.EndedAt) > waitingEndedFor })
	if n := len(hs.ended) - waitingMaxEnded; n > 0 {
		hs.ended = slices.Delete(hs.ended, 0, n)
	}
}

// endedOf lists the ended messages principal sent to session.
func (hs *holdStore) endedOf(session, principal string) []fleet.Hold {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.pruneEndedLocked()
	var out []fleet.Hold
	for _, e := range hs.ended {
		if e.Hold.Ref.ID == session && e.Principal == principal {
			out = append(out, e.Hold)
		}
	}
	return out
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

func waitingTooLong(n, limit int) string {
	return fmt.Sprintf("a message that waits for the next turn may be at most %d characters with its sender's line "+
		"on this session, and this one is %d: nothing was delivered or kept", limit, n)
}

// storeOf is the queue a record lives in.
func (s *Service) storeOf(h holdRecord) *holdStore {
	if h.Turn == turnNext {
		return s.waiting
	}
	return s.holds
}

// settled is called for every record that leaves a queue: a waiting message
// keeps its ending for its sender to read.
func (s *Service) settled(h holdRecord, state string, outcome fleet.Outcome, reason string) {
	if h.Turn != turnNext {
		return
	}
	w := holdWire(s.self, h, 0)
	w.State, w.Outcome, w.Reason = state, outcome, reason
	s.waiting.noteEnded(endedHold{Principal: h.Principal, EndedAt: s.waiting.now(), Hold: w})
}

// openWaiting reports whether any message is waiting.
func (s *Service) openWaiting() bool {
	s.waiting.mu.Lock()
	defer s.waiting.mu.Unlock()
	return len(s.waiting.recs) > 0
}

// nextTurnCheck says whether session can take a waiting message of this length
// now. A refusal is the receipt's reason; the error is a failure to answer.
func (s *Service) nextTurnCheck(ctx context.Context, d driver.Driver, ref fleet.SessionRef, block string) (refusal string, err error) {
	nd, ok := d.(driver.NextTurnDeliverer)
	if !ok || !d.Capabilities().DeliversNextTurn {
		return "", driver.ErrUnsupported
	}
	maxChars, refusal, err := nd.NextTurnCheck(ctx, ref)
	if err != nil || refusal != "" {
		return refusal, err
	}
	if n := utf16Len(block); maxChars > 0 && n > maxChars {
		return waitingTooLong(n, maxChars), nil
	}
	return "", nil
}

// passWaiting makes one pass over the waiting messages: what has ended is
// finished, what has expired is withdrawn, and the rest is staged with its
// session's driver, oldest first.
func (s *Service) passWaiting() {
	for _, session := range s.waiting.sessions() {
		s.waitMu.Lock()
		s.passWaitingSession(session)
		s.waitMu.Unlock()
	}
}

// passWaitingSession runs under waitMu, which a cancel and a close take too:
// a message withdrawn there is not staged again here.
func (s *Service) passWaitingSession(session string) {
	req := fleet.Request{}
	ctx := driver.WithPassReason(context.Background(), driver.PassHold)
	var (
		nd      driver.NextTurnDeliverer
		ref     = fleet.SessionRef{Machine: s.self, ID: session}
		results map[string]driver.NextTurnResult
		// gone and unsure are what the one poll of the session said about it.
		gone, unsure bool
		// blocked stops staging once one message could not be: staging a later
		// one first would deliver it first.
		blocked bool
	)
	for _, h := range s.waiting.queueOf(session) {
		if !s.hasLocalDriver(h.Runtime) {
			return
		}
		// A numbered message stays with the session it was addressed to,
		// whatever that session is now called.
		if h.TargetHandle != "" {
			next, ok := s.followWaitingTarget(ctx, req, h)
			if !ok {
				continue
			}
			h = next
		}
		d, _, _, resErr := s.resolveSessionDriver(ctx, req, s.self, h.Session, h.Runtime, 0)
		if resErr != nil {
			return
		}
		callCtx, cancel := context.WithTimeout(ctx, effectiveDeadline(d.Capabilities().DeadlineMs, 0))
		func() {
			defer cancel()
			deliverer, ok := d.(driver.NextTurnDeliverer)
			if !ok {
				s.endHold(h, fleet.HoldRefused, fleet.OutcomeRefused, "this session's runtime cannot deliver a waiting message")
				return
			}
			nd = deliverer
			if results == nil {
				results = map[string]driver.NextTurnResult{}
				ended, err := nd.NextTurnPoll(callCtx, ref)
				gone = errors.Is(err, fleet.ErrNoSuchSession)
				unsure = err != nil && !gone
				for _, r := range ended {
					results[r.ID] = r
				}
			}
			if r, done := results[h.ID]; done {
				s.finishHold(h, fleet.HoldReleased, r.Outcome, r.Reason)
				nd.ForgetNextTurn(ref, h.ID)
				return
			}
			// A paced relaunch is closing and resuming the session: the message
			// waits for the new one (muster #714).
			if s.relaunch.markedID(session) {
				blocked = true
				return
			}
			if gone {
				// Already offered to a turn of a session that is now gone: it
				// may well have arrived, so it is not reported as never sent.
				if !nd.WithdrawNextTurn(ref, h.ID) {
					s.finishHold(h, fleet.HoldReleased, fleet.OutcomeUnknown,
						"the session ended while this message was being delivered; it may have reached it and is not sent again")
					nd.ForgetNextTurn(ref, h.ID)
					return
				}
				s.endGoneHold(h)
				return
			}
			if now := s.waiting.now(); !now.Before(h.ExpiresAt) {
				switch {
				case nd.WithdrawNextTurn(ref, h.ID):
					s.endHold(h, fleet.HoldExpired, "", "the message expired before the session had another turn; nothing was written")
				case now.Sub(h.ExpiresAt) > waitingExpiryGrace:
					s.finishHold(h, fleet.HoldReleased, fleet.OutcomeUnknown,
						"it was being delivered when it expired and its arrival could not be confirmed; it is not sent again")
					nd.ForgetNextTurn(ref, h.ID)
				}
				return
			}
			// A session that could not be looked at is not given anything, and
			// is not taken to be gone either.
			if blocked || unsure {
				return
			}
			err := nd.StageNextTurn(callCtx, ref, driver.NextTurnMessage{
				ID: h.ID, Seq: h.Seq, ExpiresAt: h.ExpiresAt, Delivery: h.Audit.ID,
				Text: driver.LabelledBlock(h.Text, h.From, h.Person, h.replyNumber()),
			})
			var ferr *fleet.Error
			switch {
			case err == nil:
			case errors.Is(err, fleet.ErrNoSuchSession):
				s.endGoneHold(h)
				blocked = true
			case errors.As(err, &ferr) && ferr.Kind == fleet.ErrorUnsupported:
				s.endHold(h, fleet.HoldRefused, fleet.OutcomeRefused, ferr.Message)
			default:
				blocked = true
			}
		}()
	}
}

// followWaitingTarget finds the session a numbered message was addressed to.
// ok is false when the message is not this pass's to stage: it ended, it moved,
// or the session cannot be verified right now.
func (s *Service) followWaitingTarget(ctx context.Context, req fleet.Request, h holdRecord) (holdRecord, bool) {
	creds := s.sessionCredentialStore()
	if creds == nil {
		return s.waiting.unbind(h, "session credentials are switched off, so this message carries no reply number"), true
	}
	target, ferr := s.resolveSender(ctx, req, h.TargetHandle, 0)
	switch {
	case ferr != nil && ferr.Reason == fleet.ReasonSenderClosed:
		s.endWaitingHold(h, "the session this was sent to has closed")
		return h, false
	case ferr != nil:
		return h, false
	case target.ID != h.Session:
		s.waiting.move(h.ID, target.ID)
		return h, false
	}
	if now, ok := creds.HandleOf(target.Runtime, target.ID); !ok || now != h.TargetHandle {
		return h, false
	}
	return h, true
}

// settleWaiting records what a session's driver already knows about its
// waiting messages, before a close takes that knowledge with it: one delivered
// since the last pass is reported as delivered, not as ended.
func (s *Service) settleWaiting(ctx context.Context, d driver.Driver, session string) {
	nd, ok := d.(driver.NextTurnDeliverer)
	if !ok {
		return
	}
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	queue := s.waiting.queueOf(session)
	if len(queue) == 0 {
		return
	}
	ref := fleet.SessionRef{Machine: s.self, ID: session}
	ended, _ := nd.NextTurnPoll(ctx, ref) // a session that cannot be seen is the close's to report
	for _, h := range queue {
		for _, r := range ended {
			if r.ID == h.ID {
				s.finishHold(h, fleet.HoldReleased, r.Outcome, r.Reason)
				nd.ForgetNextTurn(ref, h.ID)
			}
		}
	}
}

// endWaitingHold ends one waiting message because its session is over: withdrawn
// when it can be, and reported for what it is.
func (s *Service) endWaitingHold(h holdRecord, reason string) {
	ref := fleet.SessionRef{Machine: s.self, ID: h.Session}
	if d, _, _, resErr := s.resolveSessionDriver(context.Background(), fleet.Request{}, s.self, h.Session, h.Runtime, 0); resErr == nil {
		if nd, ok := d.(driver.NextTurnDeliverer); ok {
			nd.WithdrawNextTurn(ref, h.ID)
		}
	}
	s.endHold(h, fleet.HoldEnded, "", reason)
}

// endSessionWaiting ends every waiting message of a session closed through this
// service.
func (s *Service) endSessionWaiting(session string) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	for _, h := range s.waiting.queueOf(session) {
		s.endWaitingHold(h, "the session was closed")
	}
}

// cancelWaiting takes a waiting message back. found is false when it is no
// longer waiting; taken when the driver has already started to write it.
func (s *Service) cancelWaiting(ctx context.Context, id string) (rec holdRecord, found, taken bool) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	s.waiting.mu.Lock()
	r, ok := s.waiting.recs[id]
	if ok {
		rec = *r
	}
	s.waiting.mu.Unlock()
	if !ok {
		return holdRecord{}, false, false
	}
	d, _, _, resErr := s.resolveSessionDriver(ctx, fleet.Request{}, s.self, rec.Session, rec.Runtime, 0)
	if resErr == nil {
		if nd, ok := d.(driver.NextTurnDeliverer); ok &&
			!nd.WithdrawNextTurn(fleet.SessionRef{Machine: s.self, ID: rec.Session}, id) {
			return rec, true, true
		}
	}
	if _, ok := s.waiting.remove(id); !ok {
		return holdRecord{}, false, false
	}
	s.settled(rec, fleet.HoldCancelled, "", "cancelled by the sender")
	return rec, true, false
}
