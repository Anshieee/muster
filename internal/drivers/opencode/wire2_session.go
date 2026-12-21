package opencode

import (
	"encoding/json"
	"net/url"
	"strings"
)

// The 2.x wire translation (muster #696, docs/adr/575).
//
// The driver's call sites are written against the 1.x line: `/session` routes
// answered unwrapped, a session listing standing in for readiness, a session's
// working directory on the session. opencode 2.x is a different wire — every
// route under `/api/`, every answer wrapped in `{data: ...}`, a session's
// directory nested under `location`, and the status map naming running sessions
// rather than listing idle/busy/retry. Rather than fork every call site,
// exchange (client.go) translates a request and its answer here when the server
// it is talking to speaks 2.x, so the code above keeps the shapes it was
// written against.
//
// This seam covers the routes a start, an adoption and a read-back use: create a
// session, read one back, list them, read their status, and delete one. The
// catalog, the transcript, the permission and question routes move on 2.x too,
// but they are separate parts of the plan on #575 and are not this seam's job;
// an unlisted route is passed through with only the `/api` prefix, so a future
// part adds its shape here rather than changing a call site.

// wire2Path is the 2.x path for a 1.x request path, and the directory a create
// carried in its query (which 2.x moves into the body). ok is false for a route
// this seam does not translate, whose 2.x shape is another part's to add.
func wire2RequestPath(method, path string) (wpath string, dir string, ok bool) {
	p, query := splitPath(path)
	switch {
	case method == "POST" && p == "/session":
		// muster #696: 2.x moves the working directory out of the query and
		// into the body's `location`.
		return "/api/session", query.Get("directory"), true
	case method == "GET" && p == "/session":
		return "/api/session" + querySuffix(query), "", true
	case method == "GET" && p == "/session/status":
		// muster #696: 2.x's own route lists only what is RUNNING.
		return "/api/session/active", "", true
	case (method == "GET" || method == "DELETE") && strings.HasPrefix(p, "/session/"):
		return "/api" + p + querySuffix(query), "", true
	default:
		// A route this seam does not know: prefixed so it reaches the 2.x API,
		// with its query kept, and its answer unwrapped only.
		if strings.HasPrefix(p, "/") {
			return "/api" + p + querySuffix(query), "", false
		}
		return path, "", false
	}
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

// wire2Request turns one 1.x request into the 2.x one: the path (with the
// directory moved into the body where that route moves it) and the body.
func wire2Request(method, path string, body any) (string, any) {
	wpath, dir, _ := wire2RequestPath(method, path)
	return wpath, wire2RequestBody(body, dir)
}

// wire2Response turns one 2.x answer into the 1.x shape the caller decodes:
// the `{data: ...}` wrapper stripped, and the routes whose payload moved
// reshaped. path is the ORIGINAL 1.x path, so the translation is keyed by what
// the caller asked for, not by the 2.x route it became.
func wire2Response(method, path string, raw []byte) ([]byte, error) {
	body := wire2Unwrap(raw)
	p, _ := splitPath(path)
	switch {
	case method == "GET" && p == "/session/status":
		return wire2ActiveToStatus(body)
	case (method == "POST" && p == "/session") || (method == "GET" && strings.HasPrefix(p, "/session/")) && p != "/session/status":
		return wire2SessionReply(body)
	case method == "GET" && p == "/session":
		return wire2SessionListReply(body)
	default:
		return body, nil
	}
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
// keep their names. Unknown fields are dropped — encoding/json would ignore
// them anyway, and dropping them here means the caller's decode sees exactly
// the 1.x shape.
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
// it, under `location`.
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
// so mapping running to busy keeps the driver's own reading honest.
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
