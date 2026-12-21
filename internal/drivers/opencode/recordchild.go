package opencode

import (
	"context"
	"encoding/json"
	"net/url"
	"sync"
)

// A sub-task's entries in the record (muster #531, amending ADR 443).
//
// In this runtime a delegated sub-task is a session of its own, one whose parentID is
// the session that delegated it. The runtime's `task` tool records that session's id
// in the call's metadata. The record reads it from there, and from nowhere else: a
// child matched by parentID and time would be a guess when two calls run at once.
//
// # What is checked before a child is read
//
// The id in the metadata is only a claim. It is believed when the session it names
// answers that its parentID is the session being read, which is the runtime's own
// word and cannot be made to name a session the caller holds no grant for by any
// content of a message. Anything else (a call with no id, a session that is gone, one
// that belongs to another session) is a call with no entries under it, never an error
// and never a read of that session. A failure to ask is the error it is, and the read
// fails: a cursor that moved past a call whose entries could not be read would never
// show them.
//
// # Depth
//
// A sub-task that starts its own is read in turn, down to recordMaxDepth levels
// below the session the caller holds. A call deeper than that has no entries under it.
//
// # Images
//
// A sub-task's session is classified with scope.noMedia: an image there has no
// reference, because a reference names a place in the session the caller holds, and
// the media read does not follow a sub-task.

// recordMaxDepth is how many levels of sub-task are read below the session the
// caller holds.
const recordMaxDepth = 3

// recordResolver reads the child sessions of one record read, once each.
type recordResolver struct {
	d    *Driver
	ctx  context.Context
	srv  *server
	memo map[string][]recordMessage
	seen map[string]bool
}

func (d *Driver) newRecordResolver(ctx context.Context, srv *server) *recordResolver {
	return &recordResolver{d: d, ctx: ctx, srv: srv, memo: map[string][]recordMessage{}, seen: map[string]bool{}}
}

// children returns the classified messages of the session the call p started, or nil
// when the call has none to read. parent is the session whose message holds p.
func (r *recordResolver) children(parent string, p *recordPart, depth int) ([]recordMessage, error) {
	if r == nil || p.child == "" || depth >= recordMaxDepth || p.child == parent {
		return nil, nil
	}
	if r.seen[p.child] {
		return r.memo[p.child], nil
	}

	var sess wireSession
	if err := r.d.do(r.ctx, r.srv, "GET", "/session/"+url.PathEscape(p.child), nil, &sess); err != nil {
		if isNotFound(err) {
			r.seen[p.child] = true
			return nil, nil
		}
		return nil, err
	}
	if sess.ParentID != parent {
		r.seen[p.child] = true
		return nil, nil
	}
	// Before its messages are read, so that an event for the child that arrives while
	// they are being read already reaches the session that holds it.
	r.d.kids.note(p.child, parent)

	var raw []json.RawMessage
	if err := r.d.do(r.ctx, r.srv, "GET", "/session/"+url.PathEscape(p.child)+"/message", nil, &raw); err != nil {
		if isNotFound(err) {
			r.seen[p.child] = true
			return nil, nil
		}
		return nil, err
	}
	sc := recordScope{session: p.child, created: sess.Time.Created, noMedia: true}
	recs := make([]recordMessage, 0, len(raw))
	for _, m := range raw {
		recs = append(recs, classifyRecordMessage(m, sc))
	}
	r.seen[p.child] = true
	r.memo[p.child] = recs
	return recs, nil
}

// reports reports whether the session behind a call can still answer: the call
// names a child, and that session reads as a verified child of parent. A call that
// cannot report has no entries and will never have any — the case where a carried
// sub-task ends as interrupted rather than carried for ever (muster #699). A child
// that is merely empty answers (children returns a non-nil empty list), so it is
// not mistaken for a gone one.
func (r *recordResolver) reports(parent string, p *recordPart, depth int) (bool, error) {
	if p.child == "" {
		return false, nil
	}
	recs, err := r.children(parent, p, depth)
	if err != nil {
		return false, err
	}
	return recs != nil, nil
}

// kidMap remembers which session each sub-task's session belongs to, so that the
// event feed can say a record grew when only the child's own session did (a child
// is not one of the sessions the driver holds, and its events name only it).
type kidMap struct {
	mu sync.Mutex
	m  map[string]string
}

// kidMapMax bounds the map. When it is full it is emptied: what it held is learned
// again by the next read that reaches the call.
const kidMapMax = 4096

func (k *kidMap) note(child, parent string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil || len(k.m) >= kidMapMax {
		k.m = map[string]string{}
	}
	k.m[child] = parent
}

// root follows the chain from a session to the one the caller holds: the id itself
// when it is not a sub-task's, and false when it is not known to be one either.
func (k *kidMap) root(id string) (string, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	cur, moved := id, false
	for i := 0; i <= recordMaxDepth; i++ {
		parent, ok := k.m[cur]
		if !ok {
			return cur, moved
		}
		cur, moved = parent, true
	}
	return "", false
}

// pendingCount is how many calls a cursor holds as running, at every depth.
func pendingCount(c *recordCursor) int {
	if c == nil {
		return 0
	}
	n := pendingCount(c.X)
	for i := range c.W {
		n += 1 + pendingCount(c.W[i].X)
	}
	return n
}

// cursorDepth is how many levels of sub-task a cursor holds.
func cursorDepth(c *recordCursor) int {
	if c == nil {
		return 0
	}
	deepest := 0
	if c.X != nil {
		deepest = 1 + cursorDepth(c.X)
	}
	for i := range c.W {
		if c.W[i].X != nil {
			if d := 1 + cursorDepth(c.W[i].X); d > deepest {
				deepest = d
			}
		}
	}
	return deepest
}
