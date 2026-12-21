package opencode

import (
	"context"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// afterStart is the hook a start calls once the server is tracked (muster #669).
// On the runtime supported today it is the subscription catch-up and nothing
// else: a subscription's moved token is written; any other kind is left alone.
func TestAfterStart_CatchesUpASubscriptionAndNothingElse(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	for _, tc := range []struct {
		kind      fleet.CredentialKind
		wantMoved bool
	}{
		{fleet.CredentialSubscription, true},
		{"", false},
	} {
		g := newFakeGrants("ACCESS-ONE")
		d, _ := newIsolatedDriver(t, WithGrant(g), WithProviders([]string{"openai"}))
		sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
		dir := sessionDir(t, d, sess.ID)

		g.mu.Lock()
		g.acc.Token = "ACCESS-MISSED"
		g.mu.Unlock()
		d.afterStart(context.Background(), nil, tc.kind, dir)

		e, _ := authOf(t, dir)
		if moved := e.Access == "ACCESS-MISSED"; moved != tc.wantMoved {
			t.Errorf("kind %q: session holds %q, token moved = %v, want %v", tc.kind, e.Access, moved, tc.wantMoved)
		}
	}
}
