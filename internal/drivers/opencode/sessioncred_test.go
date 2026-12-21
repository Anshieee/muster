package opencode

import (
	"context"
	"errors"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// muster #637: a caller may never name the session-credential variable, whether
// or not per-session credentials are switched on. Naming it would let a create
// choose the file the session reads as its own credential, which is worse than
// the credential not existing — so the driver refuses at the door, like every
// other reserved name, before any side effect.
func TestCreate_RefusesTheReservedCredentialVariable(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)

	_, err := d.Create(context.Background(), fleet.RequestFrom(fleet.Caller{}), "key",
		fleet.SessionSpec{Cwd: "/work/x", Env: map[string]string{sessioncred.EnvName: "/some/chosen/path"}})
	if err == nil {
		t.Fatalf("Create naming %s succeeded, want a refusal", sessioncred.EnvName)
	}
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("error = %v (%T), want *fleet.Error", err, err)
	}
	if fe.Kind != fleet.ErrorInvalid {
		t.Errorf("kind = %q, want invalid", fe.Kind)
	}
	if !strings.Contains(fe.Message, sessioncred.EnvName) {
		t.Errorf("message %q must name the reserved variable", fe.Message)
	}
}
