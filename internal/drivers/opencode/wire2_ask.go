package opencode

import (
	"encoding/json"
	"net/url"
	"strings"
)

// The 2.x permission and question routes (muster #700, docs/adr/575).
//
// A 1.x server and a 2.x one both stop a session on an ask and wait to be told
// what to do; the routes and the shapes differ. This file is the pair of
// translations, registered into the seam wire2_session.go defines so every call
// site in permission.go keeps the 1.x shapes it was written against:
//
//   - GET /permission reads the asks the runtime is holding. 2.x names them under
//     /api/permission/request, wraps them in {data: [...]}, and calls the tool an
//     `action` with its arguments as `resources`; wirePermissionAsk wants
//     `permission` and `patterns`.
//   - POST /permission/{id}/reply answers one. 2.x wants the session in the path,
//     /api/session/{sessionID}/permission/{requestID}/reply, and a `decision`
//     where 1.x sends `reply`. The 1.x route names no session, so the session is
//     carried in the ask id this translator returns (below) and split back out.
//   - GET /question reads the structured questions parked on. 2.x keeps them
//     among its forms under /api/form; a form is a question when its
//     metadata.kind says so, and the ones that are not are dropped, because the
//     driver reads a question only to word a refusal (permission.go).
//
// The reply's 204 carries no body, and the 1.x caller decodes one (a *bool
// verdict). Handing the empty body to json.Unmarshal would be a decode error, so
// this translator names the 1.x shape the runtime did not: null, which decodes to
// the zero value and reads as "accepted, with nothing reported back".

// wire2Permission is one entry of the 2.x permission list, reduced to the fields
// the 1.x ask needs.
type wire2Permission struct {
	Action    string   `json:"action"`
	ID        string   `json:"id"`
	Resources []string `json:"resources"`
	SessionID string   `json:"sessionID"`
}

// wire2Form is one entry of the 2.x form list, reduced to what tells a question
// from any other form and names its session.
type wire2Form struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionID"`
	Metadata  struct {
		Kind string `json:"kind"`
	} `json:"metadata"`
}

// askIDJoiner separates the session id from the request id inside the ask id this
// translator returns. The 1.x reply route names no session, so the session has to
// ride in the one id-shaped path segment; a 2.x session id begins with "ses_", so
// the joined value is still folded to :id by the seam (client.go, idSegment) and
// the route is the one registered here.
const askIDJoiner = "|"

// encode2xAskID is the ask id GET /permission returns for a 2.x request: the
// session id and the request id joined, so answering it can name both. A request
// the runtime gave no session for keeps its own id (the reply then names no
// session and the runtime answers not-found, which answerAsk reads as an ask
// resolved meanwhile — the same outcome as any ask that vanished).
func encode2xAskID(sid, rid string) string {
	if sid == "" {
		return rid
	}
	return sid + askIDJoiner + rid
}

// decode2xAskID splits an ask id back into its session and request ids. A value
// with no joiner is a request id with no session, which the reply route cannot
// name; it is returned as the request id with an empty session.
func decode2xAskID(id string) (sid, rid string) {
	if sid, rid, ok := strings.Cut(id, askIDJoiner); ok {
		return sid, rid
	}
	return "", id
}

// wire2PermissionRequest is the 2.x request for a 1.x GET /permission.
func wire2PermissionRequest(method, path string, body any) (string, any) {
	return "/api/permission/request", body
}

// wire2PermissionReplyRequest is the 2.x request for a 1.x
// POST /permission/{id}/reply: the session and request ids the ask id carries, and
// the reply word as the 2.x `decision`.
func wire2PermissionReplyRequest(method, path string, body any) (string, any) {
	seg := ""
	if segs := strings.Split(strings.TrimPrefix(pathOnly(path), "/"), "/"); len(segs) >= 2 {
		seg = segs[1]
	}
	id, err := url.PathUnescape(seg)
	if err != nil {
		id = seg // already unescaped; split on what was given
	}
	sid, rid := decode2xAskID(id)
	decision := ""
	if m, ok := body.(map[string]string); ok {
		decision = m["reply"]
	}
	return "/api/session/" + url.PathEscape(sid) + "/permission/" + url.PathEscape(rid) + "/reply",
		map[string]string{"decision": decision}
}

// wire2QuestionRequest is the 2.x request for a 1.x GET /question.
func wire2QuestionRequest(method, path string, body any) (string, any) {
	return "/api/form", body
}

// wire2PermissionListRoute maps the 2.x permission list to the 1.x one: `action`
// becomes the permission and `resources` its patterns, and the id is the one a
// reply can name both by.
func wire2PermissionListRoute(path string, raw []byte) ([]byte, error) {
	var in []wire2Permission
	if err := json.Unmarshal(wire2Unwrap(raw), &in); err != nil {
		return raw, nil // not a permission list; hand it back untouched
	}
	out := make([]wirePermissionAsk, 0, len(in))
	for _, a := range in {
		out = append(out, wirePermissionAsk{
			ID:         encode2xAskID(a.SessionID, a.ID),
			SessionID:  a.SessionID,
			Permission: a.Action,
			Patterns:   a.Resources,
		})
	}
	return json.Marshal(out)
}

// wire2QuestionListRoute maps the 2.x form list to the 1.x question list, keeping
// only the forms that are questions. A form that is not one is not a question the
// driver is parked on, and inventing a question for it would be a guess.
func wire2QuestionListRoute(path string, raw []byte) ([]byte, error) {
	var in []wire2Form
	if err := json.Unmarshal(wire2Unwrap(raw), &in); err != nil {
		return raw, nil // not a form list; hand it back untouched
	}
	out := make([]wireQuestionAsk, 0)
	for _, f := range in {
		if f.Metadata.Kind != "question" {
			continue
		}
		out = append(out, wireQuestionAsk{ID: f.ID, SessionID: f.SessionID})
	}
	return json.Marshal(out)
}

// wire2AcceptRoute is the fromResponse of a 2.x route that answers with no body
// (a 204) where the 1.x caller still decodes one. The runtime reported nothing,
// so the 1.x shape is null: a *bool stays nil, which answerAsk reads as accepted
// with no verdict (permission.go). A body the runtime did send is handed back.
func wire2AcceptRoute(path string, raw []byte) ([]byte, error) {
	if len(raw) > 0 {
		return raw, nil
	}
	return []byte("null"), nil
}

// The routes this part registers: read the asks, answer one, read the questions.
func init() {
	registerWire2Route("GET", "/permission", wire2Route{
		toRequest:    wire2PermissionRequest,
		fromResponse: wire2PermissionListRoute,
	})
	registerWire2Route("POST", "/permission/:id/reply", wire2Route{
		toRequest:    wire2PermissionReplyRequest,
		fromResponse: wire2AcceptRoute,
	})
	registerWire2Route("GET", "/question", wire2Route{
		toRequest:    wire2QuestionRequest,
		fromResponse: wire2QuestionListRoute,
	})
}
