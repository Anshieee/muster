//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #697: a session's permission rules are in force before its first prompt
// on the 2.x line. This is the gated half — a REAL 2.x binary — and it proves the
// facts the unit seam cannot, under the design ruling on #575 (option A: a create
// sends NO rule list, and the rules in force are the ones the session's own
// configuration resolves for the session's own agent).
//
//  1. The marker proof holds (ruling condition 1). The start's readiness marker —
//     the inert `external_directory` deny #696 wrote, start-unique — is in EVERY
//     listed agent's rules. It is exactly what a create runs before it creates,
//     so it is run here against the real server; if an agent the runtime lists
//     does not carry the marker, this fails and that is the #575 stop condition
//     the ruling names, not something to skip silently.
//  2. A created session stores no rule list (ruling condition 3). With no list in
//     the create body the runtime stores none on the session; the effective rules
//     come from the configuration.
//  3. A subagent keeps its OWN agent's rules (ruling condition 5). Under option A
//     the effective rules are resolved at the prompt, so this is proven
//     BEHAVIORALLY: a command the parent agent allows runs in the parent, and the
//     same kind of command does NOT run in a child whose own agent denies it.
//  4. A relaunch clears a stored rule list and reads back (ruling condition 4). A
//     session that carries a stored list (as a 1.x-era one would) is cleared with
//     an empty update and read back.
//
// The child here is created the way the runtime creates one — `POST /api/session`
// with `parentID` and the child's own `agent`, and no rule list — because the stub
// model provider cannot start a subagent (docs/adr/575 §"not measured": the
// runtime's own delegation tool was not measured on 2.x). Driving the runtime's
// own `subagent` tool from the stub is the one condition-5 step this file does not
// take; the exact 2.x tool name and its input shape are not available locally, so
// it is recorded as the open question in .hangar/report.md rather than guessed.
//
// It is opt-in and skips cleanly, exactly as the probe does:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)

// v2RulesAgents is the operator-agents file these tests run: a parent that allows
// the shell and a child that denies it, so a command run in the parent proves the
// tool works and the same command in the child proves whose rules it ran under.
func v2RulesAgents(t *testing.T) string {
	t.Helper()
	return writeAgentsFile(t, `{"agent":{`+
		`"parentagent":{"description":"allows the shell","mode":"all","permission":{"bash":{"*":"allow"}}},`+
		`"childagent":{"description":"denies the shell","mode":"all","permission":{"bash":{"*":"deny"}}}`+
		`}}`)
}

// v2CreateAgent creates a session on a driver-started 2.x server, naming an agent
// and (when parentID is non-empty) a parent. It sends NO rule list — option A.
func v2CreateAgent(t *testing.T, srv *server, dir, agent, parentID string) string {
	t.Helper()
	body := map[string]any{
		"title":    "rules " + agent,
		"agent":    agent,
		"location": map[string]any{"directory": dir},
	}
	if parentID != "" {
		body["parentID"] = parentID
	}
	raw := v2OK(t, srv, "POST", "/api/session", body)
	id, _ := jsonGet(raw, "data", "id").(string)
	if id == "" {
		t.Fatalf("the 2.x create for agent %q returned no session id: %s", agent, truncate(raw, 300))
	}
	return id
}

// v2SessionPermissions is the rule list the runtime stores on a session, read back
// raw. Under option A it is empty: nothing was sent and nothing was stored.
func v2SessionPermissions(t *testing.T, srv *server, id string) []any {
	t.Helper()
	raw := v2OK(t, srv, "GET", "/api/session/"+id, nil)
	perms, _ := jsonGet(raw, "data", "permissions").([]any)
	return perms
}

// rulesText renders a rule list for a test's failure message.
func rulesText(rules []any) string {
	raw, _ := json.Marshal(rules)
	return string(raw)
}

// ---- 1. the marker proof holds in every agent's rules (ruling condition 1) ------

func TestV2Wire_TheMarkerProofHoldsInEveryAgentsRules(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2RulesAgents(t)))
	cwd := fleet.AbsolutePath(t.TempDir())
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{Cwd: cwd, Name: "marker proof"})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	defer srv.teardown()
	if srv.wireToken == "" {
		t.Fatal("the 2.x start recorded no readiness marker")
	}

	// Exactly what a create runs before it creates, against the real server. A
	// failure here means an agent the runtime lists does not carry this start's
	// marker — the #575 stop condition the ruling names, reported not skipped.
	if err := d.wire2ProveRulesInForce(ctx, srv, cwd, ""); err != nil {
		t.Fatalf("the marker proof failed against the real 2.x server: %v", err)
	}
}

// ---- 2. a created session stores no rule list (ruling condition 3) -------------

func TestV2Wire_ACreatedSessionStoresNoRuleList(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2RulesAgents(t)))
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Name: "no stored rules"})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	defer srv.teardown()

	id := v2CreateAgent(t, srv, cwd, "parentagent", "")
	if perms := v2SessionPermissions(t, srv, id); len(perms) != 0 {
		t.Errorf("the created session stored a rule list (%d rule(s), %s); option A sends none so the runtime must store none", len(perms), rulesText(perms))
	}
}

// ---- 3. a subagent keeps its own agent's rules (ruling condition 5) ------------

func TestV2Wire_ASubagentKeepsItsOwnAgentsRules(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2RulesAgents(t)))
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "subagent rules",
		// allowShell is false: the shell posture is the agents' own, set above, so
		// what the child runs under is the child agent's decision and not a global.
		Env: v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	defer srv.teardown()

	parent := v2CreateAgent(t, srv, cwd, "parentagent", "")
	// A subagent: created the way the runtime creates one, with its own agent and
	// its own parentID, and no rule list.
	child := v2CreateAgent(t, srv, cwd, "childagent", parent)
	gotRaw := v2OK(t, srv, "GET", "/api/session/"+child, nil)
	got, _ := jsonGet(gotRaw, "data", "parentID").(string)
	if got != parent {
		t.Fatalf("the child's parentID = %q, want %q — it is not a subagent of the parent", got, parent)
	}

	control := filepath.Join(cwd, "parent-wrote")
	leak := filepath.Join(cwd, "child-wrote")

	// The control: the parent agent allows the shell, so its command runs. Without
	// this a green below could be the tool having never run at all.
	v2Prompt2x(t, srv, parent, "TOOL:shell echo ok > "+control)
	v2WaitIdle2x(t, srv, parent, 90*time.Second)
	if _, err := os.Stat(control); err != nil {
		t.Fatalf("the parent agent's allowed command did not run, so the child's denial below proves nothing: %v", err)
	}

	// The subagent's OWN agent denies the shell: the same kind of command must not
	// run. If it does, the child ran under the parent's rules, not its own.
	v2Prompt2x(t, srv, child, "TOOL:shell echo leak > "+leak)
	v2WaitIdle2x(t, srv, child, 90*time.Second)
	if _, err := os.Stat(leak); err == nil {
		t.Fatalf("a subagent ran a command its OWN agent denies (%s): it ran under the parent's rules, not its own", leak)
	}
}

// ---- 4. a relaunch clears a stored list and reads back (ruling condition 4) ----

func TestV2Wire_ARelaunchClearsAStoredListAndReadsBack(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2RulesAgents(t)))
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Name: "relaunch clears"})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	defer srv.teardown()

	// A session that carries a stored list, as one from the 1.x line or an earlier
	// create-body update would: the runtime keeps what a raw create sends it.
	raw := v2OK(t, srv, "POST", "/api/session", map[string]any{
		"title":    "stored rules",
		"agent":    "parentagent",
		"location": map[string]any{"directory": cwd},
		"permissions": []any{
			map[string]any{"action": "shell", "effect": "deny", "resource": "*"},
		},
	})
	id, _ := jsonGet(raw, "data", "id").(string)
	if id == "" {
		t.Fatalf("the 2.x create returned no session id: %s", truncate(raw, 300))
	}
	if perms := v2SessionPermissions(t, srv, id); len(perms) == 0 {
		t.Fatalf("the runtime dropped the stored list, so the relaunch clearing below is not exercised")
	}

	rec := &sessionRecord{ID: id, Cwd: cwd, Agent: "parentagent"}
	if err := wire2ReapplyRules(ctx, d, srv, rec); err != nil {
		t.Fatalf("the relaunch re-apply against the real 2.x server: %v", err)
	}
	if perms := v2SessionPermissions(t, srv, id); len(perms) != 0 {
		t.Errorf("the relaunch left %d rule(s) stored on the session (%s); under option A the stored list must be cleared", len(perms), rulesText(perms))
	}
}
