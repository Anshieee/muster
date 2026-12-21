package opencode

import (
	"context"
	"net/url"
	"strings"
)

// The prompt, agent, context and interrupt routes of the 2.x wire (muster #698,
// docs/adr/575).
//
// The 1.x prompt route carries the session's agent and its context text on the
// one message that asks for it: `POST /session/{id}/prompt_async {parts, agent,
// system}`. On 2.x both are session state, not per-prompt fields (docs/adr/575
// §3, the mapping). The agent is a session setting, `POST /api/session/{id}/agent`;
// the context text is a session instruction entry, `PUT
// /api/experimental/session/{id}/instructions/entries/{key}`, which LASTS where
// the 1.x field applied to one prompt. A byte-level translation cannot keep that
// meaning — the state has to be set before the prompt, under the session lock the
// driver already holds, and cleared when a prompt carries no context — so the
// driver's own prompt path (ops.go sendPrompt, applyPromptState below) owns it
// and the routes here only carry the state changes and the prompt. The prompt
// body is flattened by that path (`{parts, agent, system}` becomes the flat
// `{text}` 2.x wants), so this seam moves the path and hands the body through.
//
// Each part registers its OWN routes from its OWN file (wire2_session.go). This
// is the sessions part's: prompt_async, agent, the context instruction entry,
// and abort. Delete is launch's (#696); its gated test is this part's, in
// wire2_prompt_integration_test.go.

// instructionKey is the instruction entry a session's context text is stored
// under on 2.x (muster #371, #698). It is a NAME, not a session id, so the
// route's last segment is not folded by wire2RouteKey and one key serves every
// session.
const instructionKey = "context"

func init() {
	registerWire2Route("POST", "/session/:id/prompt_async", wire2Route{
		toRequest: wire2PromptRequest,
	})
	registerWire2Route("POST", "/session/:id/abort", wire2Route{
		toRequest: wire2SuffixedRequest("/abort", "/interrupt"),
	})
	registerWire2Route("POST", "/session/:id/agent", wire2Route{
		toRequest: wire2NoBody,
	})
	registerWire2Route("PUT", "/session/:id/instructions/entries/"+instructionKey, wire2Route{
		toRequest: wire2InstructionsRequest,
	})
	registerWire2Route("DELETE", "/session/:id/instructions/entries/"+instructionKey, wire2Route{
		toRequest: wire2InstructionsRequest,
	})
}

// wire2PromptRequest moves a prompt onto 2.x's prompt route: the 1.x
// `/session/{id}/prompt_async` becomes `/api/session/{id}/prompt`, the `_async`
// dropped (docs/adr/575 §3). The body is the flat `{text}` sendPrompt built for
// the 2.x line; the agent and the context are already set as session state before
// this request (applyPromptState), so there is nothing left to reshape here.
func wire2PromptRequest(method, path string, body any) (string, any) {
	return wire2SuffixedRequest("/prompt_async", "/prompt")(method, path, body)
}

// wire2SuffixedRequest is the toRequest of a route whose 1.x path ends in one
// word and whose 2.x path ends in another, with the rest unchanged. The suffix
// is matched exactly at the end, so a path that does not carry it is sent as it
// was rather than silently rewritten.
func wire2SuffixedRequest(from, to string) func(method, path string, body any) (string, any) {
	return func(method, path string, body any) (string, any) {
		p, q := splitPath(path)
		if strings.HasSuffix(p, from) {
			p = strings.TrimSuffix(p, from) + to
		}
		return wire2APIRequest(p + querySuffix(q)), body
	}
}

// wire2InstructionsRequest moves a session instruction entry under 2.x's
// experimental namespace (docs/adr/575 §3): `PUT|DELETE
// /api/experimental/session/{id}/instructions/entries/{key}`. A query is kept.
func wire2InstructionsRequest(method, path string, body any) (string, any) {
	p, q := splitPath(path)
	return "/api/experimental" + p + querySuffix(q), body
}

// applyPromptState sets the session state a 2.x prompt needs before it is sent
// (docs/adr/575 §3, muster #698): the agent, and the context text as a session
// instruction entry.
//
// The agent is sent only when the session asked for one, and is never cleared:
// the runtime has no route that unsets it, and a session's agent is constant for
// its life (muster #362), so an empty agent is a session that runs as the
// default by its own choice, not a request to change it.
//
// The context is set when the prompt carries one, and CLEARED when it does not.
// On 1.x the system field applied to the one prompt that carried it; a 2.x
// instruction entry lasts, so leaving it standing would put the context on every
// later prompt too — not what the driver was asked for. Clearing an entry that
// was never set answers 404, which is not a failure: the state is already the
// empty one the caller asked for.
//
// It runs before the prompt, under the session lock the caller holds (ops.go's
// callers hold it), so nothing else writes the session's state in between.
func (d *Driver) applyPromptState(ctx context.Context, srv *server, id, agent, system string) error {
	if agent != "" {
		path := "/session/" + url.PathEscape(id) + "/agent"
		if err := d.do(ctx, srv, "POST", path, map[string]any{"agent": agent}, nil); err != nil {
			return err
		}
	}
	path := "/session/" + url.PathEscape(id) + "/instructions/entries/" + instructionKey
	if system != "" {
		return d.do(ctx, srv, "PUT", path, map[string]any{"value": system}, nil)
	}
	if err := d.do(ctx, srv, "DELETE", path, nil, nil); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}
