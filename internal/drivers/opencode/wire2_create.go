package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	fleet "github.com/futurelastic/muster"
)

// The 2.x create route and the permission rules in force on it (muster #697,
// docs/adr/575 section 2).
//
// A 2.x server answers HTTP before it has loaded its configuration, so a session
// created against that window runs under the default agent's own rules until the
// configuration arrives (wire2_readiness.go, "the window"). The design ruling on
// #575 settled HOW a session is made to run under its own rules (option A): the
// session is created with NO rule list in the create body, and the rules that are
// in force are the ones its own configuration carries.
//
// Why no list, measured on a real 2.6.6 (docs/adr/575 section 2): a rule list
// sent in the create body makes a SUBAGENT run under its PARENT's rules, not its
// own (4 of 4), where a create with no list left the child its own deny (0 of 4).
// A list copied from this driver's own posture is worse still: an ALLOW sent
// there beats an agent's own DENY, so the driver's `bypassPermissions`
// (permission.go) would turn an operator's deny into an allow.
//
// With no list to send, the one thing the driver must prove — before a session
// exists — is that the configuration it wrote is the one the runtime is running
// with, so the session's own rules (and every agent's, since any agent can
// become a subagent) are already in force at the first prompt. The proof is the
// readiness marker #696 writes into the session's configuration (its start-unique
// `external_directory` pattern): the driver reads the agent list WITH this
// session's own directory and requires the marker in every listed agent's rules.
// A server with no marker (a shared one), an agent that is not listed, a list
// that cannot be read, or a listed agent that never carries the marker all stop
// the create rather than let a session run under rules nobody can account for.
//
// The answer is then checked the other way: a create whose answer holds ANY
// stored rule list is refused, because a stored list is a rule set the
// configuration did not resolve. A relaunch makes the same proof and clears any
// rule list with an empty update, reading the session back and stopping if any
// rule is left — which also repairs a session that came from the 1.x line.
//
// This file is #697's. It registers the create route (moved out of
// wire2_session.go, which is launch's), the agent list the proof is read from,
// and the session update a relaunch clears the stored list through. It is also
// where the relaunch hook launch.go declares is filled.

func init() {
	registerWire2Route("POST", "/session", wire2Route{
		toRequest:    wire2CreateRequest,
		fromResponse: wire2SessionRoute,
	})
	// The agent list the proof is read from (and checkAgent already reads): 2.x
	// answers it under /api/agent with the directory as `location`, wrapped.
	registerWire2Route("GET", "/agent", wire2Route{
		toRequest:    wire2AgentRequest,
		fromResponse: wire2AgentListRoute,
	})
	// The configuration document, read for the `default_agent` a create that names
	// no agent runs as (docs/adr/575 section 2, ruling condition 2): the agent whose
	// rules the proof must find the marker in. 2.x has no 1.x spelling for this raw
	// route, so it is registered under its own name and its answer is unwrapped for
	// the caller to read. It is a DIFFERENT key from the config part's `/config`
	// seam route (muster #701, `GET /config`), which serves the 1.x call sites, so
	// the two never collide.
	registerWire2Route("GET", "/api/config", wire2Route{
		toRequest:    wire2ConfigRequest,
		fromResponse: wire2ConfigUnwrap,
	})
	// The session update a relaunch clears the stored rule list through. The
	// answer is not decoded (a 204), so no fromResponse.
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
// map this driver builds. Every other member is copied across untouched; since
// muster #697 sends no rule list, none rides here.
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

// wire2AgentRequest is the 2.x agent list request: 2.x takes the directory as
// `location[directory]`, an object in the query, not 1.x's bare `directory`
// (docs/adr/575; measured on 2.6.6 — a bare `?location=` is answered
// `400 Expected object at ["location"]`, muster #697 landing review).
func wire2AgentRequest(method, path string, body any) (string, any) {
	p, q := splitPath(path)
	if dir := q.Get("directory"); dir != "" {
		return "/api" + p + wire2LocationQuery(q, dir), body
	}
	return "/api" + p + querySuffix(q), body
}

// wire2ConfigRequest is the 2.x configuration request, under its raw 2.x name
// (`/api/config`, already under `/api` — NOT the 1.x spelling the other routes
// are written in), so only its bare `directory` is moved to the object 2.x wants;
// the path itself is kept. Like the agent list, it takes the directory as
// `location[directory]`.
func wire2ConfigRequest(method, path string, body any) (string, any) {
	p, q := splitPath(path)
	if dir := q.Get("directory"); dir != "" {
		return p + wire2LocationQuery(q, dir), body
	}
	return path, body
}

// wire2LocationQuery renders a request query with the session directory written
// the way 2.x takes it: `location[directory]=<dir>`, an object where 1.x sent a
// bare `directory` (docs/adr/575 measured on 2.6.6; `?location=<dir>` is refused
// `400 Expected object at ["location"]`). The brackets are written LITERALLY, not
// through url.Values, which would percent-encode them
// (`location%5Bdirectory%5D`) — the form measured is the literal one (muster #697
// landing review). Any other member of q is kept, after the location.
func wire2LocationQuery(q url.Values, dir string) string {
	q.Del("directory")
	q.Del("location[directory]")
	loc := "location[directory]=" + url.QueryEscape(dir)
	if rest := q.Encode(); rest != "" {
		loc += "&" + rest
	}
	return "?" + loc
}

// wire2ConfigUnwrap strips the `{data: ...}` wrapper from a raw 2.x
// configuration answer, leaving the list of directory and document entries for
// the caller to read. It names no 1.x shape because 2.x has no 1.x spelling for
// this route.
func wire2ConfigUnwrap(path string, raw []byte) ([]byte, error) {
	return wire2Unwrap(raw), nil
}

// wire2AgentListRoute is a 2.x agent list unwrapped to the bare array the 1.x
// caller (and wireAgent) decodes.
func wire2AgentListRoute(path string, raw []byte) ([]byte, error) {
	return wire2Unwrap(raw), nil
}

// wire2BuildAgent is the agent a 2.x create runs as when neither the create nor
// the configuration names one (docs/adr/575 section 2: "The default agent is the
// configuration's own default, and `build` only when the configuration names
// none"). 2.6.6 lists it as `id:"build"`, `name:"Build"`, so it is required by
// the same id a create would name (muster #697 landing review).
const wire2BuildAgent = "build"

// wire2ConfigEntry is one entry of the 2.x configuration answer: a directory or a
// document carrying the configuration it resolves to under `info` (docs/adr/575;
// muster #701 reads the same list for the configured model).
type wire2ConfigEntry struct {
	Type string          `json:"type"`
	Info json.RawMessage `json:"info"`
}

// wire2ConfigDefaultAgent reads the `default_agent` a 2.x configuration names
// (docs/adr/575 section 2): the agent a create that names none runs as, and so
// the agent whose listing the proof must find (ruling condition 2). The answer is
// a list of directory and document entries; the documents are in precedence order
// with later entries taking over earlier ones (the same order #701 reads the
// configured model in), so the LAST document that names a non-empty
// `default_agent` is the one in force. A document that is not readable, or names
// no agent, is skipped; ok is false when no document names one, so the caller
// falls back to wire2BuildAgent.
func wire2ConfigDefaultAgent(entries []wire2ConfigEntry) (string, bool) {
	agent, found := "", false
	for _, e := range entries {
		if e.Type != "document" || len(e.Info) == 0 {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(e.Info, &fields); err != nil {
			continue
		}
		var s string
		if err := json.Unmarshal(fields["default_agent"], &s); err != nil || s == "" {
			continue
		}
		agent, found = s, true
	}
	return agent, found
}

// wire2DefaultAgent is the agent a 2.x create that named none runs as: the
// configuration's own `default_agent`, or wire2BuildAgent when the configuration
// names none (docs/adr/575 section 2). The read failing — an older server with no
// configuration route, an unreadable answer — also falls back to
// wire2BuildAgent: this is only the agent the proof requires to be LISTED, while
// the marker itself must be in EVERY listed agent's rules
// (wire2ProveRulesInForce), so a wrong fallback cannot let a session through with
// unchecked rules.
func (d *Driver) wire2DefaultAgent(ctx context.Context, srv *server, cwd fleet.AbsolutePath) string {
	var entries []wire2ConfigEntry
	path := "/api/config?directory=" + url.QueryEscape(string(cwd))
	if err := d.do(ctx, srv, "GET", path, nil, &entries); err != nil {
		return wire2BuildAgent
	}
	if agent, ok := wire2ConfigDefaultAgent(entries); ok {
		return agent
	}
	return wire2BuildAgent
}

// wire2NoMarkerError is the refusal when the 2.x server holds no readiness marker
// for this start (muster #697, ruling condition 2). Without the marker the driver
// cannot prove the configuration it wrote is the one the runtime is running
// with, so it cannot promise the session's rules are in force. A shared server
// is the usual case: it serves every session from one configuration and writes
// no per-session marker.
type wire2NoMarkerError struct{}

func (e *wire2NoMarkerError) Error() string {
	return "create: the 2.x server holds no readiness marker for this start, so this driver cannot prove the session's " +
		"permission rules are in force before its first prompt (a shared server has no per-session marker); refusing rather " +
		"than create a session that may run without them"
}

// wire2AgentListUnreadableError is the refusal when the runtime answers the agent
// list with nothing a driver can read (muster #697, ruling condition 2). The
// runtime always has agents of its own, so an empty or unusable answer is "this
// driver could not tell", and here that is a refusal: with no list there is no
// proof.
type wire2AgentListUnreadableError struct{}

func (e *wire2AgentListUnreadableError) Error() string {
	return "create: the runtime listed no agents this driver can read, so it cannot prove the session's permission rules " +
		"are in force; refusing rather than create a session that may run without them"
}

// wire2AgentNotListedError is the refusal when the agent a create named is not one
// the runtime lists (muster #697, ruling condition 2). It is matched on the
// agent's ID, the spelling a create names it by.
type wire2AgentNotListedError struct {
	agent string
	// names are the listed agents, for the closest-match hint.
	names []string
}

func (e *wire2AgentNotListedError) Error() string {
	msg := fmt.Sprintf("create: agent %q is not in the runtime's own agent list", e.agent)
	// The edit-distance helper belongs to the model catalog but works on any list
	// of short names.
	if near := modelCatalog(e.names).closest(e.agent, 3); len(near) > 0 {
		msg += "; closest: " + strings.Join(quoteAll(near), ", ")
	}
	return msg
}

// wire2MarkerMissingError is the refusal when a listed agent does not carry this
// start's readiness marker (muster #697, ruling condition 1). Every listed agent
// must, because any agent can become a subagent and would then run under rules
// the configuration did not resolve. A listed agent that never carries the marker
// is stopped and reported rather than skipped: skipping it silently would let a
// subagent run under rules nobody checked.
type wire2MarkerMissingError struct {
	// agents are the listed agents whose rules do not carry the marker.
	agents []string
}

func (e *wire2MarkerMissingError) Error() string {
	return "create: this start's configuration is not in force for every agent the runtime lists: agent(s) " +
		strings.Join(quoteAll(e.agents), ", ") + " do not carry this start's readiness marker, so a session (or a " +
		"subagent) running as one of them would run under permission rules the configuration did not resolve; stopping " +
		"rather than skipping the agent silently (muster #697, the #575 ruling)"
}

// wire2RulesStoredError is the refusal when a session holds a stored permission
// rule list (muster #697, ruling conditions 3 and 4). Under the #575 ruling the
// rules in force are the ones the session's own configuration resolves; a list
// the runtime STORED on the session (from a create body, or an old 1.x-era
// update) is a rule set the configuration did not resolve, so the session would
// run under rules this driver cannot account for. where says which check found
// it.
type wire2RulesStoredError struct {
	where string
	n     int
}

func (e *wire2RulesStoredError) Error() string {
	return fmt.Sprintf("opencode: the runtime stored a permission rule list on the session (%d rule(s) after %s); the "+
		"session's rules must come from its own configuration, not a list stored on it, so this driver refuses rather "+
		"than run it under rules it cannot account for", e.n, e.where)
}

// wire2RefuseStoredRules is condition 3 of the #575 ruling as one check: a
// session that came back holding any stored rule list is refused. A create body
// must carry no list, and a list the runtime stored anywhere else (a 1.x-era
// update, a list re-added after the relaunch's empty PATCH) is the same fact. The
// create and the relaunch both go through here so a gated test can exercise the
// exact predicate they run (muster #697). where names the check that found it.
func wire2RefuseStoredRules(sess *wireSession, where string) error {
	if n := len(sess.Permissions); n > 0 {
		return &wire2RulesStoredError{where: where, n: n}
	}
	return nil
}

// wire2ProveRulesInForce is the proof a 2.x create and a relaunch both make before
// a session exists (muster #697, the #575 ruling's option A). It reads the agent
// list WITH the session's own directory — the same read checkAgent makes — and
// requires this start's readiness marker in every listed agent's rules. requiredAgent,
// when non-empty, is the agent a create named: it must be listed, matched on its
// ID. When it is empty — a create that named no agent, or a relaunch of a session
// that recorded none — it resolves to the configuration's own default agent
// (wire2DefaultAgent, `build` only when none is named), so the agent the session
// will actually run as is the one required to be listed.
//
// The marker is the start-unique `external_directory` pattern #696 wrote into the
// session's configuration (wire2_readiness.go). Finding it in an agent's rules is
// the same fact as the `agent.updated` event: the configuration this start wrote
// is the one the runtime is running with, so the session's rules are already in
// force. Unlike the start's wait (waitForConfigLoaded), which reads with no
// directory and accepts the marker anywhere, this requires it per agent: the
// marker could be in one agent's rules while another — one a subagent could run
// as — resolved none of the configuration.
func (d *Driver) wire2ProveRulesInForce(ctx context.Context, srv *server, cwd fleet.AbsolutePath, requiredAgent string) error {
	if srv.wireToken == "" {
		return &wire2NoMarkerError{}
	}
	if requiredAgent == "" {
		requiredAgent = d.wire2DefaultAgent(ctx, srv, cwd)
	}
	var wire []wireAgent
	path := "/agent?directory=" + url.QueryEscape(string(cwd))
	if err := d.do(ctx, srv, "GET", path, nil, &wire); err != nil {
		return fmt.Errorf("opencode: the agent list could not be read, so this start cannot prove the session's permission "+
			"rules are in force: %w", err)
	}
	if len(wire) == 0 {
		return &wire2AgentListUnreadableError{}
	}
	if requiredAgent != "" {
		names := make([]string, 0, len(wire))
		found := false
		for _, a := range wire {
			names = append(names, agentLabel(a))
			if agentMatches(a.ID, a.Name, requiredAgent) {
				found = true
				break
			}
		}
		if !found {
			return &wire2AgentNotListedError{agent: requiredAgent, names: names}
		}
	}
	var missing []string
	for _, a := range wire {
		if !wire2CarriesMarker(a.Permissions, srv.wireToken) {
			missing = append(missing, agentLabel(a))
		}
	}
	if len(missing) > 0 {
		return &wire2MarkerMissingError{agents: missing}
	}
	return nil
}

// wire2CarriesMarker reports whether an agent's resolved rules carry this start's
// readiness marker: the marker token appears in some rule's `resource`. The token
// is start-unique (16 random bytes), so a match is this start's marker and not a
// previous one's.
func wire2CarriesMarker(perms []json.RawMessage, token string) bool {
	for _, p := range perms {
		var rule struct {
			Resource string `json:"resource"`
		}
		if json.Unmarshal(p, &rule) == nil && strings.Contains(rule.Resource, token) {
			return true
		}
	}
	return false
}

// agentLabel is how an agent is named in a driver error: its ID when it has one
// (2.x), its display Name otherwise (1.x).
func agentLabel(a wireAgent) string {
	if a.ID != "" {
		return a.ID
	}
	return a.Name
}

// wire2ReapplyRules makes the relaunch proof and clears any stored rule list on a
// running 2.x server (resume.go, launch.go's wire2RelaunchHook; muster #697,
// ruling condition 4). A park-and-wake, or a session that came from the 1.x line,
// can carry a rule list stored on the session; the rules that must be in force are
// the ones the configuration resolves. So it: makes the same proof a create makes
// (the marker is in every listed agent's rules), clears the stored list with an
// empty update, reads the session back, and stops if any rule is left.
func wire2ReapplyRules(ctx context.Context, d *Driver, srv *server, rec *sessionRecord) error {
	// The agent the session will run as: the one the runtime reported at create,
	// or, when it recorded none, the one the create asked for. Either empty means
	// the session runs as the configuration's default, which the proof resolves.
	agent := rec.Agent
	if agent == "" {
		agent = rec.SpecAgent
	}
	if err := d.wire2ProveRulesInForce(ctx, srv, fleet.AbsolutePath(rec.Cwd), agent); err != nil {
		return err
	}
	path := "/session/" + url.PathEscape(rec.ID)
	if err := d.do(ctx, srv, "PATCH", path, map[string]any{"permissions": []any{}}, nil); err != nil {
		return err
	}
	var sess wireSession
	if err := d.do(ctx, srv, "GET", path, nil, &sess); err != nil {
		return err
	}
	return wire2RefuseStoredRules(&sess, "the relaunch update")
}
