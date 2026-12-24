package opencode

import (
	"time"

	fleet "github.com/futurelastic/muster"
)

// How long a session has held its status (muster #733; session-abstraction §8).
//
// state.since is "the time the status was first observed to hold". The runtime
// reports no such time, so this driver keeps it, per session, on knownSession: it
// outlives the session's server, which a park stops and a revive or a
// replacement swaps.
//
//   - It moves when the status changes, never because the state was read again.
//   - A read that observed nothing (unknown) ends nothing: the status seen before
//     it keeps its time, and the unknown stretch has its own.
//   - A turn this driver started, or heard of, between two reads ends an idle
//     stretch even though no read saw the session working.
//   - It is memory only. After a restart it starts at the first observation,
//     except where a record supports an earlier time: a parked session's stop.
//
// A time that did not come from this instance's own observation is named in the
// state's evidence.

const (
	// sinceFromTurnEnd names a since taken from the newest message's completion.
	sinceFromTurnEnd = "when the newest turn ended, by the runtime's own record"
	// sinceFromPark names a since taken from the record of a park made before a
	// restart.
	sinceFromPark = "when the runtime's process was stopped, as recorded before this service restarted"
)

// sinceMemo is what one session's since is measured from. The zero value is
// "nothing observed yet". Guarded by Driver.mu, as the rest of knownSession is,
// and written only through refreshSeen.
type sinceMemo struct {
	// status is the last status observed, and at since when it has held.
	status fleet.Status
	at     time.Time
	// from names where at came from, when it was not an observation.
	from string
	// gap is the first of the reads that have observed nothing since the last one
	// that did; zero when the latest one did.
	gap time.Time
}

// stamp takes st as just observed and returns it with since set. at is the
// earliest time the observation supports the status from, which is used only when
// the status is new.
func (m *sinceMemo) stamp(st fleet.SessionState, now, at time.Time, from string) fleet.SessionState {
	if st.Status == fleet.StatusUnknown {
		if m.gap.IsZero() {
			m.gap = now
		}
		gap := m.gap
		st.Since = &gap
		return st
	}
	if m.status != st.Status || m.at.IsZero() {
		m.status, m.at, m.from = st.Status, at, from
	}
	m.gap = time.Time{}
	return m.put(st)
}

// put sets st's since from the memo, naming its source in the evidence.
func (m *sinceMemo) put(st fleet.SessionState) fleet.SessionState {
	since := m.at
	st.Since = &since
	if m.from != "" {
		st.Evidence += " (since: " + m.from + ")"
	}
	return st
}

// turnRan says a turn ran, or is about to: an idle stretch observed before it is
// over. Any other status is left to the next observation.
func (m *sinceMemo) turnRan() {
	if m.status == fleet.StatusIdle {
		*m = sinceMemo{}
	}
}

// turnEnded moves an idle stretch up to the end of a turn that finished after it
// was thought to have begun: a turn no read saw running.
func (m *sinceMemo) turnEnded(at, now time.Time) {
	if m.status != fleet.StatusIdle || !at.After(m.at) || at.After(now) {
		return
	}
	m.at, m.from = at, sinceFromTurnEnd
}

// stampSince records that session id was just observed in st, and returns st
// with since set.
func (d *Driver) stampSince(id string, st fleet.SessionState) fleet.SessionState {
	return d.stampSinceAt(id, st, time.Time{}, "")
}

// stampSinceAt is stampSince for an observation that supports the status from an
// earlier time than now: at, named from in the evidence. A zero at is now.
func (d *Driver) stampSinceAt(id string, st fleet.SessionState, at time.Time, from string) fleet.SessionState {
	now := d.clock()
	if at.IsZero() || at.After(now) {
		at, from = now, ""
	}
	known := false
	d.refreshSeen(id, func(k *knownSession) {
		known = true
		st = k.since.stamp(st, now, at, from)
	})
	if !known {
		// Forgotten meanwhile: there is no earlier observation to carry.
		st.Since = &at
	}
	return st
}

// heldSince sets st's since only if it is the status already being timed, and
// changes nothing: for a state that is not a fresh observation, such as a
// listing's last known one. Otherwise since stays absent, which is "not
// measured".
func (d *Driver) heldSince(id string, st fleet.SessionState) fleet.SessionState {
	k, ok := d.wasSeen(id)
	if !ok || k.since.status != st.Status || k.since.at.IsZero() {
		return st
	}
	return k.since.put(st)
}

// stampBusy stamps the state of a session the runtime has a turn in: asked is
// whether the runtime could say if that turn is stopped on an ask. When it could
// not, and the session was waiting on one, "working" is not evidence that it
// stopped waiting, so the wait keeps its time.
func (d *Driver) stampBusy(id string, st fleet.SessionState, asked bool) fleet.SessionState {
	if !asked {
		if k, ok := d.wasSeen(id); ok && k.since.status == fleet.StatusWaitingInput {
			return st
		}
	}
	return d.stampSince(id, st)
}

// endIdleStretch says a turn may have run in session id without a read seeing it.
func (d *Driver) endIdleStretch(id string) {
	d.refreshSeen(id, func(k *knownSession) { k.since.turnRan() })
}

// endWait says the ask session id was waiting on has been answered: a later one
// is a new wait, even if no read saw the session working in between.
func (d *Driver) endWait(id string) {
	d.refreshSeen(id, func(k *knownSession) {
		if k.since.status == fleet.StatusWaitingInput {
			k.since = sinceMemo{}
		}
	})
}
