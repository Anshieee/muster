//go:build unix

package opencode

import (
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #639 across a restart that takes a running runtime over, or finds a
// session parked.

// A 1.x runtime that was still being asked when the service stopped had that
// request cut off, so it is not taken over: a new one is started.
func TestMessagingTool_ARuntimeStillBeingAskedIsNotTakenOver(t *testing.T) {
	skipOnWindows(t, "adoption is not offered on this platform")
	if !adoptSupported {
		t.Skip("adoption is not supported on this platform")
	}
	_, creds := credentialStoreForTest(t)
	state := t.TempDir()
	opts := []Option{WithSessionCredentials(creds), WithMessagingTool(messagingTestURL), shortMessagingWait()}
	d1, _ := adoptDriver(t, state, opts...)
	cwd := t.TempDir()
	release := holdTheTool(t, cwd)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
	before := inside(t, d1, sess.ID)
	leakGuard(t, before.Pid)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	// The runtime was left running and still holds the request: stopping the
	// service ends the question all the same.
	ended := make(chan struct{})
	go func() { d1.asks.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the question about the tool is still open after Shutdown")
	}

	release() // the next runtime answers at once
	d2, log := adoptDriver(t, state, opts...)
	t.Cleanup(func() { _ = d2.Shutdown() })
	if after := inside(t, d2, sess.ID); after.Pid == before.Pid {
		t.Fatal("the runtime whose question was cut off was taken over")
	}
	if !log.has("still connecting its tool servers") {
		t.Errorf("log %v does not say why", log.lines)
	}
	if got := toolStateOf(t, d2, sess.ID); got == nil || !got.Available {
		t.Errorf("messagingTool of the new runtime = %+v, want available", got)
	}
}

// What a taken-over and a parked session say of the tool is what their runtime
// was started with — and only while the credential it read still exists.
func TestMessagingTool_ATakenOverOrParkedSessionSaysWhatItHas(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	_, creds := credentialStoreForTest(t)
	opts := []Option{WithSessionCredentials(creds), WithMessagingTool(messagingTestURL)}

	t.Run("parked", func(t *testing.T) {
		d, clock, _, _ := newParkDriver(t, opts...)
		sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
		parkSession(t, d, clock, sess.ID)
		if got := parkState(t, d, sess.SessionRef).MessagingTool; got == nil || !got.Available {
			t.Errorf("parked: State says %+v, want available", got)
		}
		if got := toolStateOf(t, d, sess.ID); got == nil || !got.Available {
			t.Errorf("parked: a listing says %+v, want available", got)
		}
	})

	t.Run("taken over", func(t *testing.T) {
		if !adoptSupported {
			t.Skip("adoption is not supported on this platform")
		}
		state := t.TempDir()
		d1, _ := adoptDriver(t, state, opts...)
		sess := mustCreate(t, d1, "k1", fleet.SessionSpec{})
		before := inside(t, d1, sess.ID)
		leakGuard(t, before.Pid)
		if err := d1.Shutdown(); err != nil {
			t.Fatal(err)
		}
		d2, _ := adoptDriver(t, state, opts...)
		if got := toolStateOf(t, d2, sess.ID); got == nil || !got.Available {
			t.Errorf("taken over: %+v, want available", got)
		}
		if after := inside(t, d2, sess.ID); after.Pid != before.Pid {
			t.Fatalf("pid %d after the restart, %d before: not taken over", after.Pid, before.Pid)
		}
		if err := d2.Shutdown(); err != nil {
			t.Fatal(err)
		}

		// The setting went off for a start in between, which ends every
		// credential: the store here is one that never held this session's.
		_, purged := credentialStoreForTest(t)
		d3, _ := adoptDriver(t, state, WithSessionCredentials(purged), WithMessagingTool(messagingTestURL))
		t.Cleanup(func() { _ = d3.Shutdown() })
		want := fleet.MessagingTool{Reason: messagingNoCredential}
		if got := toolStateOf(t, d3, sess.ID); got == nil || *got != want {
			t.Errorf("taken over after the credential ended: %+v, want %+v", got, want)
		}
	})
}
