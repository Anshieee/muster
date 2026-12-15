package tmux

// A session-wide hold while a lane send is unresolved (#586).
//
// # The hole
//
// The cross-path ledger (route.go) is keyed by the text of a delivery. That is
// right for the retry a caller is invited to make, and wrong for the NEXT
// message: a lane write that could not be confirmed may have just started a
// turn, and the lane is degraded for it, so a different text found no live lane,
// took the built-in path and typed keystrokes into a session that was starting
// a turn the other path may have caused. That window is exactly where a submit is
// lost, and one unanswered confirm became text stranded in the composer.
//
// # The rule
//
// An `auto` send that would be carried by the built-in path is refused, with
// nothing written, while any earlier lane write to the same session is still
// unresolved. "Refused", not "wait": a send holds the session's one composer
// lock and a caller's own deadline, and "send again later" is an answer a caller
// already knows how to act on.
//
// An earlier lane write stops being unresolved when
//
//   - the module now says confirmed (it arrived) or rejected (it did not);
//   - the session's own transcript proves it never arrived (#491), or
//   - laneUnresolvedHold has passed since it was written.
//
// The first two are the ledger's own look (answerFromLedger), reused as is, so
// this guard can never disagree with the same-text hold about whether a write
// arrived. The third is a time bound the same-text hold does not have: a hold on
// the SAME text exists to stop a double delivery and runs for strandedRetention,
// while this one exists only to keep the terminal from typing into a turn that is
// starting, and a turn that has not started two minutes after the write is not
// starting. Without a bound, a module that stays silent would make a session
// unreachable for half an hour for every text but one.
//
// Only an `auto` send is held. A caller who names the terminal has chosen the
// path; a forced module never reaches the built-in path.

import (
	"context"
	"fmt"
	"time"

	fleet "github.com/futurelastic/muster"
)

// laneUnresolvedHold bounds the session-wide hold, measured from the write.
const laneUnresolvedHold = 2 * time.Minute

const counterRouteRefusedLaneUnresolved = "route.refused.lane_unresolved"

// unresolvedLaneKeys returns the ledger keys of this session's module-lane
// writes that are young enough to still be starting a turn, oldest first.
func (d *Driver) unresolvedLaneKeys(id string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sweepUnconfirmedLocked()
	now := d.now()
	var keys []string
	for _, e := range d.unconfirmed[id] {
		if e.Module != "" && now.Sub(e.At) < laneUnresolvedHold {
			keys = append(keys, e.Key)
		}
	}
	return keys
}

// unresolvedLaneSend is the guard Send runs just before the built-in path
// carries an `auto` send. held=true carries the refusal; nothing was written.
func (d *Driver) unresolvedLaneSend(ctx context.Context, req fleet.Request, ref fleet.SessionRef, note *routeNote) (fleet.DeliveryReceipt, bool) {
	for _, key := range d.unresolvedLaneKeys(ref.ID) {
		// answerFromLedger looks again (module confirm, then the transcript) and
		// drops the entry when it is settled. Only the answer that says the write
		// is still unknown holds this send.
		r, held := d.answerFromLedger(ctx, req, ref, key)
		if !held || r.Outcome != fleet.OutcomeUnknown {
			continue
		}
		e, ok := d.unconfirmedFor(ref.ID, key)
		if !ok {
			continue
		}
		d.counters.incr(counterRouteRefusedLaneUnresolved)
		why := fmt.Sprintf("an earlier send to this session was written to delivery module %q's lane at %s and "+
			"could not be confirmed, so it may be starting a turn; typing into the session now could lose this "+
			"message's submit. Nothing was written. Send again in a moment (the hold ends when the lane write is "+
			"settled, or %s after it was written)", e.Module, e.At.UTC().Format(time.RFC3339), laneUnresolvedHold)
		// Nothing is carried by the built-in path, so this is not a fallback.
		note.path("an earlier lane send to this session is unresolved (written " + e.At.UTC().Format(time.RFC3339) + ")")
		if note != nil {
			note.fallback = false
		}
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: why}.Clearing().WithModule(e.Module), true
	}
	return fleet.DeliveryReceipt{}, false
}
