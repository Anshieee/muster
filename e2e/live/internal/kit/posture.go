package kit

// The names the suite uses for the postures it lowers. They are constants so a
// P6 row, a ledger pattern and a cross case all spell one posture the same way
// instead of each carrying its own literal.
const (
	// PostureUnattended is a session allowed to run with nobody watching. On
	// its own it already implies a confined session (api-http.md), which is
	// why FX1's unattended session is also the confined cell's starting point.
	PostureUnattended = "unattended"
	// PostureConfined is unattended with the network closed: the posture the
	// sandbox probes S2/S6 run under. `files` is deliberately omitted —
	// `attendance: unattended` already asks for confinement, and an empty
	// `files: {}` is not a shape the spec documents.
	PostureConfined = "confined"
	// PostureOpen is unattended with the network open: the control posture,
	// so a closed network's effect can be told from the sandbox's.
	PostureOpen = "open"
)

// Posture is one named posture the suite asks the service to lower against
// every runtime. Name is the harness's own label (for the report); Body is the
// `posture` object sent to `POST /v1/posture/dry-run` and, when a case lowers
// it, the create body's `posture` field.
type Posture struct {
	Name string
	Body map[string]any
}

// Postures is what P6 dry-runs. #642 only needed the one posture whose
// behaviour it exercises (`attendance: unattended`); the cross pass (#645) adds
// the confined and open variants it uses, so this slice stays the single place
// that set is named.
var Postures = []Posture{
	{Name: PostureUnattended, Body: map[string]any{"attendance": "unattended"}},
	{Name: PostureConfined, Body: map[string]any{"attendance": "unattended", "network": "closed"}},
	{Name: PostureOpen, Body: map[string]any{"attendance": "unattended", "network": "open"}},
}

// PostureByName returns the named posture's body, for a case that wants one by
// name rather than by position.
func PostureByName(name string) (map[string]any, bool) {
	for _, p := range Postures {
		if p.Name == name {
			return p.Body, true
		}
	}
	return nil, false
}
