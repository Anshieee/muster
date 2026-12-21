package kit

// Posture is one named posture the suite asks the service to lower against
// every runtime. Name is the harness's own label (for the report); Body is the
// `posture` object sent to `POST /v1/posture/dry-run`.
type Posture struct {
	Name string
	Body map[string]any
}

// Postures is what P6 dry-runs today. #642 only needs the one posture whose
// behaviour it exercises (`attendance: unattended`); #643 adds the confined
// and open variants when it adds the cells that use them, so this slice is the
// single place that set is named.
var Postures = []Posture{
	{Name: "unattended", Body: map[string]any{"attendance": "unattended"}},
}
