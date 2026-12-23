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
// replayable.
//
// # The rule
//
// A record may say "proof" only if THIS call's own proof was judged for the text
// the driver says that session received. Once a record has a session id, that id
// never changes. Text that was handed over has a record.
//
// # One path for every create
//
// The claim, before the driver is asked: judge this call's proof and write this
// call's own pending record, synced, so a crash in the driver still leaves the
// delivery accounted for. The first create for a key takes the key's id
// (createRecordID); any later one takes a fresh id.
//
// The settle, after the driver answers:
//
//   - not a replay: this call's record gets the outcome, and the session if one
//     was made;
//   - a replay: nothing was handed over, so this call's record is dropped. The
//     one thing a replay can still do is give the key's record, if an earlier
//     call wrote it, the session that call did not learn.
//
// # The open create
//
// That last step, and reusing a spent proof, are both only for an exact repeat
// of the key's first create. openCreate holds that create's header hash for as
// long as the key has seen nothing but exact repeats of it and none has been
// seen to deliver. It is kept in memory only: after a restart neither happens.
//
// A repeat also needs the key's record to hold the same text and no session. Its
// proof is judged like any other; only when the verifier answers that the id is
// already spent does the repeat take the decision that first use produced, so an
// expired header stays expired.

// createClaim is what claimCreate wrote for a create, before the driver was
// asked to do anything.
type createClaim struct {
	id    string // this call's own pending record
	keyID string // createRecordID(machine, key)
}

// createRecord assembles a create's record from the facts this machine knows,
// then folds in the proof decision. A valid proof makes the prompt the person's
// own turn whatever the client holds — the same override an input gets — so a
// create is not the one hole a relay grant or a proof falls through.
func createRecord(base InputRecord, p proofDecision) InputRecord {
	if p.Valid {
		base.HumanRelay = true
	}
	return base.withProof(p)
}

// decisionFromRecord recovers the proof decision already stored on a record, so
// a retry of the same create reuses it instead of judging a single-use proof a
// second time. The second Verify would refuse the spent id and record a valid
// turn as refused.
func decisionFromRecord(r InputRecord) proofDecision {
	switch {
	case r.Via == inputViaProof:
		return proofDecision{Valid: true, Claims: humanproof.Claims{Person: r.Person, Iss: r.Issuer}}
	case r.ProofRefused != "":
		return proofDecision{Refused: r.ProofRefused}
	}
	return proofDecision{}
}

// claimCreate judges this call's proof and writes its pending record, before the
// driver is asked to do anything.
func (a *inputAuditStore) claimCreate(machine fleet.MachineId, key, hash, headerHash string, at time.Time, base InputRecord, judge func() proofDecision) createClaim {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if at.IsZero() {
		at = now
	}
	keyID := createRecordID(machine, key)
	prev, known := a.byID[keyID]
	header, open := a.openCreate[keyID]
	repeat := open && header == headerHash && prev.SHA256 == hash && prev.Session == ""

	d := judge()
	if repeat && d.Refused == humanproof.CodeReplayed {
		d = decisionFromRecord(*prev)
	}
	rec := createRecord(base, d)
	rec.ID = keyID
	if known {
		rec.ID = a.nextIDLocked()
	}
	rec.At = at.UTC()
	rec.Outcome = inputOutcomePending

	switch {
	case !known:
		a.openCreate[keyID] = headerHash
	case !repeat:
		delete(a.openCreate, keyID)
	}
	a.adoptLocked(rec)
	a.appendLocked(rec, true, now)
	a.pruneLocked(now)
	return createClaim{id: rec.ID, keyID: keyID}
}

// settleCreate finishes a claim once the driver has answered. replayed means the
// driver handed nothing over; replayedPromptHash is then the text the session it
// answered with was first given (empty when that create carried no prompt).
func (a *inputAuditStore) settleCreate(c createClaim, session, outcome, replayedPromptHash string, replayed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if !replayed {
		if r, ok := a.byID[c.id]; ok && r.Session != "" && r.Session != session {
			// A replay gave this call's record another session while this call
			// was still in the driver. What this call did gets its own record.
			own := *r
			own.ID, own.Session, own.Outcome = a.nextIDLocked(), session, outcome
			a.adoptLocked(own)
			a.appendLocked(own, true, now)
			a.pruneLocked(now)
		} else {
			a.completeLocked(c.id, session, outcome, now)
		}
		if session != "" {
			// Delivered: the open create's header proves nothing further.
			delete(a.openCreate, c.keyID)
		}
		return
	}
	// Only an earlier claim's record: a call whose own claim is the key's record
	// delivered nothing, so it has nothing to complete.
	if _, open := a.openCreate[c.keyID]; open && c.id != c.keyID && a.byID[c.keyID].SHA256 == replayedPromptHash {
		a.completeLocked(c.keyID, session, outcome, now)
	}
	a.forgetLocked(c.id)
}

// completeLocked writes the final phase of a pending record, if it still exists
// (it may have been pruned or capped while the create was in flight). Once a
// record has a session id, that id never changes: a later, slower settle that
// names a different session (or none) must not blank or replace it.
func (a *inputAuditStore) completeLocked(id, session, outcome string, now time.Time) {
	r, ok := a.byID[id]
	if !ok {
		return
	}
	if r.Session != "" && session != r.Session {
		return
	}
	r.Session, r.Outcome = session, outcome
	a.appendLocked(*r, false, now)
}

// nextIDLocked mints a fresh record id, the same shape begin() uses for an
// input's records, so a later create for a key never collides with the key's own
// record.
func (a *inputAuditStore) nextIDLocked() string {
	a.seq++
	return a.epoch + "-" + strconv.FormatInt(a.seq, 10)
}

// forgetLocked removes a create's record when nothing was handed over under it.
// When the log is on disk it is rewritten without the line, so a restart does
// not adopt it again.
func (a *inputAuditStore) forgetLocked(id string) {
	delete(a.openCreate, id)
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
