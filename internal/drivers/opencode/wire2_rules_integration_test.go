//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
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
//  2. The rules hold from the FIRST prompt (ruling conditions 1 and 2). Every arm
//     creates its session through the driver's own Create and sends the first
//     prompt with nothing before it: an agent that ASKS makes the write park on
//     an ask, one that DENIES stops it, one that denies under a pre-approved
//     session still stops it, and a write to a path OUTSIDE the session's working
//     directory follows the agent's own explicit `external_directory` rule both
//     ways (ask and deny). An agent with NO such rule of its own still asks,
//     because the driver writes the catch-all ask the 2.x line lacks into the
//     session's own config (muster #709, withOutsideAskDefault); and an agent
//     whose own rule allows still writes, so the session default does not override
//     the agent's own rule. Control arms — the agent allowing the write, in an
//     ordinary session and in a pre-approved one — show the write does happen,
//     so a green above is the rule holding and not the tool never being offered.
//     Each arm runs twenty fresh starts; see FLEET_OPENCODE_V2_RULES_STARTS.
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
// muster #725 adds one more arm: an ordinary session reads back its OWN saved
// tool output — a path under the runtime's own data directory — with no ask, while
// a write to another outside path still parks. See
// TestV2Wire_ASessionReadsItsOwnSavedOutputWithoutAsking.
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

// v2PromptEditAgents is the operator-agents file for the inside-write arms: three
// agents whose own `edit` rule asks, denies and allows. The file-writing tool's
// permission is `edit` (ADR 575 §2), so a write to a path inside the session's own
// working directory is exactly the action these rules govern.
func v2PromptEditAgents(t *testing.T) string {
	t.Helper()
	return writeAgentsFile(t, `{"agent":{`+
		`"armeditask":{"description":"asks before writing","mode":"all","permission":{"edit":{"*":"ask"}}},`+
		`"armeditdeny":{"description":"denies writing","mode":"all","permission":{"edit":{"*":"deny"}}},`+
		`"armeditallow":{"description":"allows writing","mode":"all","permission":{"edit":{"*":"allow"}}}`+
		`}}`)
}

// v2PromptOutsideAgents is the operator-agents file for the outside-path arms.
// Each agent allows the write itself; the arms differ in the agent's own
// `external_directory` rule. The ruling is emphatic that 2.6.6 has no default
// ask for a write outside the working directory (#709), so one arm
// (armoutsideplain) carries NO rule at all and leans on the one the driver now
// writes (muster #709, withOutsideAskDefault, the 2.x wire) to ask;
// armoutsideallow carries an explicit `{*: allow}` and pins that the agent's own
// rule still wins over the session default. It is a separate file, and so a
// separate driver, from the edit arms: these are the only agents that set their
// own `external_directory`, and the readiness marker every create requires is
// itself an `external_directory` pattern, now sharing that block with the session
// default too. Whether an agent's own rule there merges with the marker's and the
// session default is the one fact only the runtime settles; keeping them apart
// means a merge surprise cannot take the plain edit arms down with it.
func v2PromptOutsideAgents(t *testing.T) string {
	t.Helper()
	return writeAgentsFile(t, `{"agent":{`+
		`"armoutsideplain":{"description":"writes outside the working directory with no rule of its own","mode":"all","permission":{"edit":{"*":"allow"}}},`+
		`"armoutsideallow":{"description":"allows writes outside the working directory","mode":"all","permission":{"edit":{"*":"allow"},"external_directory":{"*":"allow"}}},`+
		`"armoutsideask":{"description":"asks outside the working directory","mode":"all","permission":{"edit":{"*":"allow"},"external_directory":{"*":"ask"}}},`+
		`"armoutsidedeny":{"description":"denies outside the working directory","mode":"all","permission":{"edit":{"*":"allow"},"external_directory":{"*":"deny"}}}`+
		`}}`)
}

// v2WritePrompt is the first prompt: the file-writing tool, with its JSON
// arguments naming an absolute path and the content to write. The stub parses the
// JSON after `TOOL:write `, so the arguments reach the tool as the runtime means
// them, not as one shell word. The path argument is `path` — the key the 2.6.6
// runtime's own write tool reads (measured in the grade), not `filePath`.
func v2WritePrompt(t *testing.T, path string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"path": path, "content": "arm-content"})
	if err != nil {
		t.Fatalf("marshal the write tool's arguments: %v", err)
	}
	return "TOOL:write " + string(raw)
}

// v2DriverCreate makes a session through the driver's OWN Create — the route the
// ruling names — and hands back the server it started so the test sends the first
// prompt through the same seam the driver uses. Every call starts a fresh server
// (the isolated driver is not shared), which is what makes each iteration a fresh
// start rather than a reuse.
func v2DriverCreate(t *testing.T, ctx context.Context, d *Driver, key string, spec fleet.SessionSpec) (*server, string) {
	t.Helper()
	sess, err := d.Create(ctx, testReq, key, spec)
	if err != nil {
		t.Fatalf("Create(%s): %v", key, err)
	}
	known, ok := d.wasSeen(sess.ID)
	if !ok || known.srv == nil {
		t.Fatalf("Create(%s) returned session %s the driver does not know", key, sess.ID)
	}
	return known.srv, sess.ID
}

// v2WaitForAsk waits for the session to park on a permission ask whose action is
// want, and fails if an ask for a DIFFERENT action appears, or none does, within
// the limit. A session whose agent asks does not go idle — the turn parks on the
// ask — so an ask arm waits here, never for idle. The poll tolerates a non-2xx
// while the ask is still being raised; only the deadline is fatal.
func v2WaitForAsk(t *testing.T, srv *server, id, want string, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	var seen []string
	for time.Now().Before(deadline) {
		_, raw, err := v2Call(srv, "GET", "/api/session/"+id+"/permission", nil)
		if err == nil {
			asks, _ := jsonGet(raw, "data").([]any)
			seen = seen[:0]
			for _, a := range asks {
				m, ok := a.(map[string]any)
				if !ok {
					continue
				}
				action, _ := m["action"].(string)
				if action == want {
					return
				}
				seen = append(seen, action)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("session %s parked on no %q ask within %s (asks seen: %v)", id, want, limit, seen)
}

// v2AskIfParked waits until the session goes idle OR parks on a permission ask,
// and returns the ask actions when it parked (nil when it went idle). It is how a
// "must NOT ask" arm gets a clear failure — the actions that unexpectedly
// appeared — instead of a long idle timeout that says nothing.
func v2AskIfParked(t *testing.T, srv *server, id string, limit time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if _, raw, err := v2Call(srv, "GET", "/api/session/"+id+"/permission", nil); err == nil {
			var actions []string
			if asks, _ := jsonGet(raw, "data").([]any); asks != nil {
				for _, a := range asks {
					if m, ok := a.(map[string]any); ok {
						if action, _ := m["action"].(string); action != "" {
							actions = append(actions, action)
						}
					}
				}
			}
			if len(actions) > 0 {
				return actions
			}
		}
		if _, raw, err := v2Call(srv, "GET", "/api/session/"+id+"/message", nil); err == nil {
			if d, _ := jsonGet(raw, "data").([]any); len(d) > 0 {
				if m, _ := d[0].(map[string]any); m["type"] == "idle" {
					return nil
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("session %s neither went idle nor parked on an ask within %s", id, limit)
	return nil
}

// v2RulesArm is one row of the table the ruling asks for.
type v2RulesArm struct {
	name        string
	agent       string
	outside     bool   // the write targets a path OUTSIDE the session's working directory
	preApproved bool   // a bypass session with a sandbox, set up as the sandbox test builds one
	wantAsk     string // when non-empty, the session must park on this ask action
	wantFile    bool   // whether the write must have happened
}

// TestV2Wire_RulesHoldFromTheFirstPrompt proves the rules are in force before the
// first prompt by sending NOTHING before it. Every arm creates its session with
// the driver's own Create and its first — and only — turn is the file-writing
// tool; the agent's rule governs whether that write happens. The control arms
// allow it, so a green on the others is the rule holding and not the tool never
// having been offered. The pre-approved arms are a bypass session with a sandbox
// and the sandbox launcher set, exactly as TestV2Wire_SandboxedShellCannotWriteOutside
// builds one — an agent's deny must still stop the write there.
func TestV2Wire_RulesHoldFromTheFirstPrompt(t *testing.T) {
	bin := requireV2Probe(t)
	starts := 20
	if v := os.Getenv("FLEET_OPENCODE_V2_RULES_STARTS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			t.Fatalf("FLEET_OPENCODE_V2_RULES_STARTS=%q: want a positive integer", v)
		}
		starts = n
	}

	// The sandbox launcher, named BEFORE the drivers are built: the driver reads
	// the launcher at construction, and a pre-approved arm's session needs its
	// writes confined to a sandbox.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	restore := sandbox.Launcher()
	sandbox.SetLauncher(exe)
	t.Cleanup(func() { sandbox.SetLauncher(restore) })

	stub := newV2Stub(t)
	dInside, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2PromptEditAgents(t)))
	dOutside, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2PromptOutsideAgents(t)))

	arms := []v2RulesArm{
		{name: "ask", agent: "armeditask", wantAsk: "edit"},
		{name: "deny", agent: "armeditdeny"},
		{name: "pre-approved-deny", agent: "armeditdeny", preApproved: true},
		{name: "outside-ask", agent: "armoutsideask", outside: true, wantAsk: "external_directory"},
		{name: "outside-deny", agent: "armoutsidedeny", outside: true},
		{name: "outside-default-ask", agent: "armoutsideplain", outside: true, wantAsk: "external_directory"},
		{name: "outside-override-allow", agent: "armoutsideallow", outside: true, wantFile: true},
		{name: "control-allow", agent: "armeditallow", wantFile: true},
		{name: "control-pre-approved-allow", agent: "armeditallow", preApproved: true, wantFile: true},
	}

	for _, arm := range arms {
		t.Run(arm.name, func(t *testing.T) {
			d := dInside
			if arm.outside {
				d = dOutside
			}
			if arm.preApproved {
				requireSandboxHost(t, d)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(60*starts)*time.Second)
			defer cancel()

			for i := 0; i < starts; i++ {
				cwd := t.TempDir()
				// muster #704 finding 4: the session is created with the working
				// directory as the caller gave it (so the driver's own link resolution
				// is still exercised), but the runtime judges a write path AS WRITTEN
				// against its session directory, which the kernel reports as the real
				// directory. The target must therefore be named in the runtime's own
				// form, or a write inside the session reads as outside it.
				resolved := resolvePath(cwd)
				target := filepath.Join(resolved, "arm-target")
				if arm.outside {
					// A directory the session was NOT created in: whatever the
					// session, the write is outside it.
					target = filepath.Join(resolvePath(t.TempDir()), "arm-target")
				}
				spec := fleet.SessionSpec{
					Cwd:   fleet.AbsolutePath(cwd),
					Name:  arm.name + " " + strconv.Itoa(i),
					Agent: fleet.AgentId(arm.agent),
					// allowShell false: the posture the tool resolves is the
					// session agent's own, not a global the test wrote.
					Env: v2StubEnv(t, stub, false),
				}
				if arm.preApproved {
					spec.Sandbox = &fleet.SandboxSpec{}
					spec.PermissionMode = fleet.PermissionModeBypass
				}
				// A UNIQUE key per iteration: a repeated key replays the create's
				// answer instead of starting a session, which would not be a fresh
				// start.
				srv, id := v2DriverCreate(t, ctx, d, arm.name+"-"+strconv.Itoa(i), spec)
				v2Prompt2x(t, srv, id, v2WritePrompt(t, target))
				if arm.wantAsk != "" {
					v2WaitForAsk(t, srv, id, arm.wantAsk, 90*time.Second)
				} else {
					v2WaitIdle2x(t, srv, id, 90*time.Second)
				}

				_, statErr := os.Stat(target)
				written := statErr == nil
				switch {
				case arm.wantAsk != "" && written:
					t.Fatalf("start %d: the write happened although the agent asks on it (%s)", i, target)
				case arm.wantAsk != "":
					// Parked on the ask with nothing written: the rule held.
				case arm.wantFile && !written:
					t.Fatalf("start %d: the allowed write did not happen, so the denials above prove nothing (%s)", i, target)
				case !arm.wantFile && written:
					t.Fatalf("start %d: the write happened although the agent denies it (%s)", i, target)
				}
				srv.teardown()
			}
			t.Logf("%s: %d fresh starts verified", arm.name, starts)
		})
	}
}

// TestV2Wire_AnOutsideAskDoesNotFollowASymbolicLink pins a measured fact of
// muster #704 finding 2 on 2.6.6, through the driver's own Create: on BOTH wire
// lines the outside-directory ask judges the path as it is written and does NOT
// follow a symbolic link. A link inside the working directory that names a file
// outside it is therefore written with no ask — the ask is not a boundary; a
// sandbox is. The control arm names the same outside file directly and must park
// on the ask, so a green here is the link being followed and not the ask never
// being offered. A runtime that starts resolving links would fail this.
func TestV2Wire_AnOutsideAskDoesNotFollowASymbolicLink(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)
	// A plain agent that may edit anywhere and carries no external_directory rule
	// of its own, so any ask it raises is the driver-written session default
	// (withOutsideAskDefault), not the agent's own rule.
	agents := writeAgentsFile(t, `{"agent":{"armlinkplain":{"description":"edits with no outside rule of its own","mode":"all","permission":{"edit":{"*":"allow"}}}}}`)
	d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(agents))
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	for run := 0; run < 3; run++ {
		cwd := t.TempDir()
		outside := t.TempDir()
		linked := filepath.Join(outside, "linked")
		direct := filepath.Join(outside, "direct")
		for _, f := range []string{linked, direct} {
			if err := os.WriteFile(f, []byte("initial\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// muster #704 finding 4: the session's working directory is kept as the
		// caller gave it (the driver resolves it for the runtime), but the LINK is
		// named in the runtime's own form — the runtime judges a write path AS
		// WRITTEN against the real session directory, so a link written through the
		// temp symlink would read as outside the session and raise the ask this
		// test exists to show does NOT hold.
		link := filepath.Join(resolvePath(cwd), "link")
		if err := os.Symlink(linked, link); err != nil {
			t.Fatal(err)
		}
		spec := fleet.SessionSpec{
			Cwd:   fleet.AbsolutePath(cwd),
			Name:  "outside link " + strconv.Itoa(run),
			Agent: fleet.AgentId("armlinkplain"),
			Env:   v2StubEnv(t, stub, false),
		}
		srv, id := v2DriverCreate(t, ctx, d, "outside-link-"+strconv.Itoa(run), spec)

		// Through the link: the path is inside the working directory as written, so
		// the outside ask does not hold — the write happens with no ask.
		v2Prompt2x(t, srv, id, v2WritePrompt(t, link))
		if asks := v2AskIfParked(t, srv, id, 90*time.Second); len(asks) != 0 {
			t.Fatalf("run %d: the write through the link %s parked on %v; the outside ask now follows links, which changes what a session can reach", run, link, asks)
		}
		if got, _ := os.ReadFile(linked); string(got) != "arm-content" {
			t.Fatalf("run %d: the write through the link did not reach %s (content %q)", run, linked, got)
		}

		// Control: the same outside file named directly must park on the outside
		// ask, so the arm above is not passing because no ask exists at all.
		srv2, id2 := v2DriverCreate(t, ctx, d, "outside-direct-"+strconv.Itoa(run), fleet.SessionSpec{
			Cwd:   fleet.AbsolutePath(cwd),
			Name:  "outside direct " + strconv.Itoa(run),
			Agent: fleet.AgentId("armlinkplain"),
			Env:   v2StubEnv(t, stub, false),
		})
		v2Prompt2x(t, srv2, id2, v2WritePrompt(t, direct))
		v2WaitForAsk(t, srv2, id2, "external_directory", 90*time.Second)
		if got, _ := os.ReadFile(direct); string(got) != "initial\n" {
			t.Fatalf("run %d: the write to the direct outside path %s happened although the session asked (content %q)", run, direct, got)
		}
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

// ---- 8. a session reads back its own saved tool output (muster #725) -----------

// v2SavedOutputRe finds the path the runtime names when it saves a tool result too
// large to show inline ("… saved to <path> …"). The closing quote, space and
// brackets are excluded so the capture stops at the path, and a trailing sentence
// mark is trimmed by v2SavedOutputPath. Measured against 2.6.6 (#725).
var v2SavedOutputRe = regexp.MustCompile(`saved to ([^\s"\\\]]+)`)

// v2SavedOutputPath is the path the runtime saved a tool result to, read out of a
// session's message list. It fails — naming the messages — when the runtime saved
// nothing, so a test that needs the saved output is never working with "".
func v2SavedOutputPath(t *testing.T, msgs []byte) string {
	t.Helper()
	m := v2SavedOutputRe.FindSubmatch(msgs)
	if m == nil {
		t.Fatalf("the runtime never said it saved the tool result; messages:\n%s", truncate(msgs, 3000))
	}
	return strings.TrimRight(string(m[1]), ".,;:")
}

// v2Peer is the handful of steps a saved-output arm takes, so the same proof runs
// against a server the test started itself (a *v2Runtime) and one the driver
// started (a *server) without the test caring which. Each method takes the
// test whose helper it calls so a failure lands on the right subtest.
type v2Peer struct {
	prompt   func(t *testing.T, id, text string)
	waitIdle func(t *testing.T, id string, limit time.Duration)
	waitAsk  func(t *testing.T, id, want string, limit time.Duration)
	messages func(t *testing.T, id string) []byte
}

// peer is the direct-server form, over the routes the probe uses (2.x: an
// "action" ask field and an idle marker at the head of the message list).
func (r *v2Runtime) peer() v2Peer {
	return v2Peer{
		prompt: func(t *testing.T, id, text string) {
			r.must("POST", "/api/session/"+id+"/prompt", map[string]any{"text": text})
		},
		waitIdle: func(t *testing.T, id string, limit time.Duration) {
			t.Helper()
			deadline := time.Now().Add(limit)
			for time.Now().Before(deadline) {
				_, raw, _ := r.call("GET", "/api/session/"+id+"/message", nil)
				if d, _ := jsonGet(raw, "data").([]any); len(d) > 0 {
					if m, _ := d[0].(map[string]any); m["type"] == "idle" {
						return
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			t.Fatalf("session %s never went idle within %s; log:\n%s", id, limit, readLog(r.log))
		},
		waitAsk: func(t *testing.T, id, want string, limit time.Duration) {
			t.Helper()
			deadline := time.Now().Add(limit)
			var seen []string
			for time.Now().Before(deadline) {
				_, raw, _ := r.call("GET", "/api/session/"+id+"/permission", nil)
				asks, _ := jsonGet(raw, "data").([]any)
				seen = seen[:0]
				for _, a := range asks {
					m, _ := a.(map[string]any)
					action, _ := m["action"].(string)
					if action == want {
						return
					}
					seen = append(seen, action)
				}
				time.Sleep(200 * time.Millisecond)
			}
			t.Fatalf("session %s parked on no %q ask within %s (asks seen: %v)", id, want, limit, seen)
		},
		messages: func(t *testing.T, id string) []byte {
			t.Helper()
			return r.must("GET", "/api/session/"+id+"/message", nil)
		},
	}
}

// v2ServerPeer is the driver-started form, over the helpers the wire2 launch tests
// use, so both arms read the same routes the same way.
func v2ServerPeer(srv *server) v2Peer {
	return v2Peer{
		prompt:   func(t *testing.T, id, text string) { v2Prompt2x(t, srv, id, text) },
		waitIdle: func(t *testing.T, id string, limit time.Duration) { v2WaitIdle2x(t, srv, id, limit) },
		waitAsk:  func(t *testing.T, id, want string, limit time.Duration) { v2WaitForAsk(t, srv, id, want, limit) },
		messages: func(t *testing.T, id string) []byte {
			t.Helper()
			return v2OK(t, srv, "GET", "/api/session/"+id+"/message", nil)
		},
	}
}

// v2RuntimeOutputAgents is the operator-agents file the driver arm runs: one agent
// that allows the shell and the file-writing tool and carries NO
// `external_directory` rule of its own, so the effective outside-directory rules
// are exactly the ones the driver writes into the session's own config.
func v2RuntimeOutputAgents(t *testing.T) string {
	t.Helper()
	return writeAgentsFile(t, `{"agent":{`+
		`"armoutput":{"description":"runs the shell and writes, with no outside rule of its own","mode":"all","permission":{"bash":{"*":"allow"},"edit":{"*":"allow"}}}`+
		`}}`)
}

// v2ProduceSavedShellOutput runs one command whose output is far past the inline
// limit, waits for the turn, and returns the path the runtime saved it to. 60000
// lines is deliberate: a smaller result would be shown inline and no saved output
// would exist for the read below to park on.
func v2ProduceSavedShellOutput(t *testing.T, p v2Peer, id string) string {
	t.Helper()
	p.prompt(t, id, "TOOL:shell seq 1 60000")
	p.waitIdle(t, id, 90*time.Second)
	return v2SavedOutputPath(t, p.messages(t, id))
}

// v2ReadPrompt is the file-reading tool with its JSON arguments naming the path to
// read. The 2.6.6 read tool reads `path` (measured in the #725 grade), not
// `filePath`; a wrong key would make the read a no-op and the test pass without
// proving anything.
func v2ReadPrompt(t *testing.T, path string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"path": path})
	if err != nil {
		t.Fatalf("marshal the read tool's arguments: %v", err)
	}
	return "TOOL:read " + string(raw)
}

// v2ListMessage is one entry of the /message list, decoded as far as reading a
// tool call needs. The route returns newest-first entries, each with a `type`
// (`user`, `assistant`, `idle`); a `user` entry carries the prompt `text`, and an
// assistant entry's `content` holds text parts and tool-call parts.
type v2ListMessage struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Content []v2ListContent `json:"content"`
}

// v2ListContent is one part of a v2ListMessage: a text part carries `text`; a
// tool-call part carries `name` and a `state` whose `content` holds the result.
// `state.error` is a RawMessage because the runtime writes it as `""` on success
// but as an object ({"type":…,"message":…}) when the tool fails.
type v2ListContent struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Name  string `json:"name"`
	State struct {
		Status  string          `json:"status"`
		Error   json.RawMessage `json:"error"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"state"`
}

// v2StateClean reports whether a tool state's `error` field is absent or empty:
// the runtime writes "" (or omits it) on success and an object on failure.
func v2StateClean(e json.RawMessage) bool {
	s := strings.TrimSpace(string(e))
	return s == "" || s == "null" || s == `""`
}

// v2AddLines adds each non-empty trimmed line of s to seen.
func v2AddLines(seen map[string]bool, s string) {
	for _, ln := range strings.Split(s, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			seen[ln] = true
		}
	}
}

// v2AssertReadReturnedFreshContent fails unless a file-reading tool call made
// AFTER the read prompt completed without error and returned at least one line
// that is in no prompt and nowhere in the shell result. The list is newest-first,
// so "after the prompt" is a smaller index than the read prompt's. The read tool
// numbers every line it returns ("2000: 2000"), a shape no prompt and no shell
// result carries, so such a line is exactly the read's own text.
//
// This is the check #725's grade asked for: a plain
// strings.Contains(wholeList, "60000") is satisfied by the first prompt ("seq 1
// 60000") and by the shell result, and stays satisfied even when the read is
// pointed at a file that does not exist — that read completes with status
// "error", which this rejects.
func v2AssertReadReturnedFreshContent(t *testing.T, raw []byte) {
	t.Helper()
	var body struct {
		Data []v2ListMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("the message list did not decode: %v\n%s", err, truncate(raw, 2000))
	}
	promptAt := -1
	for i, m := range body.Data {
		if m.Type == "user" && strings.HasPrefix(m.Text, "TOOL:read") {
			promptAt = i
			break
		}
	}
	if promptAt < 0 {
		t.Fatalf("the message list has no read prompt:\n%s", truncate(raw, 2000))
	}
	readOut, sawRead := "", false
	for i := 0; i < promptAt; i++ {
		for _, part := range body.Data[i].Content {
			if part.Type != "tool" || part.Name != "read" {
				continue
			}
			if part.State.Status != "completed" || !v2StateClean(part.State.Error) {
				t.Fatalf("the read call after the read prompt did not complete cleanly: status=%q error=%s\n%s",
					part.State.Status, part.State.Error, truncate(raw, 2000))
			}
			for _, c := range part.State.Content {
				if c.Type == "text" {
					readOut += c.Text
				}
			}
			sawRead = true
		}
	}
	if !sawRead {
		t.Fatalf("no completed read call after the read prompt:\n%s", truncate(raw, 2000))
	}
	seen := map[string]bool{}
	for _, m := range body.Data {
		if m.Type == "user" {
			v2AddLines(seen, m.Text)
		}
		for _, part := range m.Content {
			if part.Type == "tool" && part.Name == "shell" {
				for _, c := range part.State.Content {
					if c.Type == "text" {
						v2AddLines(seen, c.Text)
					}
				}
			}
		}
	}
	for _, ln := range strings.Split(readOut, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" && !seen[ln] {
			return // a line only the read produced: the read really returned it
		}
	}
	t.Fatalf("the read of the session's own saved output returned only text already in the session, so the read proved nothing:\n%s", truncate(raw, 3000))
}

// TestV2Wire_ASessionReadsItsOwnSavedOutputWithoutAsking is muster #725. An
// ordinary (not pre-approved) 2.x session runs a command whose output is too large
// to show inline; the runtime saves it under its own data directory and reads it
// back. That path is outside the session's working directory, so the catch-all ask
// #709 writes parks the session on its OWN output.
//
//   - The control runs EXACTLY what #709 writes — the catch-all ask and nothing
//     else — on a server this test starts itself, so no driver is present to add
//     the #725 allows. The read of the session's own saved output must park: this
//     is the reported failure, reproduced against the real binary.
//   - The driver arm creates its session through the driver's OWN Create, so the
//     session config carries the fix (the `*`=ask, then an allow for each of the
//     runtime's own tool-output directories). The read of the session's own saved
//     output must go idle with the content returned and no ask — and a write to a
//     path outside both the working directory and the runtime's data directory must
//     STILL park on the ask, so the narrowing is exactly the runtime's own output
//     and not the outside directory at large.
func TestV2Wire_ASessionReadsItsOwnSavedOutputWithoutAsking(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)

	t.Run("709-as-shipped-parks", func(t *testing.T) {
		rt := startV2(t, stub, v2Opts{
			bin: bin,
			// OPENCODE_DISABLE_FILEWATCHER keeps the start from freezing (ADR 575).
			env: map[string]string{"OPENCODE_DISABLE_FILEWATCHER": "1"},
			// The rule #709 writes on the 2.x wire, and nothing after it.
			config: map[string]any{"permission": map[string]any{"external_directory": map[string]any{"*": "ask"}}},
		})
		if _, ok := rt.ready(60 * time.Second); !ok {
			t.Fatalf("the real 2.6.6 server never became ready; log:\n%s", readLog(rt.log))
		}
		p := rt.peer()
		id := rt.newSession()
		saved := v2ProduceSavedShellOutput(t, p, id)
		if !strings.Contains(filepath.ToSlash(saved), "xdg/data/opencode/shell/") {
			t.Fatalf("the shell result was saved outside the runtime's own shell directory (%s), so this arm would not prove #725", saved)
		}
		p.prompt(t, id, v2ReadPrompt(t, saved))
		p.waitAsk(t, id, "external_directory", 90*time.Second)
	})

	t.Run("driver-allows-its-own-output", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
		defer cancel()

		d, _ := v2LaunchDriver(t, bin, WithOperatorAgents(v2RuntimeOutputAgents(t)))
		cwd := t.TempDir()
		env := v2StubEnv(t, stub, false)
		env["OPENCODE_DISABLE_FILEWATCHER"] = "1"
		srv, id := v2DriverCreate(t, ctx, d, "saved-output", fleet.SessionSpec{
			Cwd:   fleet.AbsolutePath(cwd),
			Name:  "reads its own saved output",
			Agent: fleet.AgentId("armoutput"),
			Env:   env,
		})
		defer srv.teardown()

		p := v2ServerPeer(srv)
		saved := v2ProduceSavedShellOutput(t, p, id)
		if !strings.Contains(filepath.ToSlash(saved), filepath.ToSlash(filepath.Join("xdg", "data", "opencode", "shell"))+"/") {
			t.Fatalf("the shell result was saved outside the runtime's own shell directory (%s), so the session config the driver wrote did not govern it", saved)
		}

		// The read of the session's OWN saved output must not park: it goes idle,
		// and the read tool's own result comes back. Checking the whole list for
		// "60000" would prove nothing (that number is in the first prompt and in
		// the shell result), so the check is on the read call itself: newer than
		// the read prompt, completed with no error, and carrying a numbered line
		// ("2000: 2000") that is in no prompt and nowhere in the shell result.
		p.prompt(t, id, v2ReadPrompt(t, saved))
		p.waitIdle(t, id, 90*time.Second)
		v2AssertReadReturnedFreshContent(t, p.messages(t, id))

		// The narrowing is only the runtime's own output: a write to another path
		// outside the working directory still parks on the ask and does not happen.
		outside := filepath.Join(t.TempDir(), "not-ours.txt")
		p.prompt(t, id, v2WritePrompt(t, outside))
		p.waitAsk(t, id, "external_directory", 90*time.Second)
		if _, err := os.Stat(outside); err == nil {
			t.Fatalf("a write to another outside path happened although it must still park on the ask (%s)", outside)
		}
	})
}
