//go:build unix

package opencode

import (
	"strings"
	"syscall"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #626: a runtime ended by a signal from outside the driver produces exactly one
// session.closed — naming the session, how the process died (the signal) and when — so a
// client can tell an external kill from any other end. The driver can name the signal
// and the time; it cannot read who sent it (nothing on the platform reports the sender
// of a signal to the child's waiter), and it does not guess.

func TestExit_AnExternalSignalIsOneEventNamingTheSessionAndItsTime(t *testing.T) {
	d, _ := newIsolatedDriver(t)
	s := subscribeIso(t, d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	if ev := next(t, s); ev.Kind != fleet.EventSessionCreated {
		t.Fatalf("first event = %s, want session.created", ev.Kind)
	}

	known, _ := d.wasSeen(sess.ID)
	if err := syscall.Kill(known.srv.proc.cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	ev := next(t, s)
	p := statePayload(t, ev)
	if ev.Kind != fleet.EventSessionClosed || p.Ref.ID != sess.ID || p.State.Status != fleet.StatusDead {
		t.Fatalf("event = %s %+v; want session.closed dead for %s", ev.Kind, p, sess.ID)
	}
	if p.State.Since == nil {
		t.Error("the dead state carries no time: a client cannot tell how long the session has been gone")
	}
	if !strings.Contains(p.State.Evidence, "signal: terminated") {
		t.Errorf("evidence = %q; want the signal that ended the process", p.State.Evidence)
	}
	silent(t, s, "an external signal is one event")
}
