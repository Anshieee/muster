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
// # The rule every branch below follows
//
// A record may say "proof" only if THIS call's own proof was judged for the text
// the driver says that session received. Once a record has a session id, that id
// never changes. Three facts make that checkable:
//
//   - the hash of the text this call carries (what it claims to have delivered);
//   - the hash of the header this call carried, kept in memory the moment the
//     proof is judged for a record (the proof's own target);
//   - the driver's ReplayedPromptHash — the text the key's session was FIRST
//     given — so a replay, which hands over nothing, cannot attach this call's
//     prompt to a session that ran other text.
//
// So a claim reuses a stored decision only for the exact create it already
// judged (same text, same header, no session yet); every other path judges this
// call's own proof. And a settle completes the key's own record on a replay only
// when the driver's reported text agrees with it — never otherwise.
//
// # Three things a create can do that an input cannot
//
//  1. The driver may deliver the prompt and THEN fail. The claim pre-writes a
//     synced pending record before the driver runs, so a crash still leaves the
//     delivery accounted for.
//
//  2. The same key may arrive twice. The driver replays its answer and hands
//     nothing over, so the retry must not record its own text as delivered; the
//     ReplayedPromptHash check above is what prevents it.
//
//  3. The key's memory can lapse, so a reused key starts a NEW session and
//     delivers again. That delivery is written under its own id (the
//     deterministic per-key id already holds the earlier record).
//
// # Settling
//
// A claim is settled once, by the driver's answer. On a replay nothing was
// handed over: the key's own record is completed only if the driver's reported
// text matches it, and any fresh record this call pre-wrote is dropped. On a
// delivery the record this call pre-wrote is completed — or, when the claim
// reused the key's record instead of pre-writing, a fresh record is written for
// the new delivery. A delivery is never dropped for being a "replay of a key".

// createClaim is what claimCreate reserved for a create, before the driver was
// asked to do anything.
type createClaim struct {
	id    string // the record this call pre-wrote, or (on reuse) the key's record
	detID string // createRecordID(machine, key): the key's own record id
	rec   InputRecord
	// wrote is true when a pending record for THIS call was pre-written under
	// id. False only for a reuse, where the key's own record already exists and
	// a delivery it produces needs a fresh id of its own.
	wrote bool
	// supersedes is true when an earlier record for this key already named a
	// session. A failed retry then adds nothing (the earlier record stands); a
	// retry that delivers gets its own record.
	supersedes bool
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

// claimCreate reserves this create's record before the driver is asked to do
// anything. For a brand-new key it has already written and synced the pending
// record on return, so a crash in the driver still leaves the delivery accounted
// for. It judges this call's own proof at most once.
//
// The stored decision is reused only for the exact create already judged for
// this key, and only while that create has not been delivered to a session: the
// same text, the same proof header, no session yet. Anything else — a different
// text, a different (or new) proof header, or a record that already has a
// session — judges this call's own proof (finding 1).
func (a *inputAuditStore) claimCreate(machine fleet.MachineId, key, hash, headerHash string, at time.Time, base InputRecord, judge func() proofDecision) createClaim {
	a.mu.Lock()
	defer a.mu.Unlock()
	detID := createRecordID(machine, key)
	now := a.now()
	if at.IsZero() {
		at = now
	}
	if prev, ok := a.byID[detID]; ok {
		if prev.Session == "" && prev.SHA256 == hash && a.judgedHeader[detID] == headerHash {
			// The exact same create has been judged and has not been delivered
			// to a session. Reuse its decision; spend no second proof; write
			// nothing (a replay folds into the record that already exists).
			d := decisionFromRecord(*prev)
			return createClaim{id: detID, detID: detID, rec: createRecord(base, d)}
		}
		// This key's record cannot be reused: its create was already delivered
		// to a session (a lapse that delivers again is a NEW delivery), or the
		// text or proof header differs (this call's own proof must be judged).
		// Pre-write this call's own pending record under a fresh id — the
		// deterministic id is taken — so a crash in the driver still leaves the
		// delivery accounted for (finding 4c).
		return a.restateClaimLocked(detID, headerHash, at, base, judge, prev.Session != "", now)
	}
	d := judge()
	rec := createRecord(base, d)
	rec.ID = detID
	rec.At = at.UTC()
	rec.Outcome = inputOutcomePending
	a.adoptLocked(rec)
	a.appendLocked(rec, true, now)
	a.pruneLocked(now)
	a.noteJudgedLocked(detID, headerHash)
	return createClaim{id: detID, detID: detID, rec: rec, wrote: true}
}

// restateClaimLocked judges this call's own proof and pre-writes its pending
// record under a fresh id, for a key whose own record cannot be reused.
func (a *inputAuditStore) restateClaimLocked(detID, headerHash string, at time.Time, base InputRecord, judge func() proofDecision, supersedes bool, now time.Time) createClaim {
	d := judge()
	rec := createRecord(base, d)
	rec.ID = a.nextIDLocked()
	rec.At = at.UTC()
	rec.Outcome = inputOutcomePending
	a.adoptLocked(rec)
	a.appendLocked(rec, true, now)
	a.pruneLocked(now)
	a.noteJudgedLocked(rec.ID, headerHash)
	return createClaim{id: rec.ID, detID: detID, rec: rec, wrote: true, supersedes: supersedes}
}

// settleCreate finishes a claim once the driver has answered. replayed is the
// driver's own answer that it had already done this create and handed nothing
// over; replayedPromptHash is the text the answered session was first given
// (empty when that first create carried no prompt).
func (a *inputAuditStore) settleCreate(c createClaim, session, outcome, replayedPromptHash string, replayed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if replayed {
		// Nothing was handed over. The key's own record is completed only when
		// this call settled it (not a fresh pre-write) and the text the driver
		// says the session received is the text that record stands for, and the
		// session id agrees. Otherwise the replayed session ran other text.
		if c.id == c.detID {
			if r, ok := a.byID[c.detID]; ok &&
				r.SHA256 == replayedPromptHash &&
				(r.Session == "" || r.Session == session) {
				a.completeLocked(c.detID, session, outcome, now)
				return
			}
		}
		if c.wrote {
			a.forgetLocked(c.id) // nothing was handed over; nothing to record
		}
		return
	}
	if c.wrote {
		if outcome == inputOutcomeError && c.supersedes {
			// A failed retry of a key that already produced a session adds
			// nothing: the earlier record stands (finding 4b).
			a.forgetLocked(c.id)
			return
		}
		a.completeLocked(c.id, session, outcome, now)
		return
	}
	// The key's own record holds an earlier, undelivered create; this call
	// delivered the text to a NEW session (its memory lapsed), so it gets its
	// own record under a fresh id (finding 4).
	a.beginCreateLocked(c.rec, session, outcome, now)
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
// input's records, so a create that is its own delivery never collides with the
// deterministic per-key id of a replay.
func (a *inputAuditStore) nextIDLocked() string {
	a.seq++
	return a.epoch + "-" + strconv.FormatInt(a.seq, 10)
}

// beginCreateLocked writes a create's record under a FRESH id, and synced: it is
// used only for the one delivery that cannot be pre-written — a key whose record
// could not be reused (it had no session, or the text or proof differed) and
// that made a new session.
func (a *inputAuditStore) beginCreateLocked(rec InputRecord, session, outcome string, now time.Time) {
	rec.ID = a.nextIDLocked()
	rec.Session, rec.Outcome = session, outcome
	a.adoptLocked(rec)
	a.appendLocked(rec, true, now)
	a.pruneLocked(now)
}

// noteJudgedLocked remembers the hash of the proof header that was judged for a
// record, so an exact retry can reuse that decision instead of spending the
// proof again. In memory only: after a restart the same header is judged afresh.
func (a *inputAuditStore) noteJudgedLocked(id, headerHash string) {
	if a.judgedHeader == nil {
		a.judgedHeader = map[string]string{}
	}
	a.judgedHeader[id] = headerHash
}

// forgetLocked removes a pending create record whose delivery turned out to be a
// replay, so nothing was handed over after all. When the log is on disk it is
// rewritten without the line, so a restart does not adopt it again.
func (a *inputAuditStore) forgetLocked(id string) {
	delete(a.judgedHeader, id)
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
