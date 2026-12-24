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
// A record may say "proof" only if the proof was judged for the text its own
// call handed to the driver. Once a record has a session id, that id never
// changes. Text that was handed over has a record.
//
// # One path for every create
//
// The claim, before the driver is asked: judge this call's proof and write this
// call's own pending record, synced, so a crash in the driver still leaves the
// delivery accounted for. The first create for a key takes the key's id
// (createRecordID); any later one takes a fresh id.
//
// The settle, after the driver answers, touches this call's record and no other.
// A replay handed nothing over, so the record is dropped; anything else gets the
// outcome, and the session if one was made.
//
// So a create that failed or timed out after it may have delivered keeps a
// record with no session id, even when a retry later replays the session it
// made. A replay says which session the key has, not which call's text reached
// it: completing an earlier record from it has recorded sessions as proven that
// a create without a proof delivered. A missing session id is the better error.
//
// # A person's own retry
//
// A create that failed before delivering has spent its proof, so the verifier
// answers its exact retry "replayed". The retry takes the key's first decision
// in place of that answer, and only when all of this holds: it carries the same
// proof header and text, the key has not been seen to have a session since the
// first create (openCreate, in memory, so never across a restart), and the retry
// itself delivers with no earlier delivery seen. A replay stops later claims
// from being offered the decision, but does not take it from a retry already in
// the driver: that one may be the very call whose delivery was replayed. It
// cannot lend a proof: nobody without the exact header gets the decision, a call
// that hands nothing over keeps none of it, and an expired header is answered
// "expired", not "replayed". Until the driver answers, the record reads as the
// verifier judged it.

// createClaim is what claimCreate wrote for a create, before the driver was
// asked to do anything.
type createClaim struct {
	id    string // this call's own pending record
	keyID string // createRecordID(machine, key)
	// open is the key's openCreate entry as this claim found or made it (nil
	// when there was none). It outlives the map entry.
	open *openCreate
	// first is set for an exact repeat whose proof was answered "replayed": what
	// its record becomes if the call turns out to deliver.
	first *InputRecord
}

// openCreate is what is remembered of a key's first create while its decision
// may still be taken by an exact repeat.
type openCreate struct {
	header string // hash of the proof header the first create carried
	// delivered is set once a claim holding this entry is seen to deliver.
	delivered bool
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
	c := createClaim{keyID: createRecordID(machine, key)}
	c.id = c.keyID
	prev, known := a.byID[c.keyID]
	if known {
		c.id = a.nextIDLocked()
	}
	stamp := func(d proofDecision) InputRecord {
		rec := createRecord(base, d)
		rec.ID, rec.At, rec.Outcome = c.id, at.UTC(), inputOutcomePending
		return rec
	}

	d := judge()
	c.open = a.openCreate[c.keyID]
	if c.open != nil && c.open.header == headerHash && prev.SHA256 == hash && d.Refused == humanproof.CodeReplayed {
		first := stamp(decisionFromRecord(*prev))
		c.first = &first
	}
	if !known {
		c.open = &openCreate{header: headerHash}
		a.openCreate[c.keyID] = c.open
	}
	rec := stamp(d)
	a.adoptLocked(rec)
	a.appendLocked(rec, true, now)
	a.pruneLocked(now)
	return c
}

// settleCreate finishes a claim once the driver has answered. replayed means the
// driver handed nothing over.
func (a *inputAuditStore) settleCreate(c createClaim, session, outcome string, replayed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if replayed || session != "" {
		// The key has a session now: its first decision is offered no more.
		delete(a.openCreate, c.keyID)
	}
	if replayed {
		a.forgetLocked(c.id)
		return
	}
	r, ok := a.byID[c.id]
	if !ok {
		return // pruned or capped while in flight; nothing to complete
	}
	if session != "" && c.open != nil {
		if c.first != nil && !c.open.delivered {
			*r = *c.first
		}
		c.open.delivered = true
	}
	r.Session, r.Outcome = session, outcome
	a.appendLocked(*r, false, a.now())
}

// dropClaim removes the record of a call that asked the runtime for nothing and
// so says nothing about the key: a repeat that could not settle an earlier call
// (muster #757). The key's first decision stays on offer, because the key may
// still have no session.
//
// A claim holding the key's first record also holds that decision: a first call
// that was overtaken and only waited. Its record stays, settled as an error.
func (a *inputAuditStore) dropClaim(c createClaim) {
	if c.id == c.keyID {
		a.settleCreate(c, "", inputOutcomeError, false)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.forgetLocked(c.id)
}

// refuseClaim removes the record of a call refused because its key was first
// used with another body (muster #758): nothing was handed over, so there is
// nothing to account for. Unlike a replay it says nothing about the key's
// session, so the first create's decision stays on offer to its exact retry;
// only an entry this very claim opened goes with it.
func (a *inputAuditStore) refuseClaim(c createClaim) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c.id == c.keyID && a.openCreate[c.keyID] == c.open {
		delete(a.openCreate, c.keyID)
	}
	a.forgetLocked(c.id)
}

// nextIDLocked mints a fresh record id, the same shape begin() uses for an
// input's records, so a later create for a key never collides with the key's own
// record.
func (a *inputAuditStore) nextIDLocked() string {
	a.seq++
	return a.epoch + "-" + strconv.FormatInt(a.seq, 10)
}

// forgetLocked removes a create's record when nothing was handed over under it.
// A log on disk gets a drop line, so a restart does not adopt the record again.
// The line is not synced, as no line that settles a call is: a machine that dies
// before the next synced append reads the record back as unknown, with no
// session, which is how a create that died in the driver reads.
func (a *inputAuditStore) forgetLocked(id string) {
	if !a.removeLocked(id) || a.dir == "" {
		return
	}
	err := a.writeLocked(inputAuditLine{Drop: id}, false)
	if err == nil {
		return
	}
	// The record should not come back: with no drop line, rewrite the file
	// without it. While the log stays closed that waits like a compaction
	// (#782), and after close there is no rewrite at all. The record is gone
	// from reads either way. Its pending line stays in the file until a later
	// rewrite leaves it out; if none happens before the process ends, the next
	// start reads it as unknown with no session.
	ran, rerr := a.rewriteUnlessHeldLocked(a.now())
	switch {
	case !ran:
		log.Printf("input audit: a replayed create record %s is still in the log: %v", id, err)
	case rerr != nil:
		log.Printf("input audit: could not drop a replayed create record %s: %v; %v", id, err, rerr)
	}
}
