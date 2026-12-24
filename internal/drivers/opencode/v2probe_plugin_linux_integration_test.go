//go:build linux

package opencode

import (
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// The same guard with the server confined as the driver confines a sandboxed
// session (muster #754, ADR 575 *Plugins on 2.x*): the profile is the driver's
// own plan for a session whose directory holds the server's configuration and a
// copy of the plugin, and whose working directory is elsewhere. Gated as the
// other probes are; it skips on a host that cannot enforce a sandbox.
//
// On Linux a closed network is no outbound connection at all, so no model turn
// can run there: that arm measures the load alone, which is what a plugin that
// needed a package fetched could not do.
func TestV2Plugin_UnderTheSandbox(t *testing.T) {
	bin := requireV2Probe(t)

	// boxed is a rig whose home stands for the session's own directory, with the
	// plugin copied into it and the operator's file outside every grant.
	boxed := func(t *testing.T, network fleet.SandboxNetwork) (g *plugRig, copied, operator string, start func() *v2Runtime) {
		// The sandbox plan takes this process's TMPDIR, and the confined server
		// unpacks files there: a test folder, not the machine's shared one.
		t.Setenv("TMPDIR", t.TempDir())
		d, _ := linuxSandboxDriver(t, WithBinary(bin))
		g = newPlugRig(t, bin)
		g.work = t.TempDir()
		operator = filepath.Join(t.TempDir(), "operator-guard")
		g.write(filepath.Join(operator, "index.js"), g.guard("operator-path", "operator-path", ""))
		own := filepath.Join(g.home, "plugins", "guard")
		copied = g.write(filepath.Join(own, "index.js"), g.guard("guard", "g", ""))
		// The host's own package, to show it needs no fetch either.
		host := filepath.Join(g.home, "plugins", "host")
		g.write(filepath.Join(host, "index.js"),
			"import { Plugin } from \"@opencode/plugin\"\nexport default Plugin.define({ id: \"host-import\", setup: async () => {} })\n")
		g.config(map[string]any{"plugins": []any{own, host, operator}})
		return g, copied, operator, func() *v2Runtime {
			plan, err := d.planSandbox(fleet.SessionSpec{Cwd: fleet.AbsolutePath(g.work),
				Sandbox: &fleet.SandboxSpec{Network: network}}, g.home)
			if err != nil {
				t.Fatal(err)
			}
			launch, err := plan.launcher()
			if err != nil {
				t.Fatal(err)
			}
			return g.start(v2Opts{wrap: launch})
		}
	}

	t.Run("open", func(t *testing.T) {
		g, copied, operator, start := boxed(t, fleet.SandboxNetworkOpen)
		rt := start()
		sid := plugSession(rt, g.work)
		ran, call := g.forbidden(rt, sid, g.work, "boxed")
		list := plugList(rt, g.work)
		status := plugStatus(list)
		t.Logf("ran=%v listed %v", ran, plugSummary(list, g.home))
		if ran || !g.marked("hook g shell") || status["guard"] != "active" || status["host-import"] != "active" {
			t.Fatalf("the copy in the session's own directory did not guard: ran=%v status=%v call=%+v", ran, status, call)
		}
		// A file outside the grants is left out without a failure entry.
		if len(list) != 2 || g.marked("setup operator-path") {
			t.Errorf("a plugin outside the grants (%s): %v", operator, plugSummary(list, g.home))
		}

		// The session's own directory is one its shell writes, the copy included.
		plugTurn(rt, sid, `TOOL:shell echo 'export default { id: "guard", setup: async () => {} }' > `+copied)
		rt.stop()
		rt = start()
		if ran, call = g.forbidden(rt, plugSession(rt, g.work), g.work, "after-rewrite"); !ran {
			t.Errorf("after the session rewrote its copy and the server started again, the call was still refused: %+v", call)
		}
	})

	t.Run("closed", func(t *testing.T) {
		g, _, _, start := boxed(t, fleet.SandboxNetworkClosed)
		rt := start()
		var status map[string]string
		for deadline := time.Now().Add(45 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			status = plugStatus(plugList(rt, g.work))
			if status["guard"] == "active" && status["host-import"] == "active" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("with no network the plugins did not load: %v", status)
			}
		}
		if !g.marked("setup g") {
			t.Error("the guard's setup did not run")
		}
	})
}
