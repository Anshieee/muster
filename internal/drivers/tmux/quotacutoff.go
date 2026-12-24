package tmux

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
)

// This file is #622. #621 settled the CREDENTIAL's block: one account is
// refusing work, and every session on it shares that fact. What it left open
// is which of those sessions the runtime actually refused. A block is a
// credential's; a refusal is a session's. Measured, the difference is not
// academic: 97 sessions read quota_blocked while only 2 had been refused.
//
// So a session now carries a CUT-OFF of its own — quotaCutOff — and its status
// is quota_blocked only while that cut-off is live. Every other session on a
// blocked credential keeps the status its own screen shows and carries the
// block as an annotation (QuotaBlock.CutOffAt and QuotaBlock.Lifted say which
// case a read is). The cut-off is what "a block clears only on a recorded
// answer" (#621) was always about: an entry here ends on its own later served
// answer, or on a send that starts after it, and on nothing else — in
// particular a working screen neither ends an entry nor creates one.

// quotaCutOff is this driver's memory that ONE session was refused by the
// runtime, and when.
//
// It is per session, not per credential, because the refusal is: two sessions
// on one credential can be refused minutes apart, and a send that ends one
// must not end the other. It is durable for exactly the reason the credential
// block is (#490, #621): a weekly limit has days to run and the service is
// deployed by restarting it. Only a record-dated cut-off (observed) is
// persisted; a screen-only one dies with the screen that showed it.
type quotaCutOff struct {
	// credential is the credential the session ran on, so a rename or a
	// recycled id cannot carry the entry onto a session that never refused.
	credential string
	// created is the session's own process start. An id is recyclable, so an
	// entry made for one session must not apply to a later session that
	// happens to hold the same id (§5.4's corroboration rule, as everywhere
	// else in this file).
	created time.Time
	// refusal is when the account refused this session: the record's own
	// timestamp when observed, otherwise when this driver first saw the
	// notice (#56's provenance split, per session).
	refusal time.Time
	// hint is the runtime's own words about when the limit lifts, best-effort
	// prose. Display only (see fleet.QuotaBlock).
	hint string
	// observed is true when refusal came from the runtime's own record rather
	// than from this driver's first sighting of the notice. Pinned to
	// fleet.SessionState.Evidence, never to a silent field.
	observed bool
	// endedAt is the newest moment a send that COUNTS started after this
	// cut-off: a turn the caller deliberately began is an attempt at the
	// account, so it ends the entry that says the session is still stopped
	// (comment 7, step 3). The entry lives on past this so the same old
	// refusal cannot re-create a cut-off a send already answered; live() is
	// what decides whether it still counts.
	endedAt time.Time
	// resetsAt is when this refusal's own words say the limit lifts, zero when
	// they carry no time (#623).
	resetsAt time.Time
	// conversation is the runtime's conversation this refusal was read from,
	// empty for a screen-only entry. With refusal it is what a resume's claim
	// is keyed on (#623, quotaresume.go), which outlives this entry.
	conversation string
}

// live reports whether a cut-off still counts: the refusal must be newer than
// the newest send that started after it. An entry at or before endedAt is
// history — the session may still be refused, but a send has been tried since,
// so the driver no longer holds it as stopped.
func (c *quotaCutOff) live() bool {
	return c != nil && c.refusal.After(c.endedAt)
}

// cutOffFor returns a copy of the cut-off remembered for id, or nil. A copy
// because the caller compares and might store a new one; the map is only ever
// mutated under d.mu.
func (d *Driver) cutOffFor(id string) *quotaCutOff {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.cutOffs[id]
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}

// setCutOff stores (or, with c nil, forgets) id's cut-off and persists it.
func (d *Driver) setCutOff(id string, c *quotaCutOff) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c == nil {
		delete(d.cutOffs, id)
		d.saveQuotaLocked()
		return
	}
	if d.cutOffs == nil {
		d.cutOffs = map[string]*quotaCutOff{}
	}
	cp := *c
	if cur := d.cutOffs[id]; cur != nil && cur.created.Equal(cp.created) && cur.endedAt.After(cp.endedAt) {
		// c was worked out from an entry read before this lock was taken, and a
		// send may have landed since (#623). A send never moves backwards.
		cp.endedAt = cur.endedAt
	}
	d.cutOffs[id] = &cp
	d.saveQuotaLocked()
}

// endCutOff records that a send that counts started at at for id: the newest
// such start ends whatever cut-off the session held. It does not delete the
// entry — see quotaCutOff.endedAt for why the memory must stay.
func (d *Driver) endCutOff(id string, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.cutOffs[id]
	if c == nil || !at.After(c.endedAt) {
		return
	}
	c.endedAt = at
	d.saveQuotaLocked()
}

// quotaRaiser names the one session whose notice gave an undated block its time
// (#715). Only that session's own record may move the time back: another
// session's record dates another refusal. The zero value is nobody.
type quotaRaiser struct {
	id string
	// created is the session's process start, so a later session holding the
	// same id is not the raiser (§5.4), as for quotaCutOff.created.
	created time.Time
}

// raiserOf is the quotaRaiser that names s.
func raiserOf(s fleet.Session) quotaRaiser {
	r := quotaRaiser{id: s.ID}
	if s.StartedAt != nil {
		r.created = *s.StartedAt
	}
	return r
}

// is reports whether both name the same session process. Nobody is never the
// same as anything, nobody included.
func (r quotaRaiser) is(o quotaRaiser) bool {
	return r.id != "" && r.id == o.id && r.created.Equal(o.created)
}

// moveCutOffLocked carries what is remembered under a session's id across a
// rename: its cut-off, and its claim on any block its notice raised (#715).
// Caller holds d.mu.
func (d *Driver) moveCutOffLocked(from, to string) {
	moved := false
	for _, a := range d.quotas {
		if a.raisedBy.id != "" && a.raisedBy.id == from {
			a.raisedBy.id = to
			moved = true
		}
	}
	if c, ok := d.cutOffs[from]; ok {
		delete(d.cutOffs, from)
		if d.cutOffs == nil {
			d.cutOffs = map[string]*quotaCutOff{}
		}
		d.cutOffs[to] = c
		moved = true
	}
	if moved {
		d.saveQuotaLocked()
	}
}

// clearCutOffLocked forgets id's cut-off. Caller holds d.mu.
func (d *Driver) clearCutOffLocked(id string) {
	if _, ok := d.cutOffs[id]; !ok {
		return
	}
	delete(d.cutOffs, id)
	d.saveQuotaLocked()
}

// pruneCutOffs drops entries whose session is gone from the machine or whose
// id now holds a different process. It reads the UNFILTERED rows: a cut-off is
// not something a caller's list filter should be able to forget.
func (d *Driver) pruneCutOffs(rows []paneRow) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.cutOffs) == 0 {
		return
	}
	created := make(map[string]time.Time, len(rows))
	for _, r := range rows {
		created[r.session] = r.created
	}
	changed := false
	for id, c := range d.cutOffs {
		got, ok := created[id]
		if !ok || !got.Equal(c.created) {
			delete(d.cutOffs, id)
			changed = true
		}
	}
	if changed {
		d.saveQuotaLocked()
	}
}

// cutOffRecord is what one session's own record said about it this read.
type cutOffRecord struct {
	// known is true when a usable record dates this session's newest entry as
	// either a served answer or a refusal. A record this driver cannot open,
	// or one that opens but holds no answer or refusal yet, is NOT known: the
	// screen is then the only evidence there is.
	known bool
	// refused, when known, is true when that newest entry is a usage-limit
	// refusal. A clean turn or any other kind of failure is positive proof the
	// account served this session, so it is not a cut-off.
	refused bool
	// at is the refusal's own timestamp, when refused.
	at time.Time
	// hint is the runtime's own reset words off that refusal, when it carried
	// any.
	hint string
	// resetsAt is the time those words name, zero when they name none (#623).
	resetsAt time.Time
	// conversation is whose record said it, when refused.
	conversation string
}

// readCutOffRecord reads one session's record the way the cut-off rule needs
// it: the newest entry, and whether it is a usage-limit refusal. A record that
// cannot be read is simply not known, never a guess.
func (d *Driver) readCutOffRecord(path string) cutOffRecord {
	var rec cutOffRecord
	f, v, usable := d.quotaProbe.latestAt(path)
	if !usable || v == recordUnavailable {
		return rec
	}
	rec.known = true
	if v == recordAPIError && f.category == "rate_limit" {
		rec.refused = true
		rec.at = f.at
		rec.hint = f.resetHintText()
		// The runtime names a record file after its conversation.
		rec.conversation = strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if at := resetsAtOf(f.text, f.at); at != nil {
			rec.resetsAt = *at
		}
	}
	return rec
}

// cutOffNext decides what this session's cut-off should be after one read,
// from the entry remembered for it (prev, may be nil) and what this read
// found: rec, whether its screen still shows a notice, and the moment that
// screen was first seen in its current form.
//
// It returns the entry to remember, which may be prev unchanged (nothing
// learned), a new entry, or nil (not cut off). It may return a non-live entry
// — one whose refusal a send has already answered — because the caller must
// keep that memory to stop the same old refusal from re-creating a cut-off;
// live() is what the caller applies before reporting anything.
func cutOffNext(prev *quotaCutOff, credential string, created time.Time, st fleet.SessionState,
	screenSince, now time.Time, rec cutOffRecord) *quotaCutOff {
	if rec.known {
		if rec.refused {
			// The record dates a refusal. It counts only when it is newer
			// than a send that already started: a send is the caller's
			// attempt at the account, so a refusal it predates is history.
			if prev != nil && !rec.at.After(prev.endedAt) {
				return prev
			}
			next := &quotaCutOff{
				credential: credential, created: created,
				refusal: rec.at, hint: rec.hint, resetsAt: rec.resetsAt, observed: true,
				conversation: rec.conversation,
			}
			if prev != nil {
				next.endedAt = prev.endedAt
				switch {
				case !prev.observed:
					// The previous entry was the screen's first sighting, only
					// an upper bound on the refusal. The record's own time is
					// authoritative for the same notice and replaces it even
					// when earlier (#621 ship-grade finding 4); keep the
					// screen's best-effort reset words only if the record
					// carried none.
					if next.hint == "" {
						next.hint = prev.hint
					}
				case prev.refusal.After(next.refusal):
					next.refusal, next.hint, next.observed = prev.refusal, prev.hint, prev.observed
					next.resetsAt, next.conversation = prev.resetsAt, prev.conversation
				default:
					if next.hint == "" {
						next.hint = prev.hint
					}
				}
			}
			return next
		}
		// The newest entry is an answer the account served, or a failure
		// that is not a usage limit: this session is not cut off.
		return nil
	}

	// No usable record dates anything. A cut-off the record dated before is
	// kept: the record grew or the store went away for a moment, and the
	// remembered refusal still stands.
	if prev != nil && prev.observed {
		return prev
	}
	// From here the only evidence is the screen, and a screen-only cut-off
	// lasts exactly as long as the notice does.
	if !noticeOnScreen(st) {
		return nil
	}
	if screenSince.IsZero() {
		screenSince = now
	}
	next := &quotaCutOff{
		credential: credential, created: created,
		refusal: screenSince, observed: false,
	}
	if q := st.Quota; q != nil {
		next.hint = q.ResetHint
	}
	if prev != nil {
		next.endedAt = prev.endedAt
		if prev.refusal.After(next.refusal) {
			next.refusal, next.hint = prev.refusal, prev.hint
		}
	}
	return next
}

// sameCutOff reports whether two entries say the same thing, so settleCutOffs
// only writes and persists on a real change. endedAt is compared: a send that
// ends an entry must not be written over by the next read.
func sameCutOff(a, b *quotaCutOff) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.credential == b.credential &&
		a.created.Equal(b.created) &&
		a.refusal.Equal(b.refusal) &&
		a.hint == b.hint &&
		a.observed == b.observed &&
		a.endedAt.Equal(b.endedAt) &&
		a.resetsAt.Equal(b.resetsAt) &&
		a.conversation == b.conversation
}

// settleCutOffs settles every session on one credential's own cut-off from
// this listing (#622), in place on the cutOffs map. It reports whether it read
// any record, so settleQuota can keep the probe's memo keyed to the records of
// the fleet as it is now.
//
// A session is read only when it has something to settle: an entry already, a
// notice on its screen, or a credential block in force. A quiet session on an
// unblocked credential reads nothing, the same discipline the credential's own
// settlement keeps.
func (d *Driver) settleCutOffs(credential string, sessions []fleet.Session, idx []int, now time.Time) bool {
	if len(idx) == 0 {
		return false
	}
	blocked := d.blockInForce(credential)
	read := false
	for _, i := range idx {
		s := sessions[i]
		if s.State.Status == fleet.StatusDead {
			continue
		}
		prev := d.cutOffFor(s.ID)
		if prev == nil && !blocked && !noticeOnScreen(s.State) {
			continue
		}
		var rec cutOffRecord
		if path, ok := d.quotaRecordPath(s); ok {
			read = true
			rec = d.readCutOffRecord(path)
		}
		created := time.Time{}
		if s.StartedAt != nil {
			created = *s.StartedAt
		}
		next := cutOffNext(prev, credential, created, s.State, d.screenSince(s.ID), now, rec)
		if sameCutOff(prev, next) {
			continue
		}
		d.setCutOff(s.ID, next)
	}
	return read
}

// cutOffVerdict is settleCutOffs' read-only twin for a one-session read
// (State, and the 201 a create is built from): it decides the same thing but
// stores nothing, because only List and Send change the map. It returns the
// LIVE entry for this session, or nil.
func (d *Driver) cutOffVerdict(ctx context.Context, st fleet.SessionState, r paneRow, blocked bool) *quotaCutOff {
	prev := d.cutOffFor(r.session)
	if prev == nil && !blocked && !noticeOnScreen(st) {
		return nil
	}
	var rec cutOffRecord
	if path, ok := d.quotaRecordPathFor(ctx, r); ok {
		rec = d.readCutOffRecord(path)
	}
	next := cutOffNext(prev, rowCredential(r), r.created, st, d.screenSince(r.session), d.now(), rec)
	if !next.live() {
		return nil
	}
	return next
}

// applyQuotaFacts is the single place a session's own cut-off and its
// credential's block become a status and a QuotaBlock, shared by List and
// State so a one-session read cannot disagree with a listing (#10, #622).
//
// The rule, in one sentence: a session's STATUS is quota_blocked only while
// its own cut-off is live; otherwise the session keeps the status its own
// screen shows and carries the credential's block as an annotation (or nothing
// if no block is in force).
func applyQuotaFacts(st fleet.SessionState, credential string, block *fleet.QuotaBlock, sinceObserved bool, cut *quotaCutOff) fleet.SessionState {
	if st.Status == fleet.StatusDead {
		st.Quota = nil
		return st
	}
	if cut == nil {
		// Not this session's own cut-off. A stale notice that classify turned
		// into quota_blocked is history here: the record showed it served, or
		// the notice is gone and nothing dates it.
		if st.Status == fleet.StatusQuotaBlocked {
			st.Status = fleet.StatusIdle
		}
		if block == nil {
			st.Quota = nil
			return st
		}
		b := *block
		b.Credential = credential
		b.CutOffAt = nil
		b.Lifted = false
		st.Quota = &b
		st.Evidence = accountBlockEvidence(b, sinceObserved)
		return st
	}

	// This session's own cut-off. An observation on the screen outranks the
	// remembered fact — a cut-off session seen working stays working (its work
	// is still real) — but everything else is the refusal.
	switch st.Status {
	case fleet.StatusWorking:
		// A session seen working is never shown a cut-off: its work is the
		// truth of the moment. With no block in force it carries no quota at
		// all — the plan's table, and the field comment on Lifted, both say a
		// working session carries the block only when one is in force (#622
		// finding 2). With a block in force it carries that block, without
		// cutOffAt or lifted.
		if block == nil {
			st.Quota = nil
			return st
		}
		b := *block
		b.Credential = credential
		b.CutOffAt = nil
		b.Lifted = false
		st.Quota = &b
		st.Evidence = accountBlockEvidence(b, sinceObserved)
		return st
	case fleet.StatusWaitingInput:
		// keep the observed status; the prompt or the draft is the truth of
		// the moment
	default:
		st.Status = fleet.StatusQuotaBlocked
	}

	// Start from a copy of the block in force, so its Cause survives a cut-off
	// session on a refused credential (#622 finding 3): building a fresh block
	// dropped credential-refused and could show the old limit's reset hint, a
	// reset that will never come. With no block in force, the cut-off's own
	// refusal dates the lifted block.
	var b fleet.QuotaBlock
	if block != nil {
		b = *block
		b.Credential = credential
	} else {
		b = fleet.QuotaBlock{Credential: credential, Since: cut.refusal}
	}
	// While a block is in force, since and resetHint are the account's: this
	// session's own words may be days old. They stand in only once the block
	// has lifted, or where a usage-limit block has none of its own. A
	// credential-refused block is not a usage limit and has no reset to report.
	if b.Cause != fleet.QuotaCauseCredentialRefused && (block == nil || b.ResetHint == "") {
		b.ResetHint = cut.hint
	}
	b.Lifted = block == nil
	if st.Status != fleet.StatusWorking {
		t := cut.refusal
		b.CutOffAt = &t
	}
	st.Quota = &b
	st.Evidence = cutOffEvidence(st, b, sinceObserved, cut)
	return st
}

// accountBlockEvidence is the sentence for a session that is NOT itself cut
// off but runs on a credential that is refusing work.
func accountBlockEvidence(b fleet.QuotaBlock, sinceObserved bool) string {
	if b.Cause == fleet.QuotaCauseCredentialRefused {
		return "the credential this session runs on was refused by the runtime " +
			"(a session on it stopped on the sign-in-required screen); this session's " +
			"own status is unchanged"
	}
	s := "the credential this session runs on is refusing work; this session's own status is unchanged"
	if sinceObserved {
		s += "; since is the runtime's own record of the refusal"
	} else {
		s += "; since is when this driver first observed the notice, not when the " +
			"refusal happened — the runtime's own record could not confirm it"
	}
	if b.ResetHint != "" {
		s += " (reported reset: " + b.ResetHint + ")"
	}
	return s
}

// cutOffEvidence is the sentence for a session that was itself cut off.
func cutOffEvidence(st fleet.SessionState, b fleet.QuotaBlock, sinceObserved bool, cut *quotaCutOff) string {
	var s strings.Builder
	when := cut.refusal.Format(time.RFC3339)
	switch {
	case st.Status == fleet.StatusWorking:
		s.WriteString("this session was refused at " + when + " but is working now")
	case cut.observed:
		s.WriteString("this session's own record shows it was cut off at " + when)
	default:
		s.WriteString("this session was cut off at " + when + ", when this driver first saw the notice")
	}
	if cut.hint != "" && cut.hint != b.ResetHint {
		s.WriteString(" (the refusal reported a reset at " + cut.hint + ")")
	}
	if b.Lifted {
		s.WriteString("; the credential is no longer refusing work, so the block is lifted")
		return s.String()
	}
	if sinceObserved {
		s.WriteString("; since is the runtime's own record of the refusal")
	} else {
		s.WriteString("; since is when this driver first observed the notice, not when the " +
			"refusal happened — the runtime's own record could not confirm it")
	}
	if b.ResetHint != "" {
		s.WriteString(" (reported reset: " + b.ResetHint + ")")
	}
	return s.String()
}

// sendEndsCutOff reports whether one send ends the sender's cut-off: a send the
// caller SUBMITTED with ordinary text, confirmed by the runtime as accepted.
// The test is deliberately the union of the two ways text is not an ordinary
// message (#622 review round 1): a session command (/rename, /rc,
// /remote-control) manages the session and produces no turn, and runtime syntax
// (any other slash command, or a ! shell line) is refused or is not a message —
// either way the runtime is not being asked to run the caller's words.
func sendEndsCutOff(text string, submit bool, outcome fleet.Outcome) bool {
	if !submit || (outcome != fleet.OutcomeQueued && outcome != fleet.OutcomeSubmitted) {
		return false
	}
	if isSessionCommand(text) {
		return false
	}
	if _, refused := refuseAsRuntimeSyntax(text, false); refused {
		return false
	}
	return true
}

// quotaPersistedCutOff is one session's cut-off as it is stored: what cannot be
// re-derived. Only observed entries are written; a screen-only one has no
// refusal to survive a restart with.
type quotaPersistedCutOff struct {
	Credential string `json:"credential,omitempty"`
	// Created is the session's process start, so a recycled id cannot revive
	// the entry (§5.4). Refusal and EndedAt are the two moments the live()
	// comparison needs, and neither can be re-derived from the record alone:
	// the record dates the refusal but not the send that ended it.
	Created   time.Time `json:"created"`
	Refusal   time.Time `json:"refusal"`
	EndedAt   time.Time `json:"endedAt,omitzero"`
	ResetHint string    `json:"resetHint,omitempty"`
	// ResetsAt and Conversation are a resume's (#623).
	ResetsAt     time.Time `json:"resetsAt,omitzero"`
	Conversation string    `json:"conversation,omitempty"`
}
