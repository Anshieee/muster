package tmux

import (
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

func TestEnvironmentNeedsMarker(t *testing.T) {
	spec := fleet.SessionSpec{Marker: "+", Agent: "builder"}
	for name, c := range map[string]struct {
		scope sessionenv.Scope
		want  bool
	}{
		"scoped to the marker":          {sessionenv.Scope{Markers: []string{"+"}}, true},
		"scoped to another marker":      {sessionenv.Scope{Markers: []string{"~"}}, false},
		"for every session":             {sessionenv.Scope{}, false},
		"the agent selects it already":  {sessionenv.Scope{Agents: []string{"builder"}, Markers: []string{"+"}}, false},
		"the marker on another runtime": {sessionenv.Scope{Runtimes: []string{"elsewhere"}, Markers: []string{"+"}}, false},
	} {
		d := &Driver{runtime: "tmux", sessionEnv: []SessionEnvEntry{{Name: "X", AppliesTo: c.scope}}}
		if got := d.EnvironmentNeedsMarker(spec); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
