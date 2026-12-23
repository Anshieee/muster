package service

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"slices"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/state"
)

// Requests and replies — muster #638. See
// docs/adr/638-a-session-is-answered-by-request-number.md for the decisions;
// this file is the store, reply.go is the flow over it.
//
// # Two halves of one request
//
// A session's send records a request. The machine of the SENDING session keeps
// the outbound half: a random id, which exact session sent it (its credential
// record's handle, which survives a rename and a restart and ends on close) and
// where it went. The machine of the RECEIVING session keeps the inbound half:
// the short number that session answers by, and which machine and request it
// stands for. A reply carries only the number; the receiver's machine turns it
// into the request, and the sender's machine turns the request into the session
// as it is called now.
//
// Nothing is removed because of how a send ended. A refused send, or one whose
// answer was lost, leaves its record: the message may be in the receiver's
// hands with the number on it. An unused record costs one slot.

// requestStateName is this store's document in the state directory.
const requestStateName = "requests"

const (
	// requestRetention is how long a record is kept.
	requestRetention = 30 * 24 * time.Hour
	// requestsPerSession bounds the records one session holds, each way.
	requestsPerSession = 200
)

// outboundRequest is a request as the sending session's machine keeps it.
type outboundRequest struct {
	ID string `json:"id"`
	// Handle names the sending session's credential record.
	Handle string `json:"handle"`
	// Machine and Session are the target as the send named it.
	Machine fleet.MachineId `json:"machine"`
	Session string          `json:"session"`
	SHA256  string          `json:"sha256"`
	// Number is the one the receiver was given, 0 when none was.
	Number int `json:"number,omitempty"`
	// Confirmed is set once an attempt was submitted, queued or delivered. Until
	// then a repeat of the same text is the same request.
	Confirmed  bool       `json:"confirmed,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	AnsweredAt *time.Time `json:"answeredAt,omitempty"`
}

// inboundRequest is a request as the receiving session's machine keeps it.
type inboundRequest struct {
	// Handle names the receiving session's credential record.
	Handle string          `json:"handle"`
	Number int             `json:"number"`
	Origin fleet.MachineId `json:"origin"`
	// Request is the id the origin machine gave it.
	Request    string     `json:"request"`
	CreatedAt  time.Time  `json:"createdAt"`
	AnsweredAt *time.Time `json:"answeredAt,omitempty"`
}

type requestDoc struct {
	Outbound []*outboundRequest `json:"outbound"`
	Inbound  []*inboundRequest  `json:"inbound"`
	// Next is the last number given per receiving handle. A number is never
	// given twice in one session.
	Next map[string]int `json:"next"`
}

type requestStore struct {
	mu sync.Mutex
	st *state.Store
	// out and in are in creation order, oldest first.
	out  []*outboundRequest
	in   []*inboundRequest
	next map[string]int
	now  func() time.Time
	// alive reports whether a handle still names a session. It only decides when
	// the number counter of a closed session can be forgotten.
	alive func(handle string) bool
}

func newRequestStore() *requestStore {
	return &requestStore{next: map[string]int{}, now: time.Now}
}

func (rs *requestStore) load(st *state.Store) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.st = st
	var doc requestDoc
	found, err := st.Load(requestStateName, &doc)
	if err != nil || !found {
		return err
	}
	for _, r := range doc.Outbound {
		if r != nil && r.ID != "" && r.Handle != "" {
			rs.out = append(rs.out, r)
		}
	}
	for _, r := range doc.Inbound {
		if r != nil && r.Request != "" && r.Handle != "" && r.Number > 0 {
			rs.in = append(rs.in, r)
		}
	}
	if doc.Next != nil {
		rs.next = doc.Next
	}
	rs.expireLocked()
	return nil
}

func (rs *requestStore) saveLocked() error {
	if rs.st == nil {
		return nil
	}
	return rs.st.Save(requestStateName, requestDoc{Outbound: rs.out, Inbound: rs.in, Next: rs.next})
}

// persistLocked saves a change that only refines a record already on disk. A
// failure is logged: the record is in force for this process either way.
func (rs *requestStore) persistLocked() {
	if err := rs.saveLocked(); err != nil {
		log.Printf("requests: could not persist: %v", err)
	}
}

func (rs *requestStore) expireLocked() {
	cutoff := rs.now().Add(-requestRetention)
	rs.out = slices.DeleteFunc(rs.out, func(r *outboundRequest) bool { return r.CreatedAt.Before(cutoff) })
	rs.in = slices.DeleteFunc(rs.in, func(r *inboundRequest) bool { return r.CreatedAt.Before(cutoff) })
}

// trimmed returns list with one session's records cut to requestsPerSession:
// answered ones go first, oldest first, then the oldest of the rest.
func trimmed[T any](list []*T, handle string, handleOf func(*T) string, answered func(*T) bool) []*T {
	held := 0
	for _, r := range list {
		if handleOf(r) == handle {
			held++
		}
	}
	excess := held - requestsPerSession
	for _, answeredOnly := range []bool{true, false} {
		if excess <= 0 {
			break
		}
		list = slices.DeleteFunc(list, func(r *T) bool {
			if excess <= 0 || handleOf(r) != handle || (answeredOnly && !answered(r)) {
				return false
			}
			excess--
			return true
		})
	}
	return list
}

// open returns the request this send belongs to. A repeat reuses the request of
// an earlier attempt that is neither confirmed nor answered: same sending
// session, same target, same text. Otherwise a new one is recorded when create is
// set. The record is on disk before this returns, because it must exist before
// the message can reach anyone.
func (rs *requestStore) open(handle string, machine fleet.MachineId, session, sha string, create bool) (outboundRequest, bool, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.expireLocked()
	for _, r := range rs.out {
		if r.Handle == handle && r.Machine == machine && r.Session == session && r.SHA256 == sha &&
			!r.Confirmed && r.AnsweredAt == nil {
			return *r, true, nil
		}
	}
	if !create {
		return outboundRequest{}, false, nil
	}
	id, err := newRequestID()
	if err != nil {
		return outboundRequest{}, false, err
	}
	r := &outboundRequest{ID: id, Handle: handle, Machine: machine, Session: session, SHA256: sha, CreatedAt: rs.now()}
	before := slices.Clone(rs.out)
	rs.out = trimmed(append(rs.out, r), handle,
		func(o *outboundRequest) string { return o.Handle },
		func(o *outboundRequest) bool { return o.AnsweredAt != nil })
	if err := rs.saveLocked(); err != nil {
		rs.out = before
		return outboundRequest{}, false, err
	}
	return *r, true, nil
}

func (rs *requestStore) outboundLocked(id string) *outboundRequest {
	for _, r := range rs.out {
		if r.ID == id {
			return r
		}
	}
	return nil
}

// outbound returns the request this machine recorded under id.
func (rs *requestStore) outbound(id string) (outboundRequest, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.expireLocked()
	if r := rs.outboundLocked(id); r != nil {
		return *r, true
	}
	return outboundRequest{}, false
}

func (rs *requestStore) setNumber(id string, number int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r := rs.outboundLocked(id); r != nil && r.Number != number {
		r.Number = number
		rs.persistLocked()
	}
}

func (rs *requestStore) confirm(id string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r := rs.outboundLocked(id); r != nil && !r.Confirmed {
		r.Confirmed = true
		rs.persistLocked()
	}
}

// answeredOutbound records that a reply to id reached the sending session. The
// first time stays.
func (rs *requestStore) answeredOutbound(id string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r := rs.outboundLocked(id); r != nil && r.AnsweredAt == nil {
		now := rs.now()
		r.AnsweredAt = &now
		rs.persistLocked()
	}
}

// assign gives the receiving session handle its number for (origin, request).
// The same request always gets the same number. An error means nothing was
// recorded, and the message carries no number.
func (rs *requestStore) assign(handle string, origin fleet.MachineId, request string) (int, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.expireLocked()
	if r := rs.inboundLocked(handle, origin, request); r != nil {
		return r.Number, nil
	}
	before, last := slices.Clone(rs.in), rs.next[handle]
	number := last + 1
	rs.next[handle] = number
	rs.in = trimmed(append(rs.in, &inboundRequest{Handle: handle, Number: number, Origin: origin, Request: request, CreatedAt: rs.now()}), handle,
		func(i *inboundRequest) string { return i.Handle },
		func(i *inboundRequest) bool { return i.AnsweredAt != nil })
	rs.forgetCountersLocked()
	if err := rs.saveLocked(); err != nil {
		rs.in, rs.next[handle] = before, last
		return 0, err
	}
	return number, nil
}

// forgetCountersLocked drops the counter of a session that is closed and holds no
// record. Its handle is random and never returns, so the number cannot be reused.
func (rs *requestStore) forgetCountersLocked() {
	if rs.alive == nil {
		return
	}
	held := make(map[string]bool, len(rs.in))
	for _, r := range rs.in {
		held[r.Handle] = true
	}
	for handle := range rs.next {
		if !held[handle] && !rs.alive(handle) {
			delete(rs.next, handle)
		}
	}
}

func (rs *requestStore) inboundLocked(handle string, origin fleet.MachineId, request string) *inboundRequest {
	for _, r := range rs.in {
		if r.Handle == handle && r.Origin == origin && r.Request == request {
			return r
		}
	}
	return nil
}

// received reports whether the session handle got (origin, request): the one
// thing that lets a session call the reply route for it.
func (rs *requestStore) received(handle string, origin fleet.MachineId, request string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.expireLocked()
	return rs.inboundLocked(handle, origin, request) != nil
}

// byNumber returns what a number means in the session handle.
func (rs *requestStore) byNumber(handle string, number int) (inboundRequest, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.expireLocked()
	for _, r := range rs.in {
		if r.Handle == handle && r.Number == number {
			return *r, true
		}
	}
	return inboundRequest{}, false
}

// answeredInbound records that the session's reply was accepted, held included:
// it was told not to send again. The first time stays.
func (rs *requestStore) answeredInbound(handle string, origin fleet.MachineId, request string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r := rs.inboundLocked(handle, origin, request); r != nil && r.AnsweredAt == nil {
		now := rs.now()
		r.AnsweredAt = &now
		rs.persistLocked()
	}
}

// newRequestID is 128 random bits: an id a peer cannot guess is part of what
// keeps a reply from reaching a request it was never told about.
func newRequestID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// validRequestID accepts the shape a request id has, with room for a longer one.
// The value comes from a peer and goes into a URL path and a state document.
func validRequestID(s string) bool {
	if len(s) < 16 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
