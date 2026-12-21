package opencode

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// These exercise #697's part of the 2.x seam against the stand-in 2.x server
// (wire2_exchange_test.go): the create route carries the permission rules the
// server resolved for the session's agent, the answer is compared with what was
// sent, and a relaunch re-applies the rules through the session update. No real
// binary is needed.

// TestWire2Create_AgentRouteMovesTheDirectoryToLocation pins the agent-list
// translation the rules are read from: 2.x names the directory `location`.
func TestWire2Create_AgentRouteMovesTheDirectoryToLocation(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		if path != "/api/agent" {
			t.Errorf("the 2.x server was asked %q, want /api/agent", path)
		}
		w.Write([]byte(`{"data":[{"name":"build","permissions":[{"action":"shell","effect":"deny","resource":"*"}]}]}`))
	}}
	d, srv := newWire2Driver(t, s)

	var got []wireAgent
	if err := d.do(context.Background(), srv, "GET", "/agent?directory=%2Fw", nil, &got); err != nil {
		t.Fatalf("do: %v", err)
	}
	if s.lastPath != "/api/agent" {
		t.Errorf("the request path reached the server as %q", s.lastPath)
	}
	if len(got) != 1 || got[0].Name != "build" || len(got[0].Permissions) != 1 {
		t.Fatalf("the unwrapped list decoded as %+v", got)
	}
}

// TestWire2Create_RulesAreReadForTheSessionsAgentInOrder pins the resolver: the
// rules are the ones the runtime holds for the named agent, in the order it wrote
// them (the last match wins), and an unnamed agent resolves to the runtime's
// default (`build`).
func TestWire2Create_RulesAreReadForTheSessionsAgentInOrder(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[
			{"name":"build","permissions":[{"action":"shell","effect":"deny","resource":"nope"},{"action":"shell","effect":"allow","resource":"*"}]},
			{"name":"coder","permissions":[{"action":"edit","effect":"ask","resource":"*"}]}
		]}`))
	}}
	d, srv := newWire2Driver(t, s)

	keys := func(rules wire2PermissionRules) []string {
		var out []string
		for _, r := range rules {
			var m map[string]string
			if err := json.Unmarshal(r, &m); err != nil {
				t.Fatalf("rule %s is not an object: %v", r, err)
			}
			out = append(out, m["action"]+"/"+m["effect"])
		}
		return out
	}

	named, err := d.wire2RulesFor(context.Background(), srv, fleet.AbsolutePath("/w"), "coder")
	if err != nil {
		t.Fatalf("wire2RulesFor(coder): %v", err)
	}
	if got, want := keys(named), []string{"edit/ask"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the named agent's rules = %v, want %v", got, want)
	}

	// An empty agent is the runtime's default, whose rules the ADR reads from
	// `build`; the order the runtime wrote them in is kept.
	def, err := d.wire2RulesFor(context.Background(), srv, fleet.AbsolutePath("/w"), "")
	if err != nil {
		t.Fatalf("wire2RulesFor(default): %v", err)
	}
	if got, want := keys(def), []string{"shell/deny", "shell/allow"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the default agent's rules = %v, want %v", got, want)
	}

	// An agent the runtime does not list resolves to no rules, which is sent as
	// nothing, never a guess.
	none, err := d.wire2RulesFor(context.Background(), srv, fleet.AbsolutePath("/w"), "absent")
	if err != nil {
		t.Fatalf("wire2RulesFor(absent): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("an unlisted agent resolved to %d rules, want none", len(none))
	}
}

// TestWire2Create_RulesRideOnTheCreateBodyInOrder pins that the rules the driver
// put on the create map survive the seam's translation into the 2.x body, in the
// order they were built.
func TestWire2Create_RulesRideOnTheCreateBodyInOrder(t *testing.T) {
	rules := wire2PermissionRules{
		json.RawMessage(`{"action":"shell","effect":"deny","resource":"*"}`),
		json.RawMessage(`{"action":"shell","effect":"allow","resource":"echo *"}`),
	}
	body := map[string]any{"title": "t", "permissions": rules}

	p, b := wire2CreateRequest("POST", "/session?directory=%2Fw", body)
	if p != "/api/session" {
		t.Fatalf("the create request went to %q", p)
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var sent struct {
		Location    map[string]any `json:"location"`
		Permissions []map[string]string
	}
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatalf("the translated body %s is not JSON: %v", raw, err)
	}
	if sent.Location["directory"] != "/w" {
		t.Errorf("the directory did not move into location: %s", raw)
	}
	want := []string{"shell/deny", "shell/allow"}
	var got []string
	for _, r := range sent.Permissions {
		got = append(got, r["action"]+"/"+r["effect"])
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the rules reached the body as %v, want %v (body %s)", got, want, raw)
	}
}

// TestWire2Create_AnAnswerThatDiffersIsRefused pins the comparison: what the
// runtime echoed must be the rules that were sent, in order, and anything else is
// refused rather than accepted silently.
func TestWire2Create_AnAnswerThatDiffersIsRefused(t *testing.T) {
	rule := func(s string) json.RawMessage { return json.RawMessage(s) }
	sent := wire2PermissionRules{rule(`{"action":"shell","effect":"deny","resource":"*"}`)}

	cases := []struct {
		name string
		kept wire2PermissionRules
		ok   bool
	}{
		{"verbatim", wire2PermissionRules{rule(`{"action":"shell","effect":"deny","resource":"*"}`)}, true},
		// A rule object is compared by its members, so the key order 2.x happens
		// to answer with does not matter.
		{"reordered keys in a rule", wire2PermissionRules{rule(`{"resource":"*","effect":"deny","action":"shell"}`)}, true},
		{"a different effect", wire2PermissionRules{rule(`{"action":"shell","effect":"allow","resource":"*"}`)}, false},
		{"an extra rule", wire2PermissionRules{
			rule(`{"action":"shell","effect":"deny","resource":"*"}`),
			rule(`{"action":"shell","effect":"allow","resource":"*"}`),
		}, false},
		{"nothing kept", wire2PermissionRules{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := wire2RulesHeld(sent, tc.kept)
			if tc.ok && err != nil {
				t.Fatalf("a kept answer was refused: %v", err)
			}
			if !tc.ok {
				var mm *wire2RulesMismatchError
				if err == nil {
					t.Fatalf("a differing answer was accepted")
				}
				if !asMismatch(err, &mm) {
					t.Fatalf("the refusal is %T, want *wire2RulesMismatchError", err)
				}
				if strings.Contains(err.Error(), "*") || strings.Contains(err.Error(), "shell") {
					t.Errorf("the refusal leaked a rule: %v", err)
				}
			}
		})
	}

	// A reorder is a different set of rules: the last match wins.
	reordered := wire2PermissionRules{
		rule(`{"action":"shell","effect":"allow","resource":"*"}`),
		rule(`{"action":"shell","effect":"deny","resource":"*"}`),
	}
	twoSent := wire2PermissionRules{
		rule(`{"action":"shell","effect":"deny","resource":"*"}`),
		rule(`{"action":"shell","effect":"allow","resource":"*"}`),
	}
	if err := wire2RulesHeld(twoSent, reordered); err == nil {
		t.Errorf("a reordered rule list was accepted")
	}

	// Absent and empty are the same fact.
	if err := wire2RulesHeld(nil, nil); err != nil {
		t.Errorf("nothing sent and nothing kept was refused: %v", err)
	}
}

// TestWire2Create_ReapplyRulesUpdatesTheSession pins the relaunch hook: the rules
// the server now resolves for the session's agent are PATCHed into the session,
// through the 2.x session update.
func TestWire2Create_ReapplyRulesUpdatesTheSession(t *testing.T) {
	var patched, patchedBody string
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/agent":
			w.Write([]byte(`{"data":[{"name":"coder","permissions":[{"action":"edit","effect":"allow","resource":"*"}]}]}`))
		case "/api/session/ses_1":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}}
	d, srv := newWire2Driver(t, s)

	rec := &sessionRecord{ID: "ses_1", Cwd: "/w", Agent: "coder"}
	if err := wire2ReapplyRules(context.Background(), d, srv, rec); err != nil {
		t.Fatalf("wire2ReapplyRules: %v", err)
	}
	// The last request the server saw is the session update.
	patched, patchedBody = s.lastPath, s.lastBody
	if patched != "/api/session/ses_1" {
		t.Fatalf("the rules were re-applied to %q, want /api/session/ses_1", patched)
	}
	var body struct {
		Permissions []map[string]string
	}
	if err := json.Unmarshal([]byte(patchedBody), &body); err != nil {
		t.Fatalf("the PATCH body %q is not JSON: %v", patchedBody, err)
	}
	if len(body.Permissions) != 1 || body.Permissions[0]["action"] != "edit" {
		t.Errorf("the PATCH carried %s, want the resolved rules", patchedBody)
	}
}

// TestWire2Create_ReapplyWithNoRulesSendsNothing pins that a session whose agent
// resolves to no rules is left alone on a relaunch, not PATCHed with a guess.
func TestWire2Create_ReapplyWithNoRulesSendsNothing(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		if path != "/api/agent" {
			t.Errorf("an unexpected request reached the server: %q", path)
		}
		w.Write([]byte(`{"data":[{"name":"build"}]}`))
	}}
	d, srv := newWire2Driver(t, s)

	rec := &sessionRecord{ID: "ses_1", Cwd: "/w"}
	if err := wire2ReapplyRules(context.Background(), d, srv, rec); err != nil {
		t.Fatalf("wire2ReapplyRules: %v", err)
	}
	// The only request a ruleless session may make is the agent lookup; had a
	// PATCH gone out, it would be the last one the server saw.
	if s.lastPath != "/api/agent" {
		t.Errorf("a session with no rules was sent %q, want only /api/agent", s.lastPath)
	}
}

// agentRule is the agent list one create's rules are read from: the named agent
// holds exactly the rules given, in order.
func agentListAnswer(name string, rules ...string) string {
	var quoted []string
	quoted = append(quoted, rules...)
	return `{"data":[{"name":"` + name + `","permissions":[` + strings.Join(quoted, ",") + `]}]}`
}

// TestWire2Create_CreateSendsTheResolvedRulesAndKeepsTheAnswer pins the whole
// create path over the stand-in: the driver reads the rules the server resolved
// for the session's agent, sends them on the create body, and accepts a session
// only if the answer echoes the same rules.
func TestWire2Create_CreateSendsTheResolvedRulesAndKeepsTheAnswer(t *testing.T) {
	rule := `{"action":"shell","effect":"deny","resource":"*"}`
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/agent":
			w.Write([]byte(agentListAnswer("coder", rule)))
		case "/api/session":
			w.Write([]byte(`{"data":{"id":"ses_new","title":"t","agent":"coder","location":{"directory":"/w"},"permissions":[` + rule + `]}}`))
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}}
	d, _ := newWire2Driver(t, s)

	sess, err := d.Create(context.Background(), fleet.Request{}, "key-1", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath("/w"), Name: "t", Agent: "coder",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sess.ID != "ses_new" {
		t.Errorf("Create returned %+v", sess)
	}
	// The last request the server saw is the create; the caller's own map is
	// never touched.
	createBody := s.lastBody
	var sent struct {
		Permissions []map[string]string
	}
	if err := json.Unmarshal([]byte(createBody), &sent); err != nil {
		t.Fatalf("the create body %q is not JSON: %v", createBody, err)
	}
	if len(sent.Permissions) != 1 || sent.Permissions[0]["effect"] != "deny" || sent.Permissions[0]["action"] != "shell" {
		t.Errorf("the create body carried %s, want the agent's own deny rule", createBody)
	}
}

// TestWire2Create_CreateRefusesAnAnswerThatDiffers pins the guard on the create:
// a session the runtime hands back holding rules other than the ones it was
// created with is refused, so it is never announced to run under the wrong rules.
func TestWire2Create_CreateRefusesAnAnswerThatDiffers(t *testing.T) {
	rule := `{"action":"shell","effect":"deny","resource":"*"}`
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/agent":
			w.Write([]byte(agentListAnswer("coder", rule)))
		case "/api/session":
			// The runtime silently dropped the deny: an allow came back instead.
			w.Write([]byte(`{"data":{"id":"ses_new","title":"t","agent":"coder","location":{"directory":"/w"},"permissions":[{"action":"shell","effect":"allow","resource":"*"}]}}`))
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}}
	d, _ := newWire2Driver(t, s)

	_, err := d.Create(context.Background(), fleet.Request{}, "key-1", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath("/w"), Name: "t", Agent: "coder",
	})
	if err == nil {
		t.Fatalf("a create whose answer differed was accepted")
	}
	var mm *wire2RulesMismatchError
	if !asMismatch(err, &mm) {
		t.Fatalf("the refusal is %v (%T), want *wire2RulesMismatchError", err, err)
	}
}

func asMismatch(err error, target **wire2RulesMismatchError) bool {
	mm, ok := err.(*wire2RulesMismatchError)
	if ok {
		*target = mm
	}
	return ok
}
