package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// These exercise #697's part of the 2.x seam against the stand-in 2.x server
// (wire2_exchange_test.go), under the design ruling on #575 (option A): a create
// sends NO permission rule list, and what the driver proves before a session
// exists is that the configuration this start wrote is the one the runtime is
// running with — every agent it lists carries this start's readiness marker. A
// create answer that holds any stored rule list is refused, and a relaunch clears
// any stored list with an empty update and reads the session back. No real binary
// is needed.

// wire2TestToken is the readiness marker token a proven stand-in server holds, as
// #696's start would have written it into the session's configuration and onto
// srv.wireToken.
const wire2TestToken = "muster-readiness-deadbeef"

// markerRule is the start-unique inert rule #696 writes (wire2_readiness.go): an
// `external_directory` deny whose resource carries the token, so a listing that
// carries it proves the configuration this start wrote is in force.
func markerRule(token string) string {
	return `{"action":"external_directory","effect":"deny","resource":"` + token + `/*"}`
}

// agentListAnswer is one agent the runtime lists, carrying the given rules (each
// an already-marshalled object). The agent is listed under an id and a display
// name that differ, as 2.6.6 lists `id:"build"`, `name:"Build"`, so a lookup that
// matched on the display name would fail.
func agentListAnswer(id, name string, rules ...string) string {
	return `{"data":[{"id":"` + id + `","name":"` + name + `","permissions":[` + strings.Join(rules, ",") + `]}]}`
}

// configAnswer is a 2.x configuration answer (docs/adr/575, muster #701): a list
// of directory and document entries, the documents in precedence order. Each
// field is passed already quoted, as `"default_agent":"plan"`.
func configAnswer(docs ...string) string {
	var b strings.Builder
	b.WriteString(`{"data":[{"type":"directory","info":{}}`)
	for _, d := range docs {
		b.WriteString(`,{"type":"document","info":{` + d + `}}`)
	}
	b.WriteString(`]}`)
	return b.String()
}

// wire2CatalogReply answers the three sources a 2.x catalog read merges (muster
// #701, fetchCatalogWire2): the configuration document, the provider route and
// the model route. A create on 2.x reads the catalog before the proof
// (checkProviders, ops.go), so every stand-in that drives Create must answer it,
// or it falls into its "unexpected path" arm. It lists one provider model, so an
// unpinned create has a usable catalog. It reports whether it answered path.
func wire2CatalogReply(w http.ResponseWriter, path string) bool {
	switch path {
	case "/api/config":
		// The configuration document: no `providers`, a readable "none here".
		w.Write([]byte(`{"data":[{"type":"document","info":{}}]}`))
	case "/api/provider":
		// The provider route: one usable provider with one model.
		w.Write([]byte(`{"data":[{"id":"prov","models":["m"]}]}`))
	case "/api/model":
		// The model route: measured only as an empty array.
		w.Write([]byte(`{"data":[]}`))
	default:
		return false
	}
	return true
}

// newProvenWire2Driver is the stand-in 2.x server set up the way the proof needs:
// this start wrote a readiness marker (its token held on the server), and the
// caller's reply gives every agent it lists the marker in its rules.
func newProvenWire2Driver(t *testing.T, s *wire2StandIn) (*Driver, *server) {
	t.Helper()
	d, srv := newWire2Driver(t, s)
	srv.wireToken = wire2TestToken
	return d, srv
}

// wire2WantDirectory is the query a 2.x directory-scoped read carries for cwd:
// the literal bracketed form the runtime is measured to accept, over the directory
// resolved the way the driver resolves it (muster #704 finding 4). It is computed
// rather than written out because the resolved directory is platform-shaped —
// Windows cleans `/w` to `\w`, so a hardcoded `%2Fw` holds only on Unix. The
// resolution itself is pinned by TestWire2Workdir_ResolvesTheLinkOn2xAndLeavesThePath
// and TestWire2Create_DirectoryScopedReadsUseTheResolvedDirectory; this helper only
// lets the seam tests assert the escaping and the bracket form on any platform.
func wire2WantDirectory(cwd fleet.AbsolutePath) string {
	return "location[directory]=" + url.QueryEscape(string(wire2Workdir(wire2, cwd)))
}

// TestWire2Create_AgentRouteMovesTheDirectoryToLocation pins the agent-list
// translation the proof is read through: 2.x takes the directory as
// `location[directory]` (a bare `location` is answered 400, muster #697 landing
// review), and the list is looked up by the agent's ID. The directory is also
// resolved the way the seam resolves it (muster #704 finding 4), so the expected
// query is computed rather than written out: the resolved form is
// platform-shaped, and a hardcoded `%2Fw` holds only on Unix.
func TestWire2Create_AgentRouteMovesTheDirectoryToLocation(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		if path != "/api/agent" {
			t.Errorf("the 2.x server was asked %q, want /api/agent", path)
		}
		w.Write([]byte(agentListAnswer("build", "Build", markerRule(wire2TestToken))))
	}}
	d, srv := newWire2Driver(t, s)

	var got []wireAgent
	if err := d.do(context.Background(), srv, "GET", "/agent?directory=%2Fw", nil, &got); err != nil {
		t.Fatalf("do: %v", err)
	}
	if s.lastPath != "/api/agent" {
		t.Errorf("the request path reached the server as %q", s.lastPath)
	}
	if want := wire2WantDirectory(fleet.AbsolutePath("/w")); s.lastQuery != want {
		t.Errorf("the directory reached the server as %q, want %q (the literal brackets the runtime is measured to accept; a bare location is answered 400)", s.lastQuery, want)
	}
	if len(got) != 1 || got[0].ID != "build" || got[0].Name != "Build" || len(got[0].Permissions) != 1 {
		t.Fatalf("the unwrapped list decoded as %+v", got)
	}
}

// TestWire2Create_ProofRefusesAServerWithNoMarker pins the first refusal: a
// server that holds no readiness marker for this start (a shared one) has no way
// to prove the configuration is in force, so the proof refuses before any read.
func TestWire2Create_ProofRefusesAServerWithNoMarker(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(agentListAnswer("build", "Build", markerRule(wire2TestToken))))
	}}
	d, srv := newWire2Driver(t, s) // a shared server: no wireToken

	err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), "build")
	var noMarker *wire2NoMarkerError
	if !errors.As(err, &noMarker) {
		t.Fatalf("proof = %v (%T), want *wire2NoMarkerError", err, err)
	}
}

// TestWire2Create_ProofRefusesAnAgentThatIsNotListed pins condition 2's listing
// check: the agent a create named must be one the runtime lists, matched on its
// ID — the spelling a create names by, never the display name.
func TestWire2Create_ProofRefusesAnAgentThatIsNotListed(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(agentListAnswer("build", "Build", markerRule(wire2TestToken))))
	}}
	d, srv := newProvenWire2Driver(t, s)

	err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), "coder")
	var notListed *wire2AgentNotListedError
	if !errors.As(err, &notListed) {
		t.Fatalf("proof = %v (%T), want *wire2AgentNotListedError", err, err)
	}
	if notListed.agent != "coder" {
		t.Errorf("the refusal names %q, want coder", notListed.agent)
	}
	// The agent that IS listed passes when named by its ID...
	if err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), "build"); err != nil {
		t.Errorf("the listed agent's ID was refused: %v", err)
	}
	// ...and its display name is NOT a spelling a create can use: matching on the
	// display name would accept this, hiding that 2.6.6 would have echoed it and
	// then run the default agent (muster #362).
	if err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), "Build"); err == nil {
		t.Errorf("an agent was accepted by its display name, want matched on ID")
	}
}

// TestWire2Create_ProofRefusesAnAgentWithoutTheMarker pins condition 1: every
// listed agent must carry this start's marker, because any of them can become a
// subagent. One that does not is stopped and reported, never skipped silently.
func TestWire2Create_ProofRefusesAnAgentWithoutTheMarker(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[
			{"id":"build","name":"Build","permissions":[` + markerRule(wire2TestToken) + `]},
			{"id":"coder","name":"Coder","permissions":[{"action":"shell","effect":"deny","resource":"nope"}]}
		]}`))
	}}
	d, srv := newProvenWire2Driver(t, s)

	err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), "build")
	var missing *wire2MarkerMissingError
	if !errors.As(err, &missing) {
		t.Fatalf("proof = %v (%T), want *wire2MarkerMissingError", err, err)
	}
	if len(missing.agents) != 1 || missing.agents[0] != "coder" {
		t.Errorf("the refused agents are %v, want [coder]", missing.agents)
	}
}

// TestWire2Create_ProofResolvesTheConfiguredDefaultAgent pins condition 2's other
// half: a create that named no agent runs as the configuration's own default
// agent (docs/adr/575 section 2), so the proof requires THAT agent to be listed —
// not `build`. Here the configuration names `plan` and only `plan` is listed; a
// fallback to `build` would refuse, so passing proves the configured default was
// read. The configuration is read with the session's own directory, as the agent
// list is.
func TestWire2Create_ProofResolvesTheConfiguredDefaultAgent(t *testing.T) {
	var configQuery string
	s := &wire2StandIn{}
	s.reply = func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			configQuery = s.lastQuery
			w.Write([]byte(configAnswer(`"default_agent":"plan"`)))
		case "/api/agent":
			w.Write([]byte(agentListAnswer("plan", "Plan", markerRule(wire2TestToken))))
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}
	d, srv := newProvenWire2Driver(t, s)

	if err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), ""); err != nil {
		t.Fatalf("the configured default agent was refused: %v", err)
	}
	if want := wire2WantDirectory(fleet.AbsolutePath("/w")); configQuery != want {
		t.Errorf("the configuration was read with %q, want %q (the session's own directory in the 2.x bracketed form)", configQuery, want)
	}
}

// TestWire2Create_ProofRefusesAConfigDefaultThatIsNotListed pins that the agent
// the configuration names as its default must be one the runtime lists: a session
// that will run as it would otherwise run under an agent the proof never checked.
func TestWire2Create_ProofRefusesAConfigDefaultThatIsNotListed(t *testing.T) {
	s := &wire2StandIn{}
	s.reply = func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			w.Write([]byte(configAnswer(`"default_agent":"plan"`)))
		case "/api/agent":
			w.Write([]byte(agentListAnswer("build", "Build", markerRule(wire2TestToken))))
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}
	d, srv := newProvenWire2Driver(t, s)

	err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), "")
	var notListed *wire2AgentNotListedError
	if !errors.As(err, &notListed) {
		t.Fatalf("proof = %v (%T), want *wire2AgentNotListedError", err, err)
	}
	if notListed.agent != "plan" {
		t.Errorf("the refusal names %q, want plan (the configuration's default)", notListed.agent)
	}
}

// TestWire2Create_ProofFallsBackToBuildWhenNoDefaultAgentIsNamed pins the
// fallback: when no document in the configuration names a default agent, the
// session runs as `build` (docs/adr/575 section 2), which the proof then requires
// to be listed.
func TestWire2Create_ProofFallsBackToBuildWhenNoDefaultAgentIsNamed(t *testing.T) {
	s := &wire2StandIn{}
	s.reply = func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/config":
			// A document that names a model but no default agent.
			w.Write([]byte(configAnswer(`"model":"a/b"`)))
		case "/api/agent":
			w.Write([]byte(agentListAnswer("build", "Build", markerRule(wire2TestToken))))
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}
	d, srv := newProvenWire2Driver(t, s)

	if err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), ""); err != nil {
		t.Fatalf("the build fallback was refused: %v", err)
	}
}

// TestWire2Create_ProofRefusesAnUnreadableList pins condition 2's other half: a
// runtime that lists no agents this driver can read gives no proof, so the
// create is refused rather than run under rules nobody checked.
func TestWire2Create_ProofRefusesAnUnreadableList(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[]}`))
	}}
	d, srv := newProvenWire2Driver(t, s)

	err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), "")
	var unreadable *wire2AgentListUnreadableError
	if !errors.As(err, &unreadable) {
		t.Fatalf("proof = %v (%T), want *wire2AgentListUnreadableError", err, err)
	}
}

// TestWire2Create_ProofPassesWhenEveryAgentCarriesTheMarker pins the positive
// case, for a create that named an agent and for a relaunch that named none.
func TestWire2Create_ProofPassesWhenEveryAgentCarriesTheMarker(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[
			{"id":"build","name":"Build","permissions":[` + markerRule(wire2TestToken) + `]},
			{"id":"coder","name":"Coder","permissions":[{"action":"edit","effect":"allow","resource":"*"},` + markerRule(wire2TestToken) + `]}
		]}`))
	}}
	d, srv := newProvenWire2Driver(t, s)

	if err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), "coder"); err != nil {
		t.Fatalf("a proven server was refused for a named agent: %v", err)
	}
	if err := d.wire2ProveRulesInForce(context.Background(), srv, fleet.AbsolutePath("/w"), ""); err != nil {
		t.Fatalf("a proven server was refused for a relaunch (no required agent): %v", err)
	}
}

// TestWire2Create_SendsNoRuleListOnTheCreateBody pins option A at the seam: the
// create carries no rule list at all, and the directory still moves into
// location. The proof (the agent read) runs first, with the session's own
// directory.
func TestWire2Create_SendsNoRuleListOnTheCreateBody(t *testing.T) {
	var agentQuery string
	s := &wire2StandIn{}
	s.reply = func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/agent":
			agentQuery = s.lastQuery
			w.Write([]byte(agentListAnswer("coder", "Coder", markerRule(wire2TestToken))))
		case "/api/session":
			w.Write([]byte(`{"data":{"id":"ses_new","title":"t","agent":"coder","location":{"directory":"/w"}}}`))
		default:
			if !wire2CatalogReply(w, path) {
				t.Errorf("the 2.x server was asked %q", path)
			}
		}
	}
	d, _ := newProvenWire2Driver(t, s)

	sess, err := d.Create(context.Background(), fleet.Request{}, "key-1", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath("/w"), Name: "t", Agent: "coder",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sess.ID != "ses_new" {
		t.Errorf("Create returned %+v", sess)
	}
	// The proof read the agent list with the session's own directory.
	if want := wire2WantDirectory(fleet.AbsolutePath("/w")); agentQuery != want {
		t.Errorf("the agent list was read with %q, want %q (the session's own directory in the 2.x bracketed form)", agentQuery, want)
	}
	// The create body carries no rule list: a list there is what makes a subagent
	// run under its parent's rules (the #575 ruling), so none may ride.
	var sent map[string]any
	if err := json.Unmarshal([]byte(s.lastBody), &sent); err != nil {
		t.Fatalf("the create body %q is not JSON: %v", s.lastBody, err)
	}
	if _, has := sent["permissions"]; has {
		t.Errorf("the create body carried a rule list: %s", s.lastBody)
	}
	loc, _ := sent["location"].(map[string]any)
	if want := string(wire2Workdir(wire2, fleet.AbsolutePath("/w"))); loc["directory"] != want {
		t.Errorf("the directory did not move into location as %q: %s", want, s.lastBody)
	}
}

// TestWire2Create_CreateRefusesAnAnswerThatHoldsStoredRules pins condition 3: a
// create sent no rule list, so a session the runtime hands back holding ANY
// stored rules is refused — it would run under a rule set the configuration did
// not resolve.
func TestWire2Create_CreateRefusesAnAnswerThatHoldsStoredRules(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/agent":
			w.Write([]byte(agentListAnswer("coder", "Coder", markerRule(wire2TestToken))))
		case "/api/session":
			// The runtime stored rules on the session even though the create sent
			// none (an answer that would be a silent downgrade).
			w.Write([]byte(`{"data":{"id":"ses_new","title":"t","agent":"coder","location":{"directory":"/w"},` +
				`"permissions":[{"action":"shell","effect":"allow","resource":"*"}]}}`))
		default:
			if !wire2CatalogReply(w, path) {
				t.Errorf("the 2.x server was asked %q", path)
			}
		}
	}}
	d, _ := newProvenWire2Driver(t, s)

	_, err := d.Create(context.Background(), fleet.Request{}, "key-1", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath("/w"), Name: "t", Agent: "coder",
	})
	var stored *wire2RulesStoredError
	if !errors.As(err, &stored) {
		t.Fatalf("create = %v (%T), want *wire2RulesStoredError", err, err)
	}
	if stored.n != 1 {
		t.Errorf("the refusal counted %d stored rules, want 1", stored.n)
	}
}

// TestWire2Create_CreateRefusesWhenTheProofFails pins that the create itself is
// stopped by a failed proof, before any session exists: here one listed agent
// never carries the marker, so a subagent could run under rules nobody resolved.
func TestWire2Create_CreateRefusesWhenTheProofFails(t *testing.T) {
	var created bool
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/agent":
			w.Write([]byte(`{"data":[
				{"id":"coder","name":"Coder","permissions":[` + markerRule(wire2TestToken) + `]},
				{"id":"build","name":"Build","permissions":[{"action":"shell","effect":"deny","resource":"nope"}]}
			]}`))
		case "/api/session":
			created = true
			w.Write([]byte(`{"data":{"id":"ses_new","title":"t","agent":"coder","location":{"directory":"/w"}}}`))
		default:
			if !wire2CatalogReply(w, path) {
				t.Errorf("the 2.x server was asked %q", path)
			}
		}
	}}
	d, _ := newProvenWire2Driver(t, s)

	_, err := d.Create(context.Background(), fleet.Request{}, "key-1", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath("/w"), Name: "t", Agent: "coder",
	})
	var missing *wire2MarkerMissingError
	if !errors.As(err, &missing) {
		t.Fatalf("create = %v (%T), want *wire2MarkerMissingError", err, err)
	}
	if created {
		t.Errorf("a session was created despite a failed proof")
	}
}

// TestWire2Create_RelaunchClearsTheStoredRulesAndReadsBack pins condition 4: the
// relaunch makes the proof, clears any stored rule list with an empty update, and
// reads the session back — accepting it only when no rule is left.
func TestWire2Create_RelaunchClearsTheStoredRulesAndReadsBack(t *testing.T) {
	var patchedBody string
	reads := 0
	s := &wire2StandIn{}
	s.reply = func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/agent":
			w.Write([]byte(agentListAnswer("coder", "Coder", markerRule(wire2TestToken))))
		case "/api/session/ses_1":
			reads++
			if reads == 1 { // the update: clear the stored list
				patchedBody = s.lastBody
				w.WriteHeader(http.StatusNoContent)
				return
			}
			// the read-back: the stored list is gone
			w.Write([]byte(`{"data":{"id":"ses_1","title":"t","agent":"coder","location":{"directory":"/w"}}}`))
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}
	d, srv := newProvenWire2Driver(t, s)

	rec := &sessionRecord{ID: "ses_1", Cwd: "/w", Agent: "coder"}
	if err := wire2ReapplyRules(context.Background(), d, srv, rec); err != nil {
		t.Fatalf("wire2ReapplyRules: %v", err)
	}
	// The stored list is cleared with an EMPTY list, not a guess.
	if patchedBody != `{"permissions":[]}` {
		t.Errorf("the update body was %s, want an empty permissions list", patchedBody)
	}
	if reads != 2 {
		t.Errorf("the session was read %d times, want an update then a read-back", reads)
	}
}

// TestWire2Create_RelaunchStopsWhenRulesRemainAfterTheClear pins condition 4's
// other half: if the read-back still names any rule, the relaunch stops rather
// than let the session run under a list the empty update did not clear.
func TestWire2Create_RelaunchStopsWhenRulesRemainAfterTheClear(t *testing.T) {
	reads := 0
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/agent":
			w.Write([]byte(agentListAnswer("coder", "Coder", markerRule(wire2TestToken))))
		case "/api/session/ses_1":
			reads++
			if reads == 1 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Write([]byte(`{"data":{"id":"ses_1","title":"t","agent":"coder","location":{"directory":"/w"},` +
				`"permissions":[{"action":"shell","effect":"deny","resource":"*"}]}}`))
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}}
	d, srv := newProvenWire2Driver(t, s)

	rec := &sessionRecord{ID: "ses_1", Cwd: "/w", Agent: "coder"}
	err := wire2ReapplyRules(context.Background(), d, srv, rec)
	var stored *wire2RulesStoredError
	if !errors.As(err, &stored) {
		t.Fatalf("relaunch = %v (%T), want *wire2RulesStoredError", err, err)
	}
	if stored.n != 1 {
		t.Errorf("the refusal counted %d rules left, want 1", stored.n)
	}
}

// TestWire2Create_RelaunchRefusesWhenTheProofFails pins that a relaunch makes the
// same proof a create does, before it clears anything.
func TestWire2Create_RelaunchRefusesWhenTheProofFails(t *testing.T) {
	var touched bool
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		switch path {
		case "/api/agent":
			w.Write([]byte(agentListAnswer("coder", "Coder", `{"action":"shell","effect":"deny","resource":"nope"}`)))
		case "/api/session/ses_1":
			touched = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("the 2.x server was asked %q", path)
		}
	}}
	d, srv := newProvenWire2Driver(t, s)

	rec := &sessionRecord{ID: "ses_1", Cwd: "/w", Agent: "coder"}
	err := wire2ReapplyRules(context.Background(), d, srv, rec)
	var missing *wire2MarkerMissingError
	if !errors.As(err, &missing) {
		t.Fatalf("relaunch = %v (%T), want *wire2MarkerMissingError", err, err)
	}
	if touched {
		t.Errorf("the session was updated despite a failed proof")
	}
}

// ---- finding 4 (muster #704): a symlinked working directory --------------------

// muster #704 finding 4: the working directory a 2.x server is asked about is the
// REAL directory behind any symbolic link. The served process resolves its own
// project with the kernel's getcwd, which returns the real path, so the ask names
// the folder the runtime keys its project by.
// rework 3: the cause once written here — that the ask with the link names a
// DIFFERENT project and the runtime resolves none of the session's configuration —
// is wrong. Measured on 2.6.6 a linked folder DOES get the session's configuration,
// only late (configuration loads per folder on first use: the readiness marker was
// missing at 375 ms and present at 619 ms, and an unrelated real folder behaves the
// same). The 1.x line keys nothing on the resolved directory, so its path is left
// exactly as given. A path that no longer resolves is still named, cleaned, never
// swallowed.
func TestWire2Workdir_ResolvesTheLinkOn2xAndLeavesThePathAsGivenOn1x(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}

	if got := wire2Workdir(wire2, fleet.AbsolutePath(link)); string(got) != resolved {
		t.Errorf("wire2Workdir(wire2, link) = %q, want the real directory %q", got, resolved)
	}
	if got := wire2Workdir(wire1, fleet.AbsolutePath(link)); string(got) != link {
		t.Errorf("wire2Workdir(wire1, link) = %q, want the path as given %q (the 1.x line keys nothing on it)", got, link)
	}
	if got := wire2Workdir(wire2, fleet.AbsolutePath(real)); string(got) != resolved {
		t.Errorf("wire2Workdir(wire2, a real directory) = %q, want %q", got, resolved)
	}
	gone := filepath.Join(base, "gone")
	if got := wire2Workdir(wire2, fleet.AbsolutePath(gone)); string(got) != gone {
		t.Errorf("wire2Workdir(wire2, a gone directory) = %q, want the cleaned path %q, not swallowed", got, gone)
	}
}

// muster #704 finding 4, at the seam: a create whose working directory is reached
// through a symbolic link asks every directory-scoped question against the REAL
// directory the served process resolves to, not the link. The stand-in records
// what it was asked, so the resolution is visible without a real binary. Before
// the fix the driver named the link, which a real 2.x server treats as a different
// project: the agent list carried this start's readiness marker for no agent and
// the create was refused (the bug this pins).
func TestWire2Create_DirectoryScopedReadsUseTheResolvedDirectory(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	wantDir := "location[directory]=" + url.QueryEscape(resolved)
	linkDir := url.QueryEscape(link)

	var mu sync.Mutex
	var queries []string
	var createBody string
	s := &wire2StandIn{}
	s.reply = func(w http.ResponseWriter, path string) {
		mu.Lock()
		q := s.lastQuery
		if q != "" {
			queries = append(queries, q)
		}
		mu.Unlock()
		switch path {
		case "/api/agent":
			w.Write([]byte(agentListAnswer("build", "Build", markerRule(wire2TestToken))))
		case "/api/session":
			mu.Lock()
			createBody = s.lastBody
			mu.Unlock()
			w.Write([]byte(`{"data":{"id":"ses_new","title":"t","agent":"build","location":{"directory":` +
				strconv.Quote(resolved) + `}}}`))
		default:
			if !wire2CatalogReply(w, path) {
				t.Errorf("the 2.x server was asked %q", path)
			}
		}
	}
	d, _ := newProvenWire2Driver(t, s)

	sess, err := d.Create(context.Background(), fleet.Request{}, "key-link", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(link), Name: "t",
	})
	if err != nil {
		t.Fatalf("Create through a symlinked working directory: %v", err)
	}
	// The runtime answered the REAL directory, but the service answers the caller
	// in its own terms: the path it gave, the link. The resolved form is only ever
	// sent on the 2.x wire (muster #704 finding 4, second half).
	if got := string(sess.Cwd); got != link {
		t.Errorf("the answered Cwd = %q, want the path as given %q", got, link)
	}
	if known, ok := d.wasSeen(sess.ID); !ok || string(known.cwd) != link {
		t.Errorf("the recorded directory = %q (known %v), want the path as given %q", known.cwd, ok, link)
	}

	mu.Lock()
	gotQueries := append([]string(nil), queries...)
	body := createBody
	mu.Unlock()

	if len(gotQueries) == 0 {
		t.Fatal("the server was asked nothing that carried a directory, so this proves nothing")
	}
	for _, q := range gotQueries {
		if strings.Contains(q, linkDir) {
			t.Errorf("a directory-scoped question named the link %q: %s", link, q)
		}
		if !strings.Contains(q, wantDir) {
			t.Errorf("a directory-scoped question did not name the real directory %q: %s", resolved, q)
		}
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("the create body %q is not JSON: %v", body, err)
	}
	loc, _ := sent["location"].(map[string]any)
	if loc["directory"] != resolved {
		t.Errorf("the create's directory was %v, want the real directory %q", loc["directory"], resolved)
	}
}

// TestWire2Create_AnAgentsPinnedModelIsJudged pins the one field the 2.x agent
// list spells differently (muster #797): 2.6.6 lists a pinned model as
// `model:{id, providerID}`, and the driver decodes `modelID`. Untranslated, the
// pin reads as "none", and a create naming an agent whose model the provider
// policy does not allow is accepted.
func TestWire2Create_AnAgentsPinnedModelIsJudged(t *testing.T) {
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {
		w.Write([]byte(`{"data":[{"id":"coder","name":"Coder","model":{"id":"m","providerID":"elsewhere"}}]}`))
	}}
	d, srv := newWire2Driver(t, s)
	policy, err := newProviderPolicy([]string{"allowed"})
	if err != nil {
		t.Fatal(err)
	}
	d.providers = policy

	agents, _, err := d.readAgentEntries(context.Background(), srv, "/w")
	if err != nil {
		t.Fatalf("readAgentEntries: %v", err)
	}
	if len(agents) != 1 || agents[0].model != "elsewhere/m" {
		t.Fatalf("the listed agents are %+v, want the pinned model elsewhere/m", agents)
	}
	if err := d.checkAgent(context.Background(), srv, "/w", "coder"); err == nil {
		t.Fatal("an agent pinning a model on a provider the policy does not allow was accepted")
	}
}
