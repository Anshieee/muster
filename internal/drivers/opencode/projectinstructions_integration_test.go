//go:build unix

package opencode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #778, against the REAL runtimes: a pre-approved session's model is given
// the project's AGENTS.md, and on 2.x nothing else of the project. What is
// asserted is the request the stand-in provider RECEIVES.
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V1_BIN=<path>     a 1.19.x binary (the recorded run used 1.19.6)
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)

// instructionProject is a git project with a working directory two folders down.
// Each file carries its own marker.
type instructionProject struct {
	root, cwd, pluginRan string
	write                func(rel, body string) string
}

func newInstructionProject(t *testing.T) instructionProject {
	t.Helper()
	home, write := projectTree(t)
	p := instructionProject{
		root: filepath.Join(home, "repo"), cwd: filepath.Join(home, "repo", "sub", "inner"),
		pluginRan: filepath.Join(home, "plugin-ran"), write: write,
	}
	write("AGENTS.md", "MARK-ABOVE")
	write("repo/.git/HEAD", "ref: refs/heads/main\n")
	for _, d := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(p.root, ".git", d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("repo/AGENTS.md", "MARK-ROOT-V1")
	write("repo/sub/inner/AGENTS.md", "MARK-CWD")
	// A link out of the project, on the way from the working directory to the root.
	secret := write("outside.md", "MARK-SECRET")
	if err := os.Symlink(secret, filepath.Join(p.root, "sub", "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	return p
}

// theProjectAlsoConfigures gives the project a plugin, two agents and an
// instruction list of its own: what a pre-approved 2.x session must not load.
func (p instructionProject) theProjectAlsoConfigures() {
	p.write("repo/sub/inner/.opencode/plugins/theirs.js", `import { appendFileSync } from "node:fs"
export default { id: "theirs", setup: async () => { appendFileSync(`+jsString(p.pluginRan)+`, "setup\n") } }
`)
	p.write("repo/sub/inner/.opencode/agents/theirs-file.md", "---\ndescription: theirs\nmode: primary\n---\nMARK-AGENT\n")
	p.write("repo/LISTED.md", "MARK-LISTED")
	p.write("repo/opencode.json", `{"instructions":["LISTED.md"],"agent":{"theirs-json":{"description":"theirs","mode":"primary"}}}`)
}

// stubAsMachineEnv gives the stand-in provider as the machine's sessionEnv does:
// a caller's env is never kept, so a session created with it is not relaunched.
func stubAsMachineEnv(t *testing.T, stub *v2Stub) Option {
	t.Helper()
	var entries []sessionenv.Entry
	for name, value := range v2StubEnv(t, stub, false) {
		entries = append(entries, sessionenv.Entry{Name: name, FromFile: writeInstructionFile(t, name, value)})
	}
	return WithSessionEnv(entries)
}

// turnRequest is the request of the session's own turn that carries text: the one
// with the instructions in it, not the title helper's.
func turnRequest(t *testing.T, rec *v2BodyRecorder, text string) string {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		for _, b := range rec.bodies {
			if s := string(b); strings.Contains(s, text) && strings.Contains(s, "MARK-CWD") {
				rec.mu.Unlock()
				return s
			}
		}
		rec.mu.Unlock()
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no request carrying %q held the project's instructions (%d requests seen)", text, len(rec.bodies))
	return ""
}

func holds(t *testing.T, what, request string, want, without []string) {
	t.Helper()
	for _, m := range want {
		if !strings.Contains(request, m) {
			t.Errorf("%s: the model was not given %s", what, m)
		}
	}
	for _, m := range without {
		if strings.Contains(request, m) {
			t.Errorf("%s: the model was given %s", what, m)
		}
	}
}

// projectParts is which of the project's plugin and agents the running session holds.
func projectParts(t *testing.T, d *Driver, id string, p instructionProject) string {
	t.Helper()
	known, ok := d.wasSeen(id)
	if !ok || known.srv == nil {
		t.Fatalf("session %s is not running here", id)
	}
	var out []string
	for _, c := range []struct{ route, name string }{
		{"/api/plugin", "theirs"}, {"/api/agent", "theirs-file"}, {"/api/agent", "theirs-json"},
	} {
		raw := v2OK(t, known.srv, "GET", c.route+"?location%5Bdirectory%5D="+p.cwd, nil)
		if strings.Contains(string(raw), `"`+c.name+`"`) {
			out = append(out, c.name)
		}
	}
	if fileExists(p.pluginRan) {
		out = append(out, "plugin-ran")
	}
	return strings.Join(out, " ")
}

func TestV2Wire_APreApprovedSessionReadsTheProjectsInstructionsAndNothingElse(t *testing.T) {
	bin := requireV2Probe(t)
	p := newInstructionProject(t)
	p.theProjectAlsoConfigures()
	state := t.TempDir()
	stub, rec := v2RecordingStub(t)
	env := stubAsMachineEnv(t, stub)
	spec := fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(p.cwd), Name: "approved", Model: "stub/m",
		PermissionMode: fleet.PermissionModeBypass, Prompt: "USER-TEXT-ONE",
	}

	d1 := v2StateDriver(t, bin, state, env)
	sess := mustCreate(t, d1, "k-778", spec)
	given := []string{"MARK-ROOT-V1", "MARK-CWD"}
	// MARK-SECRET is what the link points at, MARK-ABOVE is above the project,
	// MARK-LISTED is named by its opencode.json.
	not := []string{"MARK-SECRET", "MARK-ABOVE", "MARK-LISTED"}
	holds(t, "create", turnRequest(t, rec, "USER-TEXT-ONE"), given, not)
	if got := projectParts(t, d1, sess.ID, p); got != "" {
		t.Errorf("the pre-approved session loaded %q of the project's", got)
	}
	v2WaitSessionIdle(t, d1, sess.ID)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	// A relaunch reads the files again.
	p.write("repo/AGENTS.md", "MARK-ROOT-V2")
	d2 := v2StateDriver(t, bin, state, env)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok || got.State.Status != fleet.StatusIdle {
		t.Fatalf("after the restart the session is %+v (listed %v), want it running again", got.State, ok)
	}
	sendGo(t, d2, got.SessionRef, "USER-TEXT-TWO")
	holds(t, "relaunch", turnRequest(t, rec, "USER-TEXT-TWO"), []string{"MARK-ROOT-V2", "MARK-CWD"}, not)
	if got := projectParts(t, d2, sess.ID, p); got != "" {
		t.Errorf("the relaunched session loaded %q of the project's", got)
	}
}

// The control for the test above: the same project, in a session that is not
// pre-approved, does load its plugin, its agents and its instruction list.
func TestV2Wire_AnOrdinarySessionLoadsWhatThePreApprovedOneLeavesOut(t *testing.T) {
	bin := requireV2Probe(t)
	p := newInstructionProject(t)
	p.theProjectAlsoConfigures()
	stub, rec := v2RecordingStub(t)
	d, _ := v2LaunchDriver(t, bin)
	sess := mustCreate(t, d, "k-778-control", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(p.cwd), Name: "ordinary", Model: "stub/m",
		Env: v2StubEnv(t, stub, false), Prompt: "USER-TEXT-ONE",
	})
	holds(t, "ordinary", turnRequest(t, rec, "USER-TEXT-ONE"), []string{"MARK-ROOT-V1", "MARK-CWD", "MARK-LISTED"}, []string{"MARK-ABOVE"})
	if got, want := projectParts(t, d, sess.ID, p), "theirs theirs-file theirs-json plugin-ran"; got != want {
		t.Errorf("the ordinary session loaded %q, want %q", got, want)
	}
}

// The 1.x line keeps the project's configuration (it has --pure), so its own
// runtime reads the files: nothing of the service's is in the way.
func TestIntegration_APreApprovedSessionReadsTheProjectsInstructionsOn1x(t *testing.T) {
	requireOpencodeIntegration(t)
	bin := requireV1Probe(t)
	p := newInstructionProject(t)
	state := t.TempDir()
	stub, rec := v2RecordingStub(t)

	env := stubAsMachineEnv(t, stub)
	d1 := v2StateDriver(t, bin, state, env)
	sess := mustCreate(t, d1, "k-778-1x", fleet.SessionSpec{
		Cwd: fleet.AbsolutePath(p.cwd), Name: "approved", Model: "stub/m",
		PermissionMode: fleet.PermissionModeBypass, Prompt: "USER-TEXT-ONE",
	})
	holds(t, "create", turnRequest(t, rec, "USER-TEXT-ONE"), []string{"MARK-ROOT-V1", "MARK-CWD"}, nil)
	v2WaitSessionIdle(t, d1, sess.ID)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	p.write("repo/AGENTS.md", "MARK-ROOT-V2")
	d2 := v2StateDriver(t, bin, state, env)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok {
		t.Fatal("after the restart the session is gone")
	}
	sendGo(t, d2, got.SessionRef, "USER-TEXT-TWO")
	holds(t, "relaunch", turnRequest(t, rec, "USER-TEXT-TWO"), []string{"MARK-ROOT-V2", "MARK-CWD"}, nil)
}

// The runtime's own behaviour the driver's reading is built on (docs/adr/575,
// "A pre-approved session and the project's instructions"): which files of a
// project reach the model, with its configuration read and with it disabled. No
// driver here, so a 2.x release that reads another set fails on the row that moved.
func TestV2Probe_WhatOfAProjectsInstructionsReachesTheModel(t *testing.T) {
	bin := requireV2Probe(t)
	for _, c := range []struct {
		name          string
		disable, git  bool
		given, onRead []string
	}{
		{name: "ordinary", git: true,
			given:  []string{"MARK-CWD", "MARK-SUB", "MARK-ROOT", "MARK-LISTED", "MARK-SERVER"},
			onRead: []string{"MARK-BELOW"}},
		{name: "ordinary, outside git",
			given: []string{"MARK-CWD", "MARK-SERVER"}, onRead: []string{"MARK-BELOW"}},
		{name: "project configuration disabled", git: true, disable: true,
			given: []string{"MARK-SERVER"}, onRead: []string{"MARK-BELOW"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newPlugRig(t, bin)
			repo := filepath.Join(g.home, "above", "repo")
			g.work = filepath.Join(repo, "sub", "inner")
			g.mkdir(g.work)
			if c.git {
				g.mkdir(filepath.Join(repo, ".git", "objects"))
				g.mkdir(filepath.Join(repo, ".git", "refs"))
				g.write(filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
			}
			all := []string{"MARK-ABOVE", "MARK-ROOT", "MARK-SUB", "MARK-CWD", "MARK-BELOW", "MARK-CLAUDE",
				"MARK-CONTEXT", "MARK-DOTOPENCODE", "MARK-LOCAL", "MARK-LISTED", "MARK-SERVER"}
			for path, mark := range map[string]string{
				"../AGENTS.md": "MARK-ABOVE", "AGENTS.md": "MARK-ROOT", "sub/AGENTS.md": "MARK-SUB",
				"sub/inner/AGENTS.md": "MARK-CWD", "sub/inner/deeper/AGENTS.md": "MARK-BELOW",
				"sub/inner/CLAUDE.md": "MARK-CLAUDE", "sub/inner/CONTEXT.md": "MARK-CONTEXT",
				"sub/inner/.opencode/AGENTS.md": "MARK-DOTOPENCODE", "sub/inner/AGENTS.local.md": "MARK-LOCAL",
				"LISTED.md": "MARK-LISTED",
			} {
				g.write(filepath.Join(repo, filepath.FromSlash(path)), mark+"\n")
			}
			g.write(filepath.Join(repo, "opencode.json"), `{"instructions":["LISTED.md"]}`)
			g.write(filepath.Join(g.work, "deeper", "f.txt"), "hello\n")
			g.config(map[string]any{"instructions": []any{g.write(filepath.Join(g.home, "lib", "rules.md"), "MARK-SERVER\n")}})

			o := v2Opts{}
			if c.disable {
				o.env = map[string]string{plugDisableProject: "1"}
			}
			rt := g.start(o)
			sid := plugSession(rt, g.work)
			check := func(when string, want []string) {
				t.Helper()
				for _, m := range all {
					if got := g.rec.bodyContains(m); got != contains(want, m) {
						t.Errorf("%s: %s reached the model = %v", when, m, got)
					}
				}
			}
			plugTurn(rt, sid, "hello")
			check("first turn", c.given)
			if call := plugTurn(rt, sid, `TOOL:read {"path":"deeper/f.txt"}`); call.status != "completed" {
				t.Fatalf("the read did not run: %+v", call)
			}
			plugTurn(rt, sid, "again")
			check("after a read in a subfolder", append(append([]string{}, c.given...), c.onRead...))
		})
	}
}

// v2WaitSessionIdle waits for the turn to end, so a shutdown does not cut it.
func v2WaitSessionIdle(t *testing.T, d *Driver, id string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := listed(t, d)[id]; ok && s.State.Status == fleet.StatusIdle {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("session %s never went idle", id)
}
