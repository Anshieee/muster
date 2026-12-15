package service

import (
	"net/http"
	"testing"
)

// muster #577: statusLinePlanLimits is a tri-state on the create: absent follows the
// machine, true and false are the caller's own say, and the service passes all three
// to the driver unchanged.
func TestCreate_PassesStatusLinePlanLimitsToTheDriverAsATriState(t *testing.T) {
	conf, _, srv := postureServer(t, nil)
	for i, c := range []struct {
		body string
		want string
	}{
		{`{"runtime":"confined","cwd":"/w"}`, "nil"},
		{`{"runtime":"confined","cwd":"/w","statusLinePlanLimits":true}`, "true"},
		{`{"runtime":"confined","cwd":"/w","statusLinePlanLimits":false}`, "false"},
	} {
		code, _, raw := carryCreate(t, srv, testToken, "sl-"+string(rune('a'+i)), c.body)
		if code != http.StatusCreated {
			t.Fatalf("%s: status = %d: %s", c.body, code, raw)
		}
		got := "nil"
		if v := conf.last().StatusLinePlanLimits; v != nil {
			got = map[bool]string{true: "true", false: "false"}[*v]
		}
		if got != c.want {
			t.Errorf("%s: the driver saw %s, want %s", c.body, got, c.want)
		}
	}
}
