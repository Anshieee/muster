package service

import (
	"log"
	"strconv"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/humanproof"
)

// The create side of the input audit — muster #743.
//
// A create's initial prompt is audited exactly as an input is (#330): what this
// machine accepted, who authenticated, whether the call was a person's own turn,
// and a hash of the text. An input has a session id and no key; a create has no
// session id yet and an Idempotency-Key the caller must supply. That key is both
// what a create's human proof is bound to (its target) and what makes a create
// replayable — and it is the replay that the first cut of #743 got wrong.
//
// Three things a create can do that an input cannot, and what this file does
// about each:
//
//  1. The driver may deliver the prompt and THEN fail (a runtime whose opening
//     message "may still arrive"). The input path answers that with a two-phase
//     record — pending, synced, before the delivery, finished after. A create
//     must do the same or the delivery is simply unwritten (finding 2).
//
//  2. The same Idempotency-Key may arrive twice. The driver replays its answer
//     and hands nothing over the second time, so the second call must not record
//     the new text as delivered — the first cut recorded whatever text the retry
//     carried, under the key (findings 1 and 3). A claim, taken once per key, is
//     what makes the record follow the DELIVERY rather than the key.
//
//  3. The key's memory can lapse (a TTL or a restart) so a reused key starts a
//     NEW session and delivers again. That delivery must be recorded too, under
//     its own id — the deterministic per-key id is a convenience for the common
//     replay, not a claim that a key means one record forever (finding 4).
//
// A claim is taken immediately before the driver is asked to create: it writes a
// pending, synced record (unless the key's exact create was already judged, when
// its record is folded) and it judges (and so spends) the proof, so neither may
// happen for a request this machine was always going to refuse. The driver's
// answer settles it, and the driver's own "was this a replay" bit decides whether
// the pending record is completed or dropped.

// createSettle is how a claim's record is settled once the driver has answered.
type createSettle int

const (
	// settleCompleteOrDrop: this call pre-wrote a pending record under the key's
	// id and has no earlier record. A delivery completes it; a replay drops it
	// (nothing was handed over, so there is nothing to record).
	settleCompleteOrDrop createSettle = iota
	// settleReplayComplete: a record for this key's id already exists with the
	// SAME prompt hash. The claim reused that record's proof decision (so no
	// second proof is spent) and pre-wrote nothing. A replay completes that
	// record with this call's answer; a fresh session — the key's memory
	// lapsed — gets a new record under a fresh id.
	settleReplayComplete
	// settleFreshOnly: a record for this key's id exists but with a DIFFERENT
	// prompt hash (this call's proof is its own to judge, and the claim pre-wrote
	// its own pending record). A fresh delivery completes that record; a replay
	// drops it, since nothing was handed over.
	settleFreshOnly
)

// createClaim is what claimCreate reserved for a create, before the driver was
// asked to do anything.
type createClaim struct {
	id       string      // createRecordID(machine, key)
	rec      InputRecord // the record to write: proof decided, no session yet
	decision proofDecision
	settle   createSettle
}

// createRecord assembles a create's record from the facts this machine knows,
// then folds in the proof decision. A valid proof makes the prompt the person's
// own turn whatever the client holds — the same override an input gets — so a
// create is not the one hole a relay grant or a proof falls through (finding 6).
func createRecord(base InputRecord, p proofDecision) InputRecord {
	if p.Valid {
		base.HumanRelay = true
	}
	return base.withProof(p)
}

// decisionFromRecord recovers the proof decision already stored on a record, so
// a retry of the same create reuses it instead of judging a single-use proof a
// second time. The second Verify would refuse the spent id and record a valid
// turn as refused (finding 3).
func decisionFromRecord(r InputRecord) proofDecision {
	switch {
	case r.Via == inputViaProof:
		return proofDecision{Valid: true, Claims: humanproof.Claims{Person: r.Person, Iss: r.Issuer}}
	case r.ProofRefused != "":
		return proofDecision{Refused: r.ProofRefused}
	}
	return proofDecision{}
}

// claimCreate reserves this create's record before the driver is asked to do
// anything, and judges the proof at most once. For a brand-new key it has
// already written and synced the pending record on return, so a crash in the
// driver still leaves the delivery accounted for (finding 2).
//
// judge is called only when this call's proof has not already been decided for
// this key and prompt; a replay of the same create reuses the stored decision.
func (a *inputAuditStore) claimCreate(machine fleet.MachineId, key, hash string, at time.Time, base InputRecord, judge func() proofDecision) createClaim {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := createRecordID(machine, key)
	now := a.now()
	if at.IsZero() {
		at = now
	}
	if prev, ok := a.byID[id]; ok && prev.SHA256 == hash {
		// This exact create has been judged before. Reuse its decision; spend no
		// second proof. Nothing is pre-written: the key's record already exists,
		// and a replay folds into it (a lapse that delivers again writes a fresh
		// record once the answer is known — the one path that cannot be
		// pre-written, because the deterministic id is already taken).
		d := decisionFromRecord(*prev)
		return createClaim{id: id, rec: createRecord(base, d), decision: d, settle: settleReplayComplete}
	} else if ok {
		// The key was used before for different text. This call's proof is its
		// own to judge, and its delivery is its own to account for: pre-write a
		// pending record under a fresh id, exactly as a new key does. A replay
		// drops it (nothing was handed over).
		d := judge()
		rec := createRecord(base, d)
		rec.ID = a.nextIDLocked()
		rec.At = at.UTC()
		rec.Outcome = inputOutcomePending
		a.adoptLocked(rec)
		a.appendLocked(rec, true, now)
		a.pruneLocked(now)
		return createClaim{id: rec.ID, rec: rec, decision: d, settle: settleFreshOnly}
	}
	d := judge()
	rec := createRecord(base, d)
	rec.ID = id
	rec.At = at.UTC()
	rec.Outcome = inputOutcomePending
	a.adoptLocked(rec)
	a.appendLocked(rec, true, now)
	a.pruneLocked(now)
	return createClaim{id: id, rec: rec, decision: d, settle: settleCompleteOrDrop}
}

// settleCreate finishes a claim once the driver has answered. replayed is the
// driver's own answer that it had already done this create and handed nothing
// over — the fact the record must follow, not the key.
func (a *inputAuditStore) settleCreate(c createClaim, at time.Time, session, outcome string, replayed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	switch c.settle {
	case settleCompleteOrDrop:
		if replayed {
			a.forgetLocked(c.id)
			return
		}
		a.completeLocked(c.id, session, outcome, now)
	case settleReplayComplete:
		if !replayed {
			// The key's memory lapsed: a new session was started and delivered
			// the prompt again, so it gets its own record (finding 4).
			a.beginCreateLocked(c.rec, at, session, outcome, now)
			return
		}
		a.completeLocked(c.id, session, outcome, now)
	case settleFreshOnly:
		if replayed {
			a.forgetLocked(c.id) // nothing was handed over; nothing to record
			return
		}
		a.completeLocked(c.id, session, outcome, now)
	}
}

// completeLocked writes the final phase of a pending record, if it still exists
// (it may have been pruned or capped while the create was in flight).
func (a *inputAuditStore) completeLocked(id, session, outcome string, now time.Time) {
	r, ok := a.byID[id]
	if !ok {
		return
	}
	r.Session, r.Outcome = session, outcome
	a.appendLocked(*r, false, now)
}

// nextIDLocked mints a fresh record id, the same shape begin() uses for an
// input's records, so a create that is its own delivery never collides with the
// deterministic per-key id of a replay.
func (a *inputAuditStore) nextIDLocked() string {
	a.seq++
	return a.epoch + "-" + strconv.FormatInt(a.seq, 10)
}

// beginCreateLocked writes a create's record under a FRESH id, and synced: it is
// used only for the one delivery that cannot be pre-written — a key whose memory
// lapsed and that made a new session under an id the deterministic record already
// holds (finding 4).
func (a *inputAuditStore) beginCreateLocked(rec InputRecord, at time.Time, session, outcome string, now time.Time) {
	if at.IsZero() {
		at = now
	}
	rec.ID = a.nextIDLocked()
	rec.At = at.UTC()
	rec.Session, rec.Outcome = session, outcome
	a.adoptLocked(rec)
	a.appendLocked(rec, true, now)
	a.pruneLocked(now)
}

// forgetLocked removes a pending create record whose delivery turned out to be a
// replay, so nothing was handed over after all. When the log is on disk it is
// rewritten without the line, so a restart does not adopt it again.
func (a *inputAuditStore) forgetLocked(id string) {
	if _, ok := a.byID[id]; !ok {
		return
	}
	delete(a.byID, id)
	for i, r := range a.recs {
		if r.ID == id {
			a.recs = append(a.recs[:i], a.recs[i+1:]...)
			break
		}
	}
	if a.dir == "" {
		return
	}
	if err := a.rewriteLocked(); err != nil {
		log.Printf("input audit: could not drop a replayed create record %s: %v", id, err)
	}
}
