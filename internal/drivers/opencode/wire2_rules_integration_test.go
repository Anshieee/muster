//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #697: the permission rules a session was created with are in force
// before the first prompt on the 2.x line. This is the gated half — a REAL 2.x
// binary — and it proves the two facts the unit seam cannot:
//
//  1. A session the driver creates carries the rules the server resolved for
//     that session's agent, and the server keeps them (the answer echoes them);
//  2. a child session — what the runtime calls a subagent, a session created
//     with `parentID` — keeps its OWN agent's rules, not the parent's, and does
//     so across a relaunch's re-apply.
//
// The second is the reason the rules are resolved per create instead of copied
// from the parent: a copy would run the subagent under the delegating session's
// posture. The runtime starts a subagent itself, which the stub cannot do
// (docs/adr/575 §"not measured"), so the test starts the child exactly as the
// runtime does — `POST /api/session` with `parentID` and the child's own `agent`
// — and reads the result back raw. That is the honest oracle for the fact; the
// driver's own create path is exercised by the parent above it and by the unit
// test (wire2_create_test.go).
//
// It is opt-in and skips cleanly, exactly as the probe does:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
func TestV2Wire_PermissionRulesRideTheCreateAndASubagentKeepsItsOwn(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// Two agents with agent-specific, order-sensitive rules. "git push *" before
	// "*" is the reverse of their alphabetical order, so both the re-encode into
	// the create body and the runtime's echo have to preserve the order the
	// runtime resolved — the last match wins.
	agents := writeAgentsFile(t, `{"agent":{`+
		`"parentagent":{"description":"the delegating session","mode":"all","permission":{"bash":{"*":"deny"}}},`+
		`"childagent":{"description":"the subagent","mode":"all","permission":{"bash":{"git push *":"allow","*":"deny"}}}`+
		`}}`)
	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(agents))
	cwd := fleet.AbsolutePath(t.TempDir())

	// The server's own resolved rules for each agent — the truth the create must
	// carry and the child must inherit from its own agent.
	parent := mustCreate(t, d, "k-parent", fleet.SessionSpec{
		Cwd: cwd, Name: "delegating", Agent: "parentagent",
	})
	known, ok := d.wasSeen(parent.ID)
	if !ok {
		t.Fatalf("the created session %s is not known to the driver", parent.ID)
	}
	srv := known.srv

	agentRaw := v2OK(t, srv, "GET", "/api/agent", nil)
	parentRules := agentPermissions(t, agentRaw, "parentagent")
	childRules := agentPermissions(t, agentRaw, "childagent")

	// 1. The session the driver created holds the rules its own agent resolved.
	sessionRules := func(id string) []any {
		raw := v2OK(t, srv, "GET", "/api/session/"+id, nil)
		perms, _ := jsonGet(raw, "data", "permissions").([]any)
		return perms
	}
	if got := sessionRules(parent.ID); !sameRules(got, parentRules) {
		t.Errorf("the created session's rules = %s, want its agent's own %s", rulesText(got), rulesText(parentRules))
	}

	// 2. A subagent: created the way the runtime creates one, with its own agent.
	childRaw := v2OK(t, srv, "POST", "/api/session", map[string]any{
		"title":    "subtask",
		"agent":    "childagent",
		"location": map[string]any{"directory": string(cwd)},
		"parentID": parent.ID,
	})
	childID, _ := jsonGet(childRaw, "data", "id").(string)
	if childID == "" {
		t.Fatalf("the child create returned no id: %s", truncate(childRaw, 300))
	}
	readChild := v2OK(t, srv, "GET", "/api/session/"+childID, nil)
	if got, _ := jsonGet(readChild, "data", "parentID").(string); got != parent.ID {
		t.Errorf("the child's parentID = %q, want %q — it is not a subagent of the parent", got, parent.ID)
	}
	childGot, _ := jsonGet(readChild, "data", "permissions").([]any)
	if !sameRules(childGot, childRules) {
		t.Fatalf("the subagent's rules = %s, want its OWN agent's %s (not the parent's %s)", rulesText(childGot), rulesText(childRules), rulesText(parentRules))
	}
	if sameRules(childGot, parentRules) {
		t.Fatalf("the subagent holds the PARENT agent's rules %s, not its own", rulesText(parentRules))
	}

	// 3. Across a relaunch's re-apply: the hook re-resolves the rules for the
	//    session's own agent (rec.Agent), so the child keeps its own.
	childRec := &sessionRecord{ID: childID, Cwd: string(cwd), Agent: "childagent"}
	if err := wire2ReapplyRules(ctx, d, srv, childRec); err != nil {
		t.Fatalf("wire2ReapplyRules for the subagent: %v", err)
	}
	if got := sessionRules(childID); !sameRules(got, childRules) {
		t.Errorf("after a re-apply the subagent's rules = %s, want its own %s", rulesText(got), rulesText(childRules))
	}
}

// sameRules compares two resolved rule lists by the members that matter, in
// order: a reordered list is a different list (the last match wins).
func sameRules(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		am, _ := a[i].(map[string]any)
		bm, _ := b[i].(map[string]any)
		if am["action"] != bm["action"] || am["effect"] != bm["effect"] || am["resource"] != bm["resource"] {
			return false
		}
	}
	return true
}

func rulesText(rules []any) string {
	raw, _ := json.Marshal(rules)
	return string(raw)
}
