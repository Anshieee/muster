package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"

	fleet "github.com/futurelastic/muster"
)

// The 2.x create route and the permission rules that ride on it (muster #697,
// docs/adr/575 section 2).
//
// A 2.x server answers HTTP before it has loaded its configuration, so a session
// created against that window runs under the default agent's own rules until the
// configuration arrives (wire2_readiness.go, "the window"). The one thing that
// does not depend on the load order is the rule list the CREATE BODY carries: on
// 2.6.6 a rule sent there is in force from the first prompt, so the session is
// created with the rules the server resolved for its agent rather than a copy of
// this driver's own posture.
//
// The rules are read from the running server, not compiled in: on 2.x an ALLOW
// sent in the create body beats an agent's own DENY, so sending the driver's own
// allows (`bypassPermissions`, permission.go) would turn an operator's deny into
// an allow. The body carries the list GET /api/agent holds for this session's
// agent, in the order the runtime wrote it — the last matching rule wins, so the
// order is the meaning (muster #696 round 3), and it is kept as raw bytes.
//
// The answer is compared with what was sent, and a create whose answer differs is
// refused and torn down: a session running under rules other than the ones it was
// created with is exactly the silent downgrade this part exists to prevent.
//
// This file is #697's. It registers the create route (moved out of
// wire2_session.go, which is launch's), the agent list the rules are read from,
// and the session update the rules are re-applied through on a relaunch. It is
// also where the relaunch hook launch.go declares is filled.

// wire2DefaultAgent is the agent a 2.x session runs as when its create names
// none. The runtime's own default agent is `build` (docs/adr/575 section 2 reads
// its rules from `GET /api/agent/build`), so a session created with no agent gets
// the rules the runtime resolved for `build`.
const wire2DefaultAgent = "build"

func init() {
	registerWire2Route("POST", "/session", wire2Route{
		toRequest:    wire2CreateRequest,
		fromResponse: wire2SessionRoute,
	})
	// The agent list the rules are read from (and checkAgent already reads): 2.x
	// answers it under /api/agent with the directory as `location`, wrapped.
	registerWire2Route("GET", "/agent", wire2Route{
		toRequest:    wire2AgentRequest,
		fromResponse: wire2AgentListRoute,
	})
	// The session update a relaunch re-applies the rules through. The answer is
	// not decoded (a 204), so no fromResponse.
	registerWire2Route("PATCH", "/session/:id", wire2Route{
		toRequest: wire2NoBody,
	})
	wire2RelaunchHook = wire2ReapplyRules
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
// map this driver builds. Every other member, the permission rules included, is
// copied across untouched, so the order they were built in survives.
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

// wire2AgentRequest is the 2.x agent list request: 2.x names the directory
// `location` rather than `directory` (docs/adr/575), and answers the list
// wrapped.
func wire2AgentRequest(method, path string, body any) (string, any) {
	p, q := splitPath(path)
	if dir := q.Get("directory"); dir != "" {
		q.Del("directory")
		q.Set("location", dir)
	}
	return "/api" + p + querySuffix(q), body
}

// wire2AgentListRoute is a 2.x agent list unwrapped to the bare array the 1.x
// caller (and wireAgent) decodes.
func wire2AgentListRoute(path string, raw []byte) ([]byte, error) {
	return wire2Unwrap(raw), nil
}

// wire2PermissionRules is the ordered rule list the runtime resolved for an
// agent: the objects GET /api/agent lists under `permissions`, each
// `{action,effect,resource}`, kept as the raw bytes and in the order the runtime
// wrote them. It marshals as a JSON array in that order, which is what the
// create body and the relaunch PATCH send. Raw bytes and not a decoded map: a
// map would re-sort the keys inside a rule, and the last match wins (muster #696
// round 3).
type wire2PermissionRules []json.RawMessage

// wire2RulesFor reads the permission rules the running server resolved for the
// agent a session will run as. agent "" is the runtime's default agent
// (wire2DefaultAgent). The list is read on every create, never compiled in: an
// operator's configuration and the project's agents change, and the rules with
// them.
//
// A listed agent with no `permissions` key — or a server that lists no such
// agent — answers no rules, which is sent as nothing: the session then inherits
// whatever the runtime holds, exactly as a create before this part did.
func (d *Driver) wire2RulesFor(ctx context.Context, srv *server, cwd fleet.AbsolutePath, agent string) (wire2PermissionRules, error) {
	name := agent
	if name == "" {
		name = wire2DefaultAgent
	}
	var wire []wireAgent
	path := "/agent?directory=" + url.QueryEscape(string(cwd))
	if err := d.do(ctx, srv, "GET", path, nil, &wire); err != nil {
		return nil, err
	}
	for _, a := range wire {
		if a.Name == name {
			return wire2PermissionRules(a.Permissions), nil
		}
	}
	return nil, nil
}

// wire2ReapplyRules re-applies the session's permission rules to a running 2.x
// server on a relaunch (resume.go, launch.go's wire2RelaunchHook): the rules a
// park-and-wake drops, written back into the sense the server reads. It reads
// the rules the server now resolves for the session's agent — the same read a
// create makes, so a relaunch applies the operator's current configuration
// exactly as the config write beside it does — and PATCHes them on the session.
func wire2ReapplyRules(ctx context.Context, d *Driver, srv *server, rec *sessionRecord) error {
	rules, err := d.wire2RulesFor(ctx, srv, fleet.AbsolutePath(rec.Cwd), rec.Agent)
	if err != nil {
		return err
	}
	if len(rules) == 0 {
		return nil
	}
	body := map[string]any{"permissions": rules}
	return d.do(ctx, srv, "PATCH", "/session/"+url.PathEscape(rec.ID), body, nil)
}

// wire2RulesMismatchError is the refusal when the rules a 2.x session was created
// with are not the ones the runtime's create answer carries (muster #697). It is
// not a *fleet.Error: the caller got nothing wrong — the runtime broke the one
// promise the create body makes — so it is the runtime failing, not a 400.
//
// It names how many rules were sent and how many came back, and, when the counts
// match, the first position that differs. It never prints a rule's `resource`: a
// resource is a command line or a path, and this driver's errors do not carry one.
type wire2RulesMismatchError struct {
	sent, kept int
	// at is the first differing position when the counts match, -1 otherwise.
	at int
}

func (e *wire2RulesMismatchError) Error() string {
	if e.sent != e.kept {
		return fmt.Sprintf("opencode: the runtime did not keep the permission rules the session was created with: %d sent, %d kept (refusing rather than run under rules that differ)", e.sent, e.kept)
	}
	return fmt.Sprintf("opencode: the runtime did not keep the permission rules the session was created with: rule %d of %d came back different (refusing rather than run under rules that differ)", e.at+1, e.sent)
}

// wire2RulesHeld compares the rules sent in a create body with the ones the
// runtime's answer carries. An absent list and an empty one are the same fact
// (nothing was sent, nothing came back). Otherwise the two must name the same
// rules in the same order: a rule object is compared by its members, so the key
// order inside one rule does not matter, but a changed value or a reordered list
// does — the last match wins, so a reorder is a different set of rules.
func wire2RulesHeld(sent, kept wire2PermissionRules) error {
	if len(sent) == 0 && len(kept) == 0 {
		return nil
	}
	if len(sent) != len(kept) {
		return &wire2RulesMismatchError{sent: len(sent), kept: len(kept), at: -1}
	}
	for i := range sent {
		if !sameJSONValue(sent[i], kept[i]) {
			return &wire2RulesMismatchError{sent: len(sent), kept: len(kept), at: i}
		}
	}
	return nil
}

// sameJSONValue reports whether two JSON documents name the same value, ignoring
// only the order of an object's members. It decodes both — an object into a map,
// which sorts its keys — and compares the results. Whitespace between members is
// not a difference.
func sameJSONValue(a, b json.RawMessage) bool {
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}
