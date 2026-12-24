package service

// Who opened a session, decided by the create's own request (muster #612).

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/peerkey"
)

// maxMachineIDBytes bounds the machine id an acting session names.
const maxMachineIDBytes = 128

// actingSessionResult is what this service decided about a create's claim to act
// for a session. The zero value means the request made none.
type actingSessionResult struct {
	Session *fleet.ParentSession
	Dropped string
}

// resolveActingSession decides whether a request's acting-session claim is
// trusted, by resolveActing's rule and grant: a session named by a caller the
// operator trusts to name whom it acts for.
func (svc *Service) resolveActingSession(r *http.Request) actingSessionResult {
	raw, state := relayExtension(r, peerkey.ActingSessionHeader)
	switch state {
	case extensionAbsent:
		return actingSessionResult{}
	case extensionUnverified:
		return actingSessionResult{Dropped: "the " + peerkey.ActingSessionHeader + " header did not verify or is not one extension value"}
	}
	drop := func(reason string) actingSessionResult { return actingSessionResult{Dropped: reason} }
	var said fleet.ParentSession
	if json.Unmarshal([]byte(raw), &said) != nil {
		return drop("the claim is not a JSON object with machine, id and an optional startedAt")
	}
	if !plainValue(string(said.Machine), maxMachineIDBytes) || !plainValue(said.ID, maxSessionIDBytes) {
		return drop("the claim needs a machine of at most 128 bytes and an id of at most 512, without control characters")
	}
	p, ok := principalOf(r)
	if !ok {
		return drop("this machine has no principal table, so no caller holds the " + string(GrantActingPerson) + " grant")
	}
	if svc.relayedCall(r) && !svc.relayTrusted(r) {
		return drop("the request was relayed by " + p.Name + ", which is not a configured peer")
	}
	if !p.Allows(GrantActingPerson) {
		return drop("principal " + p.Name + " does not hold the " + string(GrantActingPerson) + " grant")
	}
	return actingSessionResult{Session: &said}
}

// createCaller is what a create's request says about who is opening the session.
type createCaller struct {
	openedBy *fleet.Opener
	parent   *fleet.ParentSession
	// acting and sender are what a create relayed to a peer forwards.
	acting *fleet.ParentSession
	sender senderFacts
}

// createCallerOf decides openedBy and parent. First match wins: an honoured
// acting person; an honoured acting session; the caller's kind, when it is a
// service or a channel; else unknown. parent is the acting session, so a person
// acting from a session gives both.
func (svc *Service) createCallerOf(r *http.Request) createCaller {
	session := svc.resolveActingSession(r)
	if session.Dropped != "" {
		p, _ := principalOf(r)
		log.Printf("audit: acting-session dropped actor=%q route=%s reason=%q",
			auditActor(callerFor(p, r).Principal), routeOf(r), session.Dropped)
	}
	out := createCaller{acting: session.Session, sender: svc.callerFacts(r)}
	if parent := session.Session; parent != nil {
		kept := *parent
		if kept.Machine == svc.self && kept.StartedAt == nil {
			kept.StartedAt = svc.history.startOf(kept.ID)
		}
		out.parent = &kept
	}
	switch person := actingOf(r).Person; {
	case person != nil:
		out.openedBy = &fleet.Opener{Kind: fleet.OpenerPerson, ID: person.ID, Issuer: person.Issuer}
	case out.parent != nil:
		out.openedBy = &fleet.Opener{Kind: fleet.OpenerSession, ID: out.parent.ID, Machine: out.parent.Machine}
	default:
		out.openedBy = &fleet.Opener{Kind: out.sender.Kind, ID: out.sender.Name, Machine: out.sender.Machine}
		if out.sender.Kind == fleet.OpenerUnknown {
			out.openedBy = &fleet.Opener{Kind: fleet.OpenerUnknown}
		}
	}
	return out
}

// nameOf is the name this service last saw the session of runtime and id under,
// "" when it holds no record of it.
func (h *historyStore) nameOf(rt fleet.RuntimeId, id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r, ok := h.seen[labelKey{rt, id}]; ok {
		return r.Name
	}
	return ""
}

// startOf is the start time of the one live session this service holds a record
// of under id, nil when there is none or more than one runtime has one.
func (h *historyStore) startOf(id string) *fleet.Timestamp {
	h.mu.Lock()
	defer h.mu.Unlock()
	var found *fleet.Timestamp
	n := 0
	for k, r := range h.seen {
		if k.id == id {
			found, n = r.StartedAt, n+1
		}
	}
	if n != 1 || found == nil {
		return nil
	}
	at := time.Time(*found)
	return &at
}

// knownNotAPerson reports the kinds a session's credential reads in full. The set
// is open: a kind a newer peer adds is not known to name no person.
func knownNotAPerson(k fleet.OpenerKind) bool {
	switch k {
	case fleet.OpenerSession, fleet.OpenerService, fleet.OpenerChannel, fleet.OpenerUnknown:
		return true
	}
	return false
}

// sessionView is a listing as a session's own credential reads it (muster #612):
// that a person opened a session, not which one, and the same of any kind it
// does not know. Text a session reads can drive it, and it has no need of the
// name. It works on a copy, after peers have answered, so it covers their rows
// too.
func sessionView(col fleet.Collection[fleet.Session]) fleet.Collection[fleet.Session] {
	items := col.Items()
	var out []fleet.Session
	for i, s := range items {
		if s.OpenedBy == nil || knownNotAPerson(s.OpenedBy.Kind) {
			continue
		}
		if out == nil {
			out = append(out, items...)
		}
		out[i].OpenedBy = &fleet.Opener{Kind: s.OpenedBy.Kind}
	}
	if out == nil {
		return col
	}
	view, err := fleet.NewCollection(out, col.Sources())
	if err != nil {
		return col // unreachable: col was built with these sources
	}
	if f := col.Feed(); f != nil {
		view = view.WithFeed(f.Cursor, f.Epoch)
	}
	return view
}
