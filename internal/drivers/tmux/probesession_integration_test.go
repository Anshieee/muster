//go:build !windows

package tmux

import (
	"context"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// ProbeSession against a real multiplexer (muster #728): the target it names and
// the filter it passes are the multiplexer's own syntax, which a fake cannot
// vouch for. A session on the default server, from before the move (#545), is
// found by the same query once a listing has named it.
func TestProbeSessionLiveLinux(t *testing.T) {
	r := newServerRig(t)
	if o, err := r.mux("new-session", "-d", "-s", "legacy", "exec cat"); err != nil {
		t.Skipf("could not start the default server: %v %s", err, o)
	}
	for _, args := range [][]string{
		{"new-session", "-d", "-s", "work", "exec cat"},
		{"new-session", "-d", "-s", "chat💬", "exec cat"},
		{"set-option", "-g", "remain-on-exit", "on"},
		{"new-session", "-d", "-s", "ended", "exit 0"},
		// A second window and pane: the answer is still one row.
		{"new-window", "-t", "=work:", "exec cat"},
		{"split-window", "-t", "=work:", "exec cat"},
	} {
		if o, err := r.mux(append([]string{"-L", r.name}, args...)...); err != nil {
			t.Fatalf("%v: %v %s", args, err, o)
		}
	}
	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	rows, err := d.enumerateRows(ctx, "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	listed := map[string]paneRow{}
	for _, row := range rows {
		listed[row.session] = row
	}

	probe := func(id string) bool {
		return d.ProbeSession(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: id})
	}
	for _, id := range []string{"work", "chat💬", "ended", "legacy"} {
		if !probe(id) {
			t.Errorf("ProbeSession(%q) = false for a session a listing carries", id)
		}
		// What the full listing reads, exactly: Close compares the two. An
		// exited pane has no directory in either.
		if got, row := d.observed[id], listed[id]; !got.created.Equal(row.created) || got.cwd != row.cwd {
			t.Errorf("sighting of %q = %v %q, the listing says %v %q", id, got.created, got.cwd, row.created, row.cwd)
		}
	}
	for _, id := range []string{"wor", "nobody", "leg", "$0", "%0"} {
		if probe(id) {
			t.Errorf("ProbeSession(%q) = true for an id no session has", id)
		}
	}

	// The same answers over the persistent control clients, which is how the
	// service sends this read by default (#525).
	d = New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithCommandChannel())
	if _, err := d.enumerateRows(ctx, ""); err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, id := range []string{"work", "chat💬", "ended", "legacy"} {
		if !probe(id) {
			t.Errorf("over the control client: ProbeSession(%q) = false", id)
		}
	}
	for _, id := range []string{"wor", "nobody"} {
		if probe(id) {
			t.Errorf("over the control client: ProbeSession(%q) = true", id)
		}
	}
}
