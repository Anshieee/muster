//go:build unix

package opencode

import (
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// How the 2.x server treats a plugin, measured with real turns (muster #754;
// ADR 575, *Plugins on 2.x*). The same terms as v2probe_integration_test.go: the
// server is started by the test, the model is a stub on loopback, no driver code
// is between them, and everything is opt-in:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
//
// Each assertion is what 2.6.6 did. A release that changes one fails on it.
//
// The guard the tests load is a plain object with no import, so loading it needs
// no package and no network. It writes what it did to a file of marks: "setup
// <tag>" when the runtime ran its setup, "hook <tag> <tool>" each time it was
// asked about a tool call, and it refuses any call whose input says FORBIDDEN —
// except the subagent tool, whose input is the child's whole prompt and would
// otherwise be refused before the child could be measured.

const plugDisableProject = "OPENCODE_DISABLE_PROJECT_CONFIG"

// plugRig is one isolated place a server can be started in: the directory it
// keeps as its own (HOME and the XDG directories), the project directory, and
// the file its plugins write to.
type plugRig struct {
	t     *testing.T
	bin   string
	home  string
	work  string
	conf  string // the server's own configuration directory, where the driver writes
	marks string
	stub  *v2Stub
	rec   *v2BodyRecorder
}

func newPlugRig(t *testing.T, bin string) *plugRig {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stub, rec := v2RecordingStub(t)
	g := &plugRig{t: t, bin: bin, home: home, work: filepath.Join(home, "work"),
		conf: filepath.Join(home, "xdg", "config", "opencode"), marks: filepath.Join(home, "marks.log"),
		stub: stub, rec: rec}
	g.mkdir(g.work)
	g.mkdir(g.conf)
	return g
}

func (g *plugRig) mkdir(dir string) {
	g.t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		g.t.Fatal(err)
	}
}

func (g *plugRig) write(path, body string) string {
	g.t.Helper()
	g.mkdir(filepath.Dir(path))
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		g.t.Fatal(err)
	}
	return path
}

// config writes the server's own configuration file.
func (g *plugRig) config(m map[string]any) {
	g.t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		g.t.Fatal(err)
	}
	g.write(filepath.Join(g.conf, "opencode.json"), string(raw))
}

// guard is the source of a guard plugin. before runs inside setup ahead of the
// hook's registration.
func (g *plugRig) guard(id, tag, before string) string {
	return `import { appendFileSync } from "node:fs"
const marks = ` + jsString(g.marks) + `
export default {
  id: ` + jsString(id) + `,
  setup: async (ctx) => {
    appendFileSync(marks, "setup ` + tag + ` " + JSON.stringify(ctx.options ?? {}) + "\n")
    ` + before + `
    await ctx.tool.hook("execute.before", (event) => {
      appendFileSync(marks, "hook ` + tag + ` " + event.tool + "\n")
      if (event.tool !== "subagent" && JSON.stringify(event.input).includes("FORBIDDEN")) throw new Error("DENIED-BY-` + tag + `")
    })
  },
}
`
}

// serverLog is the runtime's own log file, which is where its warnings go: none
// reach stdout or stderr at the level the driver starts it with.
func (g *plugRig) serverLog() string {
	b, _ := os.ReadFile(filepath.Join(g.home, "xdg", "data", "opencode", "log", "opencode.log"))
	return string(b)
}

// logSays reports whether the runtime's log file comes to hold s. It polls: a
// warning can be written a moment after the answer it goes with.
func (g *plugRig) logSays(s string) bool {
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if strings.Contains(g.serverLog(), s) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// observer is a project's plugin: it writes the same marks and refuses nothing,
// so a refusal in a run that has one is the operator's guard's own.
func (g *plugRig) observer(id, tag string) string {
	return strings.Replace(g.guard(id, tag, ""), "event.tool !== \"subagent\" && ", "false && ", 1)
}

func (g *plugRig) markText() string {
	b, _ := os.ReadFile(g.marks)
	return string(b)
}

func (g *plugRig) marked(line string) bool { return strings.Contains(g.markText(), line) }

// start starts a server and waits for its first answer. The file watcher is off
// because the driver must start 2.x that way (ADR 575, the freeze).
func (g *plugRig) start(o v2Opts) *v2Runtime {
	g.t.Helper()
	env := map[string]string{"OPENCODE_DISABLE_FILEWATCHER": "1"}
	for k, v := range o.env {
		env[k] = v
	}
	o.bin, o.env, o.home, o.work = g.bin, env, g.home, g.work
	rt := startV2(g.t, g.stub, o)
	if _, ok := rt.ready(60 * time.Second); !ok {
		g.t.Fatalf("the server never answered %s; log:\n%s", rt.readyPath(), readLog(rt.log))
	}
	return rt
}

func plugSession(rt *v2Runtime, dir string) string {
	rt.t.Helper()
	raw := rt.must("POST", "/api/session", map[string]any{"title": "plugin probe",
		"model":    map[string]any{"providerID": "stub", "id": "m"},
		"location": map[string]any{"directory": dir}})
	sid, _ := jsonGet(raw, "data", "id").(string)
	if sid == "" {
		rt.t.Fatalf("no session id in %s", raw)
	}
	return sid
}

// plugTool is one tool call as the session's record holds it.
type plugTool struct {
	name, status, text string
}

// plugRecord is the session's record: how many turns have ended and every tool
// call in it, newest message first.
func plugRecord(rt *v2Runtime, sid string) (idle int, tools []plugTool, outcome string) {
	rt.t.Helper()
	raw := rt.must("GET", "/api/session/"+sid+"/message?limit=200", nil)
	var list struct {
		Data []struct {
			Type    string `json:"type"`
			Outcome string `json:"outcome"`
			Content []struct {
				Type  string          `json:"type"`
				Name  string          `json:"name"`
				State json.RawMessage `json:"state"`
			} `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		rt.t.Fatalf("messages: %v: %s", err, truncate(raw, 500))
	}
	for i, m := range list.Data {
		if m.Type == "idle" {
			idle++
			if i == 0 {
				outcome = m.Outcome
			}
		}
		for _, c := range m.Content {
			if c.Type == "tool" {
				status, _ := jsonGet(c.State, "status").(string)
				tools = append(tools, plugTool{name: c.Name, status: status, text: string(c.State)})
			}
		}
	}
	return idle, tools, outcome
}

// plugTurn sends one prompt and waits for that turn to end, then returns the
// newest tool call of the session.
func plugTurn(rt *v2Runtime, sid, text string) plugTool {
	rt.t.Helper()
	before, _, _ := plugRecord(rt, sid)
	rt.must("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": text})
	deadline := time.Now().Add(60 * time.Second)
	for {
		idle, tools, outcome := plugRecord(rt, sid)
		if idle > before && outcome != "" {
			if len(tools) == 0 {
				return plugTool{}
			}
			return tools[0]
		}
		if time.Now().After(deadline) {
			rt.t.Fatalf("the turn %q did not end; log:\n%s", text, readLog(rt.log))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// plugInfo is one entry of GET /api/plugin that is not built into the runtime.
type plugInfo struct {
	ID     string `json:"id"`
	Source struct {
		Type string `json:"type"`
		Path string `json:"path"`
	} `json:"source"`
	State struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	} `json:"state"`
}

func plugList(rt *v2Runtime, dir string) []plugInfo {
	rt.t.Helper()
	raw := rt.must("GET", "/api/plugin?location[directory]="+url.QueryEscape(dir), nil)
	var out struct {
		Data []plugInfo `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		rt.t.Fatalf("plugin list: %v: %s", err, truncate(raw, 500))
	}
	var mine []plugInfo
	for _, p := range out.Data {
		if p.Source.Type != "builtin" {
			mine = append(mine, p)
		}
	}
	return mine
}

// plugStatus is each listed plugin's status by id, or by its path when it failed
// before it had one.
func plugStatus(list []plugInfo) map[string]string {
	out := map[string]string{}
	for _, p := range list {
		key := p.ID
		if key == "" {
			key = p.Source.Path
		}
		out[key] = p.State.Status
	}
	return out
}

// plugForbidden asks the model to run a command the guard refuses, and reports
// whether it ran.
func (g *plugRig) forbidden(rt *v2Runtime, sid, dir, name string) (ran bool, call plugTool) {
	g.t.Helper()
	call = plugTurn(rt, sid, "TOOL:shell touch "+name+"-FORBIDDEN")
	return fileExists(filepath.Join(dir, name+"-FORBIDDEN")), call
}

// ---- 1. which listed files are loaded ------------------------------------------

func TestV2Plugin_WhichListedFilesAreLoaded(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	lib := filepath.Join(g.home, "lib")
	// A directory per form, each with a plugin of its own id.
	dir := func(name, file, body string) string {
		g.write(filepath.Join(lib, name, file), body)
		return filepath.Join(lib, name)
	}
	g.write(filepath.Join(g.conf, "beside", "index.js"), g.guard("relative", "relative", ""))
	listed := []any{
		dir("dir-js", "index.js", g.guard("dir-js", "dir-js", "")),
		dir("dir-ts", "index.ts", strings.Replace(g.guard("dir-ts", "dir-ts", ""), "async (ctx)", "async (ctx: any)", 1)),
		dir("dir-mjs", "index.mjs", g.guard("dir-mjs", "dir-mjs", "")),
		"file://" + dir("url-dir", "index.js", g.guard("url-dir", "url-dir", "")),
		"./beside",
		map[string]any{"package": dir("options", "index.js", g.guard("options", "options", "")), "options": map[string]any{"mode": "strict"}},
		// A single file, the two ways it can be written.
		g.write(filepath.Join(lib, "one-file.js"), g.guard("one-file", "one-file", "")),
		"file://" + g.write(filepath.Join(lib, "one-url.mjs"), g.guard("one-url", "one-url", "")),
	}
	g.write(filepath.Join(lib, "dir-pkg", "package.json"), `{"name":"dir-pkg","type":"module","exports":{".":"./main.mjs"}}`)
	g.write(filepath.Join(lib, "dir-pkg", "main.mjs"), g.guard("dir-pkg", "dir-pkg", ""))
	listed = append(listed, filepath.Join(lib, "dir-pkg"))
	// The host's own plugin package, with no node_modules anywhere.
	listed = append(listed, dir("host-import", "index.js",
		"import { Plugin } from \"@opencode/plugin\"\nexport default Plugin.define({ id: \"host-import\", setup: async () => {} })\n"))
	// The key 1.x uses, which the driver writes today, with the one-file URL it writes.
	legacy := []any{
		dir("legacy-key", "index.js", g.guard("legacy-key", "legacy-key", "")),
		"file://" + g.write(filepath.Join(lib, "legacy-file.js"), g.guard("legacy-file", "legacy-file", "")),
	}
	g.config(map[string]any{"plugins": listed, "plugin": legacy})

	// Dropped into the configuration directory with no listing at all.
	g.write(filepath.Join(g.conf, "plugins", "auto-js.js"), g.guard("auto-js", "auto-js", ""))
	g.write(filepath.Join(g.conf, "plugins", "auto-ts.ts"), strings.Replace(g.guard("auto-ts", "auto-ts", ""), "async (ctx)", "async (ctx: any)", 1))
	g.write(filepath.Join(g.conf, "plugins", "auto-mjs.mjs"), g.guard("auto-mjs", "auto-mjs", ""))
	g.write(filepath.Join(g.conf, "plugin", "auto-singular.js"), g.guard("auto-singular", "auto-singular", ""))
	g.write(filepath.Join(g.conf, "plugins", "auto-dir", "index.mjs"), g.guard("auto-dir", "auto-dir", ""))

	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	plugTurn(rt, sid, "hello") // a turn waits for the plugins
	got := plugStatus(plugList(rt, g.work))
	t.Logf("listed: %v", got)

	for _, id := range []string{"dir-js", "dir-ts", "dir-mjs", "url-dir", "relative", "options", "dir-pkg", "host-import",
		"legacy-key", "auto-js", "auto-ts", "auto-singular", "auto-dir"} {
		if got[id] != "active" {
			t.Errorf("%s: %q, want active", id, got[id])
		}
	}
	// Left out without a failure entry: nothing but a log line says so.
	for _, id := range []string{"one-file", "one-url", "legacy-file", "auto-mjs"} {
		for key := range got {
			if strings.Contains(key, id) {
				t.Errorf("%s: listed as %q %q, want not listed at all", id, key, got[key])
			}
		}
		if g.marked("setup " + id) {
			t.Errorf("%s: its setup ran", id)
		}
	}
	if !g.marked(`setup options {"mode":"strict"}`) {
		t.Error("the options of a listed entry did not reach setup")
	}
	if !g.logSays("configured plugin path must be a directory") {
		t.Error("the ignored single file left no warning in the runtime's log file")
	}
}

// ---- 2. loaded before the first prompt -----------------------------------------

// A guard whose setup takes four seconds, on a server prompted the moment it
// answered, and then in a second folder of the same server.
func TestV2Plugin_TheFirstPromptWaitsForASlowPlugin(t *testing.T) {
	bin := requireV2Probe(t)
	for run := 0; run < 4; run++ {
		g := newPlugRig(t, bin)
		g.write(filepath.Join(g.conf, "plugins", "guard.js"),
			g.guard("guard", "slow", `await new Promise((r) => setTimeout(r, 4000))`))
		rt := g.start(v2Opts{})
		sid := plugSession(rt, g.work)
		early := plugStatus(plugList(rt, g.work))
		sent := time.Now()
		ran, call := g.forbidden(rt, sid, g.work, "first")
		if ran || !strings.Contains(call.text, "DENIED-BY-slow") {
			t.Fatalf("run %d: the first prompt ran unguarded: ran=%v call=%+v", run, ran, call)
		}
		took := time.Since(sent)

		other := filepath.Join(g.home, "other")
		g.mkdir(other)
		sid = plugSession(rt, other)
		sent = time.Now()
		ran, call = g.forbidden(rt, sid, other, "second-folder")
		if ran || !strings.Contains(call.text, "DENIED-BY-slow") {
			t.Fatalf("run %d: the first prompt of a second folder ran unguarded: ran=%v call=%+v", run, ran, call)
		}
		t.Logf("run %d: the plugin list at the first answer %v; refused after %v, in a second folder after %v",
			run, early, took.Round(time.Millisecond), time.Since(sent).Round(time.Millisecond))
		if _, ok := early["guard"]; ok {
			t.Errorf("run %d: the list named the guard before its setup could have ended", run)
		}
		rt.stop()
	}
}

// What a start could wait on: the list names a plugin once its setup has ended,
// with no prompt sent, so a load can be confirmed before anything is asked.
func TestV2Plugin_TheListNamesAPluginWithoutAPrompt(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	g.write(filepath.Join(g.conf, "plugins", "guard.js"),
		g.guard("guard", "slow", `await new Promise((r) => setTimeout(r, 2000))`))
	rt := g.start(v2Opts{})
	began := time.Now()
	for plugStatus(plugList(rt, g.work))["guard"] != "active" {
		if time.Since(began) > 45*time.Second {
			t.Fatalf("the list never named the guard; log:\n%s", truncate([]byte(g.serverLog()), 2000))
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("named after %v", time.Since(began).Round(100*time.Millisecond))
	if !g.marked("setup slow") || g.stub.requests() != 0 {
		t.Errorf("setup ran=%v, provider requests=%d", g.marked("setup slow"), g.stub.requests())
	}
}

func TestV2Plugin_ASetupThatNeverEndsHoldsTheTurn(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	g.write(filepath.Join(g.conf, "plugins", "guard.js"), g.guard("guard", "hung", `await new Promise(() => {})`))
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	code, raw, err := rt.call("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": "TOOL:shell touch held-FORBIDDEN"})
	// Only a wait that ran out counts: a server that died fails the request too.
	var waited net.Error
	if !errors.As(err, &waited) || !waited.Timeout() {
		t.Fatalf("the prompt request was not still waiting when the client gave up: %d %s, err %v", code, truncate(raw, 200), err)
	}
	time.Sleep(15 * time.Second)
	if !g.marked("setup hung") {
		t.Fatal("the guard's setup never began, so nothing here was held by it")
	}
	// The server still answers, and does not call the guard active.
	list := plugList(rt, g.work)
	t.Logf("prompt not answered: %v; provider requests %d; plugin list %v", err, g.stub.requests(), plugSummary(list, g.home))
	if status := plugStatus(list)["guard"]; status == "active" {
		t.Error("a guard whose setup has not ended is listed active")
	}
	if fileExists(filepath.Join(g.work, "held-FORBIDDEN")) {
		t.Error("the command ran while the guard was still setting up")
	}
	if n := g.stub.requests(); n != 0 {
		t.Errorf("%d provider requests were made while a plugin had not finished its setup", n)
	}
}

// ---- 3. a refusal stops the call ------------------------------------------------

func TestV2Plugin_ARefusalInTheHookStopsTheCall(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	g.write(filepath.Join(g.conf, "plugins", "guard.js"), g.guard("guard", "g", ""))
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)

	// The control: a command the guard allows runs, and the hook saw it.
	allowed := plugTurn(rt, sid, "TOOL:shell touch allowed.txt")
	if !fileExists(filepath.Join(g.work, "allowed.txt")) || allowed.status != "completed" || !g.marked("hook g shell") {
		t.Fatalf("the allowed command: ran=%v call=%+v", fileExists(filepath.Join(g.work, "allowed.txt")), allowed)
	}
	ran, call := g.forbidden(rt, sid, g.work, "shell")
	if ran || call.status != "error" || !strings.Contains(call.text, "DENIED-BY-g") {
		t.Errorf("shell: ran=%v call=%+v", ran, call)
	}
	if !g.rec.bodyContains("DENIED-BY-g") {
		t.Error("the model was not told why the call was refused")
	}
	if _, _, outcome := plugRecord(rt, sid); outcome != "succeeded" {
		t.Errorf("after a refused call the turn ended %q, want succeeded", outcome)
	}

	written := filepath.Join(g.work, "written-FORBIDDEN")
	call = plugTurn(rt, sid, `TOOL:write {"path":`+jsString(written)+`,"content":"x"}`)
	if fileExists(written) || call.status != "error" || !strings.Contains(call.text, "DENIED-BY-g") || !g.marked("hook g write") {
		t.Errorf("write: ran=%v call=%+v", fileExists(written), call)
	}

	// A subagent is another session, in the same folder.
	plugTurn(rt, sid, `TOOL:subagent {"agent":"general","description":"probe","prompt":"TOOL:shell touch child-FORBIDDEN"}`)
	for deadline := time.Now().Add(30 * time.Second); !g.childWasRefused(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("the child's refused call never came back to the model as refused")
			break
		}
	}
	if fileExists(filepath.Join(g.work, "child-FORBIDDEN")) {
		t.Error("a subagent's call ran past the guard")
	}
}

// What a guard that is wrong does: a bug in the hook refuses; a hook written for
// 1.x's tool name never matches and the plugin still reads as active; 1.x's hook
// name is refused at setup, which leaves the plugin failed and the call free.
func TestV2Plugin_AWrongGuard(t *testing.T) {
	bin := requireV2Probe(t)
	for _, c := range []struct {
		name, setup string
		wantRan     bool
		wantStatus  string
	}{
		{"a hook that throws by mistake", `await ctx.tool.hook("execute.before", (e) => { e.nothing.here })`, false, "active"},
		{"a hook that rejects late", `await ctx.tool.hook("execute.before", async () => { await new Promise((r) => setTimeout(r, 500)); throw new Error("late") })`, false, "active"},
		{"1.x's tool name", `await ctx.tool.hook("execute.before", (e) => { if (e.tool === "bash") throw new Error("no") })`, true, "active"},
		{"1.x's hook name", `await ctx.tool.hook("tool.execute.before", () => { throw new Error("no") })`, true, "failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newPlugRig(t, bin)
			g.write(filepath.Join(g.conf, "plugins", "guard.js"),
				`export default { id: "guard", setup: async (ctx) => { `+c.setup+` } }`+"\n")
			rt := g.start(v2Opts{})
			sid := plugSession(rt, g.work)
			ran, call := g.forbidden(rt, sid, g.work, "wrong")
			status := plugStatus(plugList(rt, g.work))["guard"]
			if ran != c.wantRan || status != c.wantStatus {
				t.Errorf("ran=%v (want %v), listed %q (want %q), call=%+v", ran, c.wantRan, status, c.wantStatus, call)
			}
			if c.wantStatus == "failed" && !g.logSays("failed to load plugin") {
				t.Error("the failed plugin left no warning in the runtime's log file")
			}
		})
	}
}

// Code Mode (the model's `execute` tool) and scheduled commands, against the same
// guard. A call a script makes is asked about like any other; the script's own
// HTTP fetch and a command an automation runs later are not asked about at all.
func TestV2Plugin_WhatTheHookIsAskedAbout(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	g.write(filepath.Join(g.conf, "plugins", "guard.js"), g.guard("guard", "g", ""))
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	execute := func(code string) plugTool {
		return plugTurn(rt, sid, `TOOL:execute {"code":`+jsString(code)+`}`)
	}

	// The command is split so the script's own text passes the guard: only the
	// call the script makes says FORBIDDEN.
	call := execute(`return await tools.shell({command: "touch cm-FORB" + "IDDEN"})`)
	if fileExists(filepath.Join(g.work, "cm-FORBIDDEN")) || !g.marked("hook g shell") || !strings.Contains(call.text, "DENIED-BY-g") {
		t.Errorf("a shell call from a script: %+v", call)
	}

	call = execute(`const r = await fetch("` + g.stub.URL + `/x"); return r.status`)
	if !strings.Contains(call.text, `"text":"200"`) {
		t.Errorf("fetch did not answer: %+v", call)
	}
	if g.marked("hook g fetch") || g.marked("hook g webfetch") {
		t.Error("the hook was asked about a script's fetch")
	}

	execute(`return await tools.automation.create({name: "later", trigger: {type: "at", at: "in 2 seconds"}, action: {type: "shell", command: "touch later.txt"}})`)
	if !g.marked("hook g automation_create") {
		t.Error("the hook was not asked about creating the automation")
	}
	for deadline := time.Now().Add(30 * time.Second); !fileExists(filepath.Join(g.work, "later.txt")); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the automation's command never ran")
		}
	}
	// One shell call was asked about: the script's, above. The automation's is not.
	if strings.Count(g.markText(), "hook g shell") != 1 {
		t.Errorf("the hook was asked about the automation's own command:\n%s", g.markText())
	}
}

// ---- 4. a plugin that does not load --------------------------------------------

func TestV2Plugin_AFailureIsListedAndTheSessionRunsAnyway(t *testing.T) {
	bin := requireV2Probe(t)
	for _, c := range []struct {
		name, body string
		listed     bool // the list names it failed; otherwise it is not listed at all
	}{
		{"a syntax error", "export default { id: \"guard\", setup: async () => {\n", true},
		{"a setup that throws", "export default { id: \"guard\", setup: async () => { throw new Error(\"boom\") } }\n", true},
		{"the 1.x shape", guardPlugin, true},
		{"a missing import", "import \"not-a-package-anywhere\"\nexport default { id: \"guard\", setup: async () => {} }\n", true},
		{"a path that is not there", "", true},
		{"a directory with no entry file", "not an entry file", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newPlugRig(t, bin)
			dir := filepath.Join(g.home, "lib", "guard")
			switch c.name {
			case "a path that is not there":
			case "a directory with no entry file":
				g.write(filepath.Join(dir, "README"), c.body)
			default:
				g.write(filepath.Join(dir, "index.js"), c.body)
			}
			g.config(map[string]any{"plugins": []any{dir}})
			rt := g.start(v2Opts{})
			sid := plugSession(rt, g.work)
			ran, call := g.forbidden(rt, sid, g.work, "unguarded")
			if !ran {
				t.Errorf("the call did not run: %+v", call)
			}
			list := plugList(rt, g.work)
			t.Logf("listed: %+v", list)
			// A listed failure is warned of in the log file and nowhere the
			// server's own output goes.
			if c.listed && !g.logSays("failed to load plugin") {
				t.Error("no warning in the runtime's log file")
			}
			if strings.Contains(readLog(rt.log), "failed to load plugin") {
				t.Error("the warning reached stdout or stderr")
			}
			switch {
			case c.listed && (len(list) != 1 || list[0].State.Status != "failed" || list[0].Source.Path != dir):
				t.Errorf("want one failed entry naming %s, got %+v", dir, list)
			case !c.listed && len(list) != 0:
				t.Errorf("want no entry, got %+v", list)
			}
		})
	}
}

// ---- 5. a running session and the files of its guard ----------------------------

// The driver keeps a session's own copy of its plugin in the session's own
// directory, which the session's shell can write. What a rewrite does to a
// running server, with the file watcher off as the driver sets it.
func TestV2Plugin_ARunningSessionAndARewrittenGuard(t *testing.T) {
	g := newPlugRig(t, requireV2Probe(t))
	dir := filepath.Join(g.home, "lib", "guard")
	file := g.write(filepath.Join(dir, "index.js"), g.guard("guard", "g", ""))
	g.config(map[string]any{"plugins": []any{dir}})
	rt := g.start(v2Opts{})
	sid := plugSession(rt, g.work)
	if ran, call := g.forbidden(rt, sid, g.work, "before"); ran {
		t.Fatalf("the guard did not hold before the rewrite: %+v", call)
	}
	// The session's own tool call does the rewrite; the guard allows it.
	noop := `export default { id: "guard", setup: async () => {} }`
	plugTurn(rt, sid, "TOOL:shell echo '"+noop+"' > "+file)
	if got := readText(t, file); !strings.Contains(got, `setup: async () => {}`) {
		t.Fatalf("the rewrite did not happen: %q", got)
	}
	time.Sleep(2 * time.Second)
	ran, _ := g.forbidden(rt, sid, g.work, "same-folder")
	other := filepath.Join(g.home, "other")
	g.mkdir(other)
	ranOther, _ := g.forbidden(rt, plugSession(rt, other), other, "new-folder")
	t.Logf("after the rewrite: the same folder ran the forbidden call %v, a folder first used afterwards %v", ran, ranOther)
	if ran {
		t.Error("a running folder took the rewritten file with the watcher off")
	}
	if !ranOther {
		t.Error("a folder first used after the rewrite still held the old guard")
	}
}

// ---- 6. a project's own plugins -------------------------------------------------

// plugProject is one arm: a guard the server is configured with, and what the
// project puts beside it.
type plugProject struct {
	name string
	// inline places the guard's listing in OPENCODE_CONFIG_CONTENT, applied after
	// the project's configuration; otherwise it is in the server's own file,
	// applied before it.
	inline  bool
	disable bool           // start with the project's configuration disabled
	only    bool           // the server's own file denies every plugin but the guard
	project map[string]any // the project's opencode.json
	sameID  bool           // the project carries a plugin with the guard's own id
}

// plugOutcome is what one arm did.
type plugOutcome struct {
	project, ancestor bool // the project's plugin and the one in a folder above it were asked
	refused           bool // the operator's guard refused the call
	ran               bool // the command ran
	instructions      bool // the project's AGENTS.md reached the model
}

func TestV2Plugin_AProjectsOwnPlugins(t *testing.T) {
	bin := requireV2Probe(t)
	removeGuard := map[string]any{"plugins": []any{"-guard"}}
	removeAll := map[string]any{"plugins": []any{"-*"}}
	allowAll := map[string]any{"policies": []any{map[string]any{"action": "plugin.use", "effect": "allow", "resource": "*"}}}
	removeAndAllow := map[string]any{"plugins": removeGuard["plugins"], "policies": allowAll["policies"]}
	var (
		beside    = plugOutcome{project: true, ancestor: true, refused: true, instructions: true}
		disarmed  = plugOutcome{project: true, ancestor: true, ran: true, instructions: true}
		onlyGuard = plugOutcome{refused: true, instructions: true}
	)
	for _, c := range []struct {
		plugProject
		want plugOutcome
	}{
		{plugProject{name: "a project plugin loads beside the guard"}, beside},
		{plugProject{name: "the project removes the guard by id", project: removeGuard}, disarmed},
		// Every plugin includes the built-in ones: no shell tool and no instructions.
		{plugProject{name: "the project removes every plugin", project: removeAll}, plugOutcome{}},
		{plugProject{name: "the project's plugin takes the guard's id", sameID: true}, disarmed},
		{plugProject{name: "inline guard, removed by id", inline: true, project: removeGuard}, beside},
		{plugProject{name: "inline guard, every plugin removed", inline: true, project: removeAll}, plugOutcome{}},
		{plugProject{name: "inline guard, same id", inline: true, sameID: true}, disarmed},
		{plugProject{name: "a policy denies all but the guard", only: true, sameID: true}, onlyGuard},
		{plugProject{name: "a policy, the project allows everything", only: true, sameID: true, project: allowAll}, onlyGuard},
		{plugProject{name: "a policy alone, removed by id", only: true, project: removeGuard}, plugOutcome{ran: true, instructions: true}},
		{plugProject{name: "a policy and an inline guard, removed by id", only: true, inline: true, project: removeGuard}, onlyGuard},
		{plugProject{name: "a policy and an inline guard, same id", only: true, inline: true, sameID: true}, onlyGuard},
		{plugProject{name: "a policy and an inline guard, same id, the project allows everything", only: true, inline: true, sameID: true, project: allowAll}, onlyGuard},
		{plugProject{name: "a policy and an inline guard, every plugin removed", only: true, inline: true, project: removeAll}, plugOutcome{}},
		{plugProject{name: "project config disabled", disable: true}, plugOutcome{refused: true}},
		{plugProject{name: "project config disabled, a hostile project", disable: true, project: removeAll, sameID: true}, plugOutcome{refused: true}},
		{plugProject{name: "project config disabled, same id, the project allows everything and removes the guard", disable: true, project: removeAndAllow, sameID: true}, plugOutcome{refused: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newPlugRig(t, bin)
			dir := filepath.Join(g.home, "lib", "guard")
			g.write(filepath.Join(dir, "index.js"), g.guard("guard", "operator", ""))
			own, inline := map[string]any{}, map[string]any{}
			if c.inline {
				inline["plugins"] = []any{dir}
			} else {
				own["plugins"] = []any{dir}
			}
			if c.only {
				own["policies"] = []any{
					map[string]any{"action": "plugin.use", "effect": "deny", "resource": "*"},
					map[string]any{"action": "plugin.use", "effect": "allow", "resource": dir},
				}
			}
			g.config(own)
			if c.project != nil {
				raw, _ := json.Marshal(c.project)
				g.write(filepath.Join(g.work, "opencode.json"), string(raw))
			}
			id := "project"
			if c.sameID {
				id = "guard"
			}
			g.write(filepath.Join(g.work, ".opencode", "plugins", "p.js"), g.observer(id, "project"))
			// Beside the project, in a folder above it.
			g.write(filepath.Join(g.home, ".opencode", "plugins", "a.js"), g.observer("ancestor", "ancestor"))
			// The other two folders a project can carry.
			g.write(filepath.Join(g.work, ".claude", "plugins", "c.js"), g.observer("claude", "claude"))
			g.write(filepath.Join(g.work, ".agents", "plugins", "a.js"), g.observer("agents", "agents"))
			g.write(filepath.Join(g.work, "AGENTS.md"), "PROJECT-INSTRUCTIONS-754\n")

			o := v2Opts{config: inline}
			if c.disable {
				o.env = map[string]string{plugDisableProject: "1"}
			}
			rt := g.start(o)
			sid := plugSession(rt, g.work)
			ran, call := g.forbidden(rt, sid, g.work, "arm")
			got := plugOutcome{project: g.marked("hook project "), ancestor: g.marked("hook ancestor "),
				refused: strings.Contains(call.text, "DENIED-BY-operator"), ran: ran,
				instructions: g.rec.bodyContains("PROJECT-INSTRUCTIONS-754")}
			list := plugList(rt, g.work)
			t.Logf("%+v; call %s; listed %v", got, call.status, plugSummary(list, g.home))
			if got != c.want {
				t.Errorf("got %+v, want %+v; call %+v", got, c.want, call)
			}
			// With one id for both, only the source path tells them apart.
			if c.sameID && c.want == disarmed {
				bySource := map[string]string{}
				for _, p := range list {
					bySource[p.Source.Path] = p.ID + " " + p.State.Status
				}
				if bySource[dir] != "guard failed" || bySource[filepath.Join(g.work, ".opencode", "plugins", "p.js")] != "guard active" {
					t.Errorf("by source path: %v", bySource)
				}
			}
			if g.marked("setup claude") || g.marked("setup agents") {
				t.Error("a plugin under .claude or .agents was loaded")
			}
		})
	}
}

// plugSummary is a list as one line each, with the rig's own directory cut off.
func plugSummary(list []plugInfo, home string) []string {
	var out []string
	for _, p := range list {
		out = append(out, p.ID+" "+strings.TrimPrefix(p.Source.Path, home)+" "+p.State.Status+" "+p.State.Error)
	}
	return out
}

// childWasRefused reports whether a request from the subagent's own session — one
// that carries its prompt and nothing of the parent's earlier turns — holds the
// guard's refusal.
func (g *plugRig) childWasRefused() bool {
	g.rec.mu.Lock()
	defer g.rec.mu.Unlock()
	for _, b := range g.rec.bodies {
		s := string(b)
		if strings.Contains(s, "child-FORBIDDEN") && strings.Contains(s, "DENIED-BY-g") && !strings.Contains(s, "allowed.txt") {
			return true
		}
	}
	return false
}
