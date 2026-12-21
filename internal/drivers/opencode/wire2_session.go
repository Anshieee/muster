package opencode

import (
	"encoding/json"
	"net/url"
	"strings"
)

// The 2.x wire translation table (muster #696, docs/adr/575).
//
// The driver's call sites are written against the 1.x line: `/session` routes
// answered unwrapped, a session listing standing in for readiness, a session's
// working directory on the session. opencode 2.x is a different wire — every
// route under `/api/`, every answer wrapped in `{data: ...}`, a session's
// directory nested under `location`, and the status map naming running sessions
// rather than listing idle/busy/retry. Rather than fork every call site,
// exchange (client.go) looks a request up here when the server it is talking to
// speaks 2.x, so the code above keeps the shapes it was written against.
//
// The table is keyed by the 1.x method and path, with id-shaped segments folded
// to `:id` so a route is registered once however many sessions it serves. Each
// part of the plan on #575 registers its OWN routes from its OWN file, so #697
// to #702 add theirs here without editing this one, and two parts never register
// the same key (registerWire2Route panics on a duplicate, at package init). A
// route nobody has registered answers `unsupported` and names the route rather
// than being sent untranslated: an answer the seam did not reshape would be read
// as a valid 1.x one, which is worse than an honest refusal. A field a translator
// does not recognise is left unknown, never guessed — the 1.x view is built from
// the fields the driver reads, and nothing is invented for the rest.
//
// This file is launch's: it registers the routes a start, an adoption and a
// read-back use — create a session, read one back, list them, read their status,
// and delete one. The catalog, the transcript, the permission and question routes
// move on 2.x too, but they are separate parts and are not this table's job.
//
// The sessions part (#698) also owns childrenRunning here: 2.x's status map is
// read by parking and by every state read, and the parent of a running sub-task
// is absent from it, so the correction has to live beside the translation that
// produces the map rather than in one caller.

// wire2Route is one 1.x route's translation: how the request goes out (toRequest)
// and how the answer comes back (fromResponse). fromResponse is nil for a route
// whose answer the caller does not decode (a DELETE).
type wire2Route struct {
	toRequest    func(method, path string, body any) (wpath string, wbody any)
	fromResponse func(path string, raw []byte) ([]byte, error)
	// pages is set on a route whose 1.x answer is paged on 2.x (only the message
	// list, muster #699). page issues one more 2.x GET and returns its body; it is
	// the one route allowed more than one request, and it is the only place that
	// knows which of the caller's 2.x request fields mean "another page". path and
	// sendPath are the ORIGINAL 1.x path and the FIRST 2.x request (with its
	// query), and raw is the first answer, so a route can ask for the rest of the
	// list and merge it. A route with pages nil is sent and reshaped once.
	pages func(page wire2PageGetter, path, sendPath string, raw []byte) ([]byte, error)
}

// wire2PageGetter issues one more 2.x GET during a paged read and returns its raw
// answer. An error fails the whole read: a partial list is never returned
// (muster #699). The sendPath is already the 2.x path (under /api, query set).
type wire2PageGetter func(sendPath string) ([]byte, error)

// wire2Routes is the table, keyed by wire2RouteKey. Package scope and filled by
// init, so every route a part registers is present before any exchange runs.
var wire2Routes = map[string]wire2Route{}

// registerWire2Route adds r under a 1.x method and path pattern. The key folds
// id-shaped segments, so `/session/:id` and `/session/ses_1` are the same route.
// Two parts never register the same key: a duplicate is a programming error and
// panics at package init, where it is found once rather than silently ignored.
func registerWire2Route(method, pattern string, r wire2Route) {
	key := wire2RouteKey(method, pattern)
	if _, dup := wire2Routes[key]; dup {
		panic("opencode: the 2.x seam route " + key + " is registered twice")
	}
	wire2Routes[key] = r
}

// wire2RouteKey is the table key for a method and path: the path without its
// query, with every id-shaped segment replaced, the same folding engineCallName
// uses so a route reads the same however many sessions it serves.
func wire2RouteKey(method, path string) string {
	p, _ := splitPath(path)
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for i, s := range segs {
		if i > 0 && idSegment(s) {
			segs[i] = ":id"
		}
	}
	return method + " /" + strings.Join(segs, "/")
}

// wire2UnsupportedRoute is the error a 1.x route that no part has registered gets
// on the 2.x line. It names the route so a caller can tell a missing translation
// from a runtime failure.
type wire2UnsupportedRoute struct{ method, path string }

func (e *wire2UnsupportedRoute) Error() string {
	return "the 2.x seam has no translation registered for " + e.method + " " + pathOnly(e.path)
}

// wire2RouteFor is the route registered for a 1.x method and path, or a
// wire2UnsupportedRoute when no part has registered one. wire2Request,
// wire2Response and the exchange seam all go through it, so the "is this route
// translated at all" answer is one place.
func wire2RouteFor(method, path string) (wire2Route, error) {
	r, ok := wire2Routes[wire2RouteKey(method, path)]
	if !ok {
		return wire2Route{}, &wire2UnsupportedRoute{method: method, path: path}
	}
	return r, nil
}

// wire2Request is the 2.x request for a 1.x one, or a wire2UnsupportedRoute when
// no part has registered the route. The caller turns that into the typed refusal.
func wire2Request(method, path string, body any) (string, any, error) {
	r, err := wire2RouteFor(method, path)
	if err != nil {
		return "", nil, err
	}
	p, b := r.toRequest(method, path, body)
	return p, b, nil
}

// wire2Response turns one 2.x answer into the 1.x shape the caller decodes, using
// the route the request was registered under. path is the ORIGINAL 1.x path, so
// the translation is keyed by what the caller asked for, not by the 2.x route it
// became. A route that registered no fromResponse — and so decodes nothing — is
// handed back as it is.
func wire2Response(method, path string, raw []byte) ([]byte, error) {
	r, err := wire2RouteFor(method, path)
	if err != nil {
		return nil, err
	}
	if r.fromResponse == nil {
		return raw, nil
	}
	return r.fromResponse(path, raw)
}

// wire2APIRequest is a request that keeps its 1.x shape and only moves under
// `/api`, with its query kept.
func wire2APIRequest(path string) string {
	p, q := splitPath(path)
	return "/api" + p + querySuffix(q)
}

// wire2NoBody is the toRequest of a route whose request carries no body of its
// own (a read, a delete, a list). It moves the path and hands the body through.
func wire2NoBody(method, path string, body any) (string, any) {
	return wire2APIRequest(path), body
}

// The routes launch registers: create a session, list them, read their status,
// read one back, and delete one.
func init() {
	registerWire2Route("POST", "/session", wire2Route{
		toRequest:    wire2CreateRequest,
		fromResponse: wire2SessionRoute,
	})
	registerWire2Route("GET", "/session", wire2Route{
		toRequest:    wire2NoBody,
		fromResponse: wire2SessionListRoute,
	})
	registerWire2Route("GET", "/session/status", wire2Route{
		// muster #696: 2.x's own route lists only what is RUNNING.
		toRequest:    func(method, path string, body any) (string, any) { return "/api/session/active", body },
		fromResponse: wire2StatusRoute,
	})
	registerWire2Route("GET", "/session/:id", wire2Route{
		toRequest:    wire2NoBody,
		fromResponse: wire2SessionRoute,
	})
	registerWire2Route("DELETE", "/session/:id", wire2Route{
		toRequest: wire2NoBody,
	})
}

// wire2CreateRequest is the 2.x create request: 2.x moves the working directory
// out of the query and into the body's `location`.
func wire2CreateRequest(method, path string, body any) (string, any) {
	_, query := splitPath(path)
	return "/api/session", wire2RequestBody(body, query.Get("directory"))
}

// wire2RequestBody is body as the 2.x create route wants it: a `location`
// carrying the working directory that 1.x put in the query. It returns body
// unchanged when there is no directory to move or the body is not the create
// map this driver builds.
func wire2RequestBody(body any, dir string) any {
	if dir == "" {
		return body
	}
	m, ok := body.(map[string]any)
	if !ok {
		return body
	}
	// Copy so a caller's map (and its idempotency key's request, if it shares
	// one) is not mutated.
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	out["location"] = map[string]any{"directory": dir}
	return out
}

// wire2SessionRoute is one 2.x session answer mapped to the 1.x wireSession shape.
func wire2SessionRoute(path string, raw []byte) ([]byte, error) {
	return wire2SessionReply(wire2Unwrap(raw))
}

// wire2SessionListRoute is a 2.x session list (paged) mapped to the 1.x list.
func wire2SessionListRoute(path string, raw []byte) ([]byte, error) {
	return wire2SessionListReply(wire2Unwrap(raw))
}

// wire2StatusRoute is the 2.x running-sessions answer mapped to the 1.x status map.
func wire2StatusRoute(path string, raw []byte) ([]byte, error) {
	return wire2ActiveToStatus(wire2Unwrap(raw))
}

// wire2Unwrap strips the `{data: ...}` wrapper 2.x puts on every answer
// (docs/adr/575). An answer that is not a wrapped object — an array, a bare
// object, an empty body — is returned as it is, so a route whose shape did not
// change is unaffected.
func wire2Unwrap(raw []byte) []byte {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return raw
	}
	if data, ok := m["data"]; ok {
		return data
	}
	return raw
}

// wire2SessionReply maps one 2.x session object to the 1.x wireSession shape:
// `location.directory` becomes `directory`, and the fields this driver reads
// keep their names. A body that is not one session object is handed back
// untouched. Unknown fields are dropped — a field this translator does not
// recognise is left unknown, never guessed into another.
func wire2SessionReply(body []byte) ([]byte, error) {
	var s map[string]any
	if err := json.Unmarshal(body, &s); err != nil {
		return body, nil // not one session object; hand it back untouched
	}
	return json.Marshal(wire2SessionToWire1(s))
}

// wire2SessionListReply maps a 2.x session list (paged) to the 1.x list of
// session objects. A body that is not an array is handed back untouched.
func wire2SessionListReply(body []byte) ([]byte, error) {
	var list []map[string]any
	if err := json.Unmarshal(body, &list); err != nil {
		return body, nil
	}
	out := make([]map[string]any, 0, len(list))
	for _, s := range list {
		out = append(out, wire2SessionToWire1(s))
	}
	return json.Marshal(out)
}

// wire2SessionToWire1 is one session object as wireSession decodes it. It reads
// only the fields the driver uses and takes the directory from where 2.x puts
// it, under `location`. A field not named here — including a 2.x field this
// driver has never seen — is left unknown: it is not copied, and nothing is put
// in its place.
func wire2SessionToWire1(s map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"id", "title", "agent", "parentID", "time"} {
		if v, ok := s[k]; ok {
			out[k] = v
		}
	}
	if loc, ok := s["location"].(map[string]any); ok {
		if dir, ok := loc["directory"].(string); ok {
			out["directory"] = dir
		}
	} else if dir, ok := s["directory"].(string); ok {
		// Defensive: a 2.x answer that already flattened it (or a fixture).
		out["directory"] = dir
	}
	return out
}

// wire2ActiveToStatus maps the 2.x `/api/session/active` answer — a map of only
// the RUNNING sessions, `{<id>: {type: "running"}}` — to the 1.x status map the
// driver's classify reads, where a present, non-idle entry means busy. A 2.x
// session parked on an ask or a form is still "running" there (docs/adr/575),
// so mapping running to busy keeps the driver's own reading honest. A type this
// driver does not know is carried through unchanged, not guessed.
func wire2ActiveToStatus(body []byte) ([]byte, error) {
	var in map[string]map[string]any
	if err := json.Unmarshal(body, &in); err != nil {
		return body, nil
	}
	out := make(map[string]map[string]any, len(in))
	for id, st := range in {
		typ, _ := st["type"].(string)
		switch typ {
		case "running":
			typ = "busy"
		}
		out[id] = map[string]any{"type": typ}
	}
	return json.Marshal(out)
}

// childrenRunning reports whether session id owns a sub-task's session that is
// running right now (muster #698, docs/adr/575).
//
// In this runtime a delegated sub-task is a session of its own whose parentID is
// the session that delegated it (muster #531). 2.x's active map lists only the
// RUNNING sessions, and it names the child and not the parent: a parent whose own
// turn has ended but whose subagent still runs is therefore ABSENT from the map,
// where absence means idle. Left at that, the parent reads idle and is parked
// while the subagent it owns is still working.
//
// The record's kid map (recordchild.go) says which session a sub-task's is, but
// it is filled LAZILY — only once a record read has reached the call — so it
// cannot be the only thing a parking decision rests on. When it does not know a
// running session, isolated mode still settles it: there a server serves ONE
// session's tree, so any other running session on it is a child of id. In shared
// mode, where one server serves every session, only the kid map can tell a child
// from an unrelated session, and a running session it does not know is not read
// as one. m is the status map read for the server id lives on, which the caller
// has in hand (idleNow in park.go, readState in ops.go).
func (d *Driver) childrenRunning(m statusMap, id string) bool {
	for rid, ws := range m {
		if rid == id || ws.Type == "idle" {
			continue
		}
		if root, moved := d.kids.root(rid); moved {
			if root == id {
				return true
			}
			continue
		}
		if d.shared == nil {
			return true
		}
	}
	return false
}

// splitPath splits a request path into its path and its parsed query.
func splitPath(path string) (string, url.Values) {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		q, _ := url.ParseQuery(path[i+1:])
		return path[:i], q
	}
	return path, url.Values{}
}

// querySuffix renders query back as a request suffix, empty for none.
func querySuffix(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}
