package kit

import (
	"errors"
	"fmt"
)

// Kind is how a case ended. The first four are the natural outcomes; the last
// three are what an expected-failure or quarantine ledger entry turns them
// into, so the report can say whether an accepted failure was still there.
type Kind string

const (
	// KindPass is a case that did what it promised.
	KindPass Kind = "pass"
	// KindFail is a case that did not.
	KindFail Kind = "fail"
	// KindSkip is a case that did not apply here, always with a reason.
	KindSkip Kind = "skip"
	// KindXFail is a case the ledger expects to fail, and which still fails:
	// an accepted, tracked failure, not a green run.
	KindXFail Kind = "xfail"
	// KindXPass is a case the ledger expects to fail but which passed: a
	// stale entry, reported at the top and making the run exit non-zero.
	KindXPass Kind = "xpass"
	// KindQuarantined is a case the ledger has excused until a date; it does
	// not fail the run while the excuse stands.
	KindQuarantined Kind = "quarantined"
)

// Skip is the typed error a case returns to say it did not apply here. An
// empty reason is refused: a silent skip hides a broken case, and every skip
// must carry a reason into the report.
type Skip struct {
	Reason string
}

// Error implements error. A Skip with no reason still names what is wrong.
func (s Skip) Error() string {
	if s.Reason == "" {
		return "skip: skip without a reason"
	}
	return "skip: " + s.Reason
}

// Skipf builds a Skip with a formatted reason.
func Skipf(format string, a ...any) Skip {
	return Skip{Reason: fmt.Sprintf(format, a...)}
}

// Skipped reports whether err is a Skip and returns it if so. It unwraps, so a
// wrapped Skip still counts.
func Skipped(err error) (Skip, bool) {
	var s Skip
	if errors.As(err, &s) {
		return s, true
	}
	return Skip{}, false
}

// Verdict is the reported outcome of a case after the ledger is applied.
type Verdict struct {
	Kind   Kind
	Issue  int    // the tracked issue number for an xfail/ xpass, else 0
	Reason string // set only when the ledger changed the outcome (an expiry)
}

// Label renders the kind the way a reader expects to see it, with the issue
// attached for the expected-failure kinds.
func (v Verdict) Label() string {
	if v.Issue > 0 && (v.Kind == KindXFail || v.Kind == KindXPass) {
		return fmt.Sprintf("%s #%d", v.Kind, v.Issue)
	}
	return string(v.Kind)
}
