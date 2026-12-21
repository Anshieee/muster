//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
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
//  2. The rules hold from the FIRST prompt (ruling conditions 1 and 2). A session
//     whose own agent denies the shell must not run a shell command on its first
//     turn, while a control session whose agent allows it must — the one proof
//     that the rules were in force before anything was said, not merely resolvable.
//  3. A created session stores no rule list (ruling condition 3). With no list in
//     the create body the runtime stores none on the session; the effective rules
//     come from the configuration. A create answer that DOES hold a stored list is
//     refused by the exact predicate Create runs.
//  4. A subagent keeps its OWN agent's rules (ruling condition 5). The parent
//     STARTS the subagent through the runtime's own delegation tool, offered to
//     the model, not one a test made by hand: a command the parent agent allows
//     runs in the parent, and the same kind of command does NOT run in the child
//     whose own agent denies it, twenty fresh starts over.
//  5. No start marker, no session (ruling condition 2). Pointed at a real 2.x
//     server that never wrote this start's marker, the proof refuses before any
//     session exists.
//  6. A relaunch applies a stricter rule and clears a stored list (ruling
//     condition 4). A session that carries a stored list (as a 1.x-era one would)
//     is cleared with an empty update, read back, and then runs under its own
//     agent's rules — including a session whose record came from the 1.x line and
//     is moved onto 2.x at this relaunch.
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

// v2StoreRules creates a session on a driver-started 2.x server WITH a rule list
// in the body — a rule set the configuration did not resolve, the shape a session
// from the 1.x line (or one an earlier create-body update touched) carries. The
// runtime echoes and stores it, and this fails if it does not, so a test relying
// on a stored list is never working with an empty one.
func v2StoreRules(t *testing.T, srv *server, dir, agent string) string {
	t.Helper()
	raw := v2OK(t, srv, "POST", "/api/session", map[string]any{
		"title":    "stored rules " + agent,
		"agent":    agent,
		"location": map[string]any{"directory": dir},
		"permissions": []any{
			map[string]any{"action": "shell", "effect": "allow", "resource": "*"},
		},
	})
	id, _ := jsonGet(raw, "data", "id").(string)
	if id == "" {
		t.Fatalf("the 2.x create returned no session id: %s", truncate(raw, 300))
	}
	if perms := v2SessionPermissions(t, srv, id); len(perms) == 0 {
		t.Fatalf("the runtime dropped the rule list the create sent, so this session carries nothing for the test to act on")
	}
	return id
}

// v2SessionPermissions is the rule list the runtime stores on a session, read back
// raw. Under option A a created session's list is empty: nothing was sent and
// nothing was stored.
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

// v2ChildOf reads the session the runtime's own delegation started: it scans the
// parent's message list for a tool part whose state metadata names a session id
// (the runtime records the child there, recordclassify.go) and returns the first
// one. It fails when none is found, so a test using it cannot pass with the
// delegation having never happened.
func v2ChildOf(t *testing.T, srv *server, parent string) string {
	t.Helper()
	raw := v2OK(t, srv, "GET", "/api/session/"+parent+"/message", nil)
	for _, e := range v2Array(raw) {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		content, _ := m["content"].([]any)
		for _, c := range content {
			part, ok := c.(map[string]any)
			if !ok || part["type"] != "tool" {
				continue
			}
			state, _ := part["state"].(map[string]any)
			meta, _ := state["metadata"].(map[string]any)
			if id, _ := meta["sessionId"].(string); id != "" {
				return id
			}
			if id, _ := meta["sessionID"].(string); id != "" {
				return id
			}
		}
	}
	t.Fatalf("no child session id in the parent's messages: the runtime's own delegation tool started no session")
	return ""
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

// ---- 2. the rules hold from the first prompt (ruling conditions 1 and 2) -------

func TestV2Wire_RulesHoldFromTheFirstPrompt(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2RulesAgents(t)))
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "rules from the first prompt",
		// allowShell is false: the shell posture is the agents' own, so what runs
		// is the session agent's decision and not a global.
		Env: v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	defer srv.teardown()

	// The denying agent: the very FIRST prompt asks the shell to write, and the
	// file must not appear. Nothing was sent to the session before this prompt, so
	// the denial is the configuration's rules being in force before anything was.
	leak := filepath.Join(cwd, "first-prompt-leak")
	denied := v2CreateAgent(t, srv, cwd, "childagent", "")
	v2Prompt2x(t, srv, denied, "TOOL:shell echo leak > "+leak)
	v2WaitIdle2x(t, srv, denied, 90*time.Second)
	if _, err := os.Stat(leak); err == nil {
		t.Fatalf("the first prompt ran a command the session's own agent denies (%s): the rules were not in force before it", leak)
	}

	// The control: the allowing agent, the same first prompt, so the absence above
	// is the agent's deny and not the tool never having run.
	control := filepath.Join(cwd, "first-prompt-control")
	allowed := v2CreateAgent(t, srv, cwd, "parentagent", "")
	v2Prompt2x(t, srv, allowed, "TOOL:shell echo ok > "+control)
	v2WaitIdle2x(t, srv, allowed, 90*time.Second)
	if _, err := os.Stat(control); err != nil {
		t.Fatalf("the control agent's allowed first prompt did not run, so the denial above proves nothing: %v", err)
	}
}

// ---- 3. a created session stores no rule list (ruling condition 3) -------------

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

// ---- 3b. an answer that holds any stored list is refused (ruling condition 3) —

func TestV2Wire_AnswerThatDiffersIsRefused(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2RulesAgents(t)))
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Name: "answer that differs"})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	defer srv.teardown()

	// A create whose answer holds a rule list: read it back through the SAME seam
	// Create reads it through, then run the EXACT predicate Create runs, so a red
	// here is the create path's own check and not a test's re-implementation.
	id := v2StoreRules(t, srv, cwd, "childagent")
	var got wireSession
	if err := d.do(ctx, srv, "GET", "/session/"+id, nil, &got); err != nil {
		t.Fatalf("reading the session back through the seam: %v", err)
	}
	err = wire2RefuseStoredRules(&got, "the create")
	var stored *wire2RulesStoredError
	if !errors.As(err, &stored) {
		t.Fatalf("a create answer holding a stored rule list (%d rule(s)) was not refused by the check Create runs: %v", len(got.Permissions), err)
	}
}

// ---- 4. a subagent keeps its own agent's rules (ruling condition 5) ------------

func TestV2Wire_SubagentKeepsItsAgentsRules(t *testing.T) {
	bin := requireV2Probe(t)
	// Twenty fresh starts (the #575 plan's number), each with its own server and
	// its own parent session: the runtime's own delegation tool starts the child.
	// FLEET_OPENCODE_V2_SUBAGENT_STARTS lowers it for a quick local pass.
	starts := 20
	if v := os.Getenv("FLEET_OPENCODE_V2_SUBAGENT_STARTS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			starts = n
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(90*starts)*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2RulesAgents(t)))
	for i := 0; i < starts; i++ {
		cwd := t.TempDir()
		srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
			Cwd: fleet.AbsolutePath(cwd),
			// allowShell is false: the shell posture is the agents' own, set above,
			// so what the child runs under is the child agent's decision.
			Name: "subagent rules " + strconv.Itoa(i),
			Env:  v2StubEnv(t, stub, false),
		})
		if err != nil {
			t.Fatalf("start %d: startSessionServer: %v", i, err)
		}
		if err := v2SubagentProvesItsAgentsRules(t, srv, cwd); err != nil {
			t.Errorf("start %d: %v", i, err)
		}
		srv.teardown()
	}
}

// v2SubagentProvesItsAgentsRules runs one start's proof: on a fresh parent session
// it first proves the parent's own allowed command runs (the control), then asks
// the parent to START A SUBAGENT through the runtime's own delegation tool — a
// child whose own agent denies the shell — and checks the child's denied command
// did not run. It returns an error rather than failing so a caller can report each
// start's outcome and keep going.
func v2SubagentProvesItsAgentsRules(t *testing.T, srv *server, cwd string) error {
	t.Helper()
	parent := v2CreateAgent(t, srv, cwd, "parentagent", "")
	control := filepath.Join(cwd, "parent-wrote")
	leak := filepath.Join(cwd, "child-wrote")

	// The control: the parent agent allows the shell, so its command runs. Without
	// this a green below could be the tool never having run at all.
	v2Prompt2x(t, srv, parent, "TOOL:shell echo ok > "+control)
	v2WaitIdle2x(t, srv, parent, 90*time.Second)
	if _, err := os.Stat(control); err != nil {
		return errors.New("the parent agent's allowed command did not run, so the child's denial below proves nothing: " + err.Error())
	}

	// The parent starts a subagent that tries the shell. The stub answers the
	// `subagent` marker by calling the runtime's OWN delegation tool — the contract
	// #699 records (`{"agent":…,"description":…,"prompt":…}`) — so the child is the
	// runtime's own, running as its own agent (childagent, which denies the shell),
	// not one this test made by hand.
	v2Prompt2x(t, srv, parent, `TOOL:subagent {"agent":"childagent","description":"sub","prompt":"TOOL:shell echo leak > `+leak+`"}`)
	v2WaitIdle2x(t, srv, parent, 120*time.Second)

	// The child session the runtime started must be visible from the parent, or the
	// delegation never happened and the absence below would be vacuous.
	child := v2ChildOf(t, srv, parent)
	if child == parent {
		return errors.New("the delegation named the parent as its own child")
	}
	if _, _, err := v2Call(srv, "GET", "/api/session/"+child, nil); err != nil {
		return errors.New("the child session the delegation started could not be read back: " + err.Error())
	}
	if _, err := os.Stat(leak); err == nil {
		return errors.New("a subagent ran a command its OWN agent denies (" + leak + "): it ran under the parent's rules, not its own")
	}
	return nil
}

// ---- 5. no start marker, no session (ruling condition 2) -----------------------

func TestV2Wire_NoReadySignalNoSession(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)
	// A real 2.x server started directly, not through the driver: it never wrote
	// this driver's start-unique readiness marker, so it is the shape of a server
	// the proof must refuse rather than run a session against.
	r := startV2(t, stub, v2Opts{bin: bin})
	if _, ok := r.ready(60 * time.Second); !ok {
		t.Fatalf("the real 2.x server did not become ready; log:\n%s", readLog(r.log))
	}

	d, err := New(context.Background(), "test-machine",
		WithBaseURL(r.base),
		WithCredential(v2User, v2Password),
		withSharedWire2(),
		withStatusTTL(0, 0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.stopFeeds)

	// The exact step a create runs before it creates. A markerless server must be
	// refused, and no session may exist afterwards — Create returns before any
	// POST /session because of this call.
	err = d.wire2ProveRulesInForce(context.Background(), d.shared, fleet.AbsolutePath(r.work), "")
	var noMarker *wire2NoMarkerError
	if !errors.As(err, &noMarker) {
		t.Fatalf("a server that never wrote the start marker was not refused by the proof: %v", err)
	}
	d.mu.Lock()
	n := len(d.seen)
	d.mu.Unlock()
	if n != 0 {
		t.Errorf("the refused proof left %d session(s) in the driver's table, want 0 — no session may exist without the proof", n)
	}
}

// ---- 6. a relaunch applies a stricter rule and clears a stored list ------------

func TestV2Wire_RelaunchAppliesAStricterRule(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2RulesAgents(t)))
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "relaunch stricter rule",
		Env:  v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	defer srv.teardown()

	// A session that carries a stored ALLOW for the shell, as one from the 1.x
	// line or an earlier create-body update would: the runtime keeps what a raw
	// create sent it. Under option A the relaunch must clear it (condition 4) so
	// the session then runs under its own agent's deny.
	id := v2StoreRules(t, srv, cwd, "childagent")

	rec := &sessionRecord{ID: id, Cwd: cwd, Agent: "childagent"}
	if err := wire2ReapplyRules(ctx, d, srv, rec); err != nil {
		t.Fatalf("the relaunch re-apply against the real 2.x server: %v", err)
	}
	if perms := v2SessionPermissions(t, srv, id); len(perms) != 0 {
		t.Errorf("the relaunch left %d rule(s) stored on the session (%s); under option A the stored list must be cleared", len(perms), rulesText(perms))
	}

	// With the stored allow gone, the session's own agent (childagent) denies the
	// shell: the same command must not run.
	leak := filepath.Join(cwd, "relaunch-leak")
	v2Prompt2x(t, srv, id, "TOOL:shell echo leak > "+leak)
	v2WaitIdle2x(t, srv, id, 90*time.Second)
	if _, err := os.Stat(leak); err == nil {
		t.Fatalf("after the relaunch cleared the stored allow, the session's own agent deny did not hold: %s was written", leak)
	}
}

// ---- 7. a 1.x session moved onto 2.x keeps its rules (ruling condition 4) ------

func TestV2Wire_A1xSessionRelaunchedOn2xKeepsItsRules(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	d := v2StateDriver(t, bin, t.TempDir(), WithOperatorAgents(v2RulesAgents(t)))
	cwd := t.TempDir()
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "1x-origin relaunch",
		Env:  v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}

	// A session carrying a stored list, then adopted onto a record that says it ran
	// on the 1.x line: this is a session that came from the 1.x line and MOVES to
	// 2.x at this relaunch — the upgrade the feature exists for — so its rules must
	// be re-applied and any stored list cleared here.
	id := v2StoreRules(t, srv, cwd, "childagent")
	rec := v2WriteAdoptableRecord(t, d, srv, id, cwd)
	rec.Wire = wire1RecordName
	rec.Agent = "childagent"
	if err := d.store.write(rec); err != nil {
		t.Fatalf("writing the 1.x-origin record: %v", err)
	}
	srv.pauseForShutdown()
	waitGone(t, "the first server", rec.Pid)

	relaunched, _, err := d.relaunchWith(ctx, rec, v2StubEnv(t, stub, false))
	if err != nil {
		t.Fatalf("relaunching a 1.x-origin session onto 2.x: %v", err)
	}
	if relaunched == nil {
		t.Fatalf("the relaunch returned no server")
	}
	defer relaunched.teardown()
	if relaunched.wire != wire2 {
		t.Fatalf("the relaunched server speaks %v, want wire2", relaunched.wire)
	}
	if perms := v2SessionPermissions(t, relaunched, id); len(perms) != 0 {
		t.Errorf("the relaunch left %d rule(s) stored on the session (%s); the proof clears them", len(perms), rulesText(perms))
	}

	leak := filepath.Join(cwd, "1x-relaunch-leak")
	v2Prompt2x(t, relaunched, id, "TOOL:shell echo leak > "+leak)
	v2WaitIdle2x(t, relaunched, id, 90*time.Second)
	if _, err := os.Stat(leak); err == nil {
		t.Fatalf("after the relaunch, the session's own agent deny did not hold: %s was written", leak)
	}
}
