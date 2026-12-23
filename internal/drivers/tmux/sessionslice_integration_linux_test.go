//go:build linux

package tmux

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/sessionslice/slicetest"
)

// muster #706, against a real multiplexer and this host's own user systemd
// manager (FLEET_TMUX_INTEGRATION=1 and FLEET_SLICE_INTEGRATION=1). The server is
// the rig's own, under its own name and socket directory.
func TestRealSlice_TheServerTheFirstCreateStartsAndWhatItsPanesStartAreInTheSlice(t *testing.T) {
	name := slicetest.Real(t)
	r := newServerRig(t)
	// The rig's wrapper starts the multiplexer in a bare environment; the
	// server needs the bus to give its panes scopes of their own, as it has in
	// the service's environment.
	raw, err := os.ReadFile(r.wrapper)
	if err != nil {
		t.Fatal(err)
	}
	with := strings.Replace(string(raw), "exec env -i ", "exec env -i XDG_RUNTIME_DIR="+os.Getenv("XDG_RUNTIME_DIR")+" ", 1)
	if err := os.WriteFile(r.wrapper, []byte(with), 0o755); err != nil {
		t.Fatal(err)
	}

	out := t.TempDir()
	// The pane's own process, then a busy process it starts later, as a build is.
	script := "cat /proc/self/cgroup > " + out + "/pane; " +
		"sh -c 'while :; do :; done' & p=$!; sleep 0.3; cat /proc/$p/cgroup > " + out + "/busy; kill $p; " +
		"printf '%s' \"$1\" > " + out + "/arg; touch " + out + "/done; exec sleep 600"
	const literal = "a$$b${HOME}c%h"
	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithLoginShell("/bin/sh"),
		WithSessionSlice(sessionslice.New(name, sessionslice.WithLogf(t.Logf))),
		WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sh", "-c", script, "sh", literal} }))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := d.Create(ctx, testCaller, "k1", fleet.SessionSpec{Name: "placed", Cwd: fleet.AbsolutePath(out)}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !waitForFile(out+"/done", 15*time.Second) {
		t.Fatal("the session's process never finished its readings")
	}
	pid, err := r.mux("-L", r.name, "display-message", "-p", "#{pid}")
	if err != nil {
		t.Fatalf("%v: %s", err, pid)
	}
	pid = strings.TrimSpace(pid)
	if _, err := strconv.Atoi(pid); err != nil {
		t.Fatalf("server pid = %q", pid)
	}
	read := func(f string) string {
		b, err := os.ReadFile(out + "/" + f)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	in := "/" + name + "/"
	for what, group := range map[string]string{
		"the server":            slicetest.GroupOf(t, pid),
		"a pane":                slicetest.Group(read("pane")),
		"a pane's busy process": slicetest.Group(read("busy")),
	} {
		t.Logf("%s: %s", what, group)
		if !strings.Contains(group, in) {
			t.Errorf("%s is not in the slice", what)
		}
	}
	if got := read("arg"); got != literal {
		t.Errorf("the session's argument arrived as %q, want %q", got, literal)
	}
}
