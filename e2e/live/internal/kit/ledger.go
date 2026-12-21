package kit

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// dateLayout is the only date form the ledger accepts: an absolute calendar
// day, so an entry means the same thing on every machine's clock.
const dateLayout = "2006-01-02"

// LedgerXFail and LedgerQuarantine are the two kinds of ledger rule.
const (
	LedgerXFail      = "xfail"
	LedgerQuarantine = "quarantine"
)

// LedgerEntry is one rule in `e2e/live/ledger.json`. A case key has exactly
// five segments (`<case>/<target>/<runtime>/<mode>/<entry>`) and `*` stands
// for any one of them. The first entry in file order that matches a case wins.
type LedgerEntry struct {
	Case   string `json:"case"`
	Kind   string `json:"kind"`
	Issue  int    `json:"issue,omitempty"`  // required for xfail
	Owner  string `json:"owner,omitempty"`  // required for quarantine
	Since  string `json:"since,omitempty"`  // required for quarantine, YYYY-MM-DD
	Until  string `json:"until,omitempty"`  // required for quarantine, YYYY-MM-DD
	Reason string `json:"reason,omitempty"` // required for quarantine
}

// Ledger is a parsed, validated list of rules.
type Ledger struct {
	entries []LedgerEntry
}

// LoadLedger parses and validates ledger JSON. A malformed rule is an error,
// not a silently ignored line: a typo in a case key must fail the run, not
// quietly stop excusing a known failure.
func LoadLedger(data []byte) (*Ledger, error) {
	var entries []LedgerEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	for i := range entries {
		if err := entries[i].validate(); err != nil {
			return nil, fmt.Errorf("ledger entry %d: %w", i, err)
		}
	}
	return &Ledger{entries: entries}, nil
}

// LoadLedgerFile reads and validates the ledger at path.
func LoadLedgerFile(path string) (*Ledger, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return LoadLedger(data)
}

// Entries returns a copy of the rules, for the report.
func (l *Ledger) Entries() []LedgerEntry {
	if l == nil {
		return nil
	}
	out := make([]LedgerEntry, len(l.entries))
	copy(out, l.entries)
	return out
}

func (e LedgerEntry) validate() error {
	segs := strings.Split(e.Case, "/")
	if len(segs) != 5 {
		return fmt.Errorf("case %q must have exactly 5 segments, has %d", e.Case, len(segs))
	}
	for _, s := range segs {
		if s == "" {
			return fmt.Errorf("case %q has an empty segment", e.Case)
		}
	}
	switch e.Kind {
	case LedgerXFail:
		if e.Issue <= 0 {
			return fmt.Errorf("case %q: xfail needs a positive issue number", e.Case)
		}
	case LedgerQuarantine:
		if e.Owner == "" {
			return fmt.Errorf("case %q: quarantine needs an owner", e.Case)
		}
		if e.Reason == "" {
			return fmt.Errorf("case %q: quarantine needs a reason", e.Case)
		}
		since, err := parseDate(e.Since)
		if err != nil {
			return fmt.Errorf("case %q: since %q: %w", e.Case, e.Since, err)
		}
		until, err := parseDate(e.Until)
		if err != nil {
			return fmt.Errorf("case %q: until %q: %w", e.Case, e.Until, err)
		}
		if until.Before(since) {
			return fmt.Errorf("case %q: until %s is before since %s", e.Case, e.Until, e.Since)
		}
	default:
		return fmt.Errorf("case %q: unknown kind %q", e.Case, e.Kind)
	}
	return nil
}

// Match returns the first rule that matches caseKey, or nil. A case key that
// is not five segments never matches; the caller built it wrong.
func (l *Ledger) Match(caseKey string) *LedgerEntry {
	if l == nil {
		return nil
	}
	segs := strings.Split(caseKey, "/")
	if len(segs) != 5 {
		return nil
	}
	for i := range l.entries {
		if matchPattern(l.entries[i].Case, segs) {
			return &l.entries[i]
		}
	}
	return nil
}

func matchPattern(pattern string, segs []string) bool {
	ps := strings.Split(pattern, "/")
	if len(ps) != len(segs) {
		return false
	}
	for i := range ps {
		if ps[i] != "*" && ps[i] != segs[i] {
			return false
		}
	}
	return true
}

// Classify turns a case's raw pass/fail and its ledger match into the reported
// verdict. A nil entry means no rule: passed decides pass or fail. An expired
// quarantine is an ordinary fail, with the reason recorded, so a rule can
// never excuse a case forever by accident.
func Classify(passed bool, e *LedgerEntry, now time.Time) Verdict {
	if e == nil {
		if passed {
			return Verdict{Kind: KindPass}
		}
		return Verdict{Kind: KindFail}
	}
	switch e.Kind {
	case LedgerXFail:
		if passed {
			return Verdict{Kind: KindXPass, Issue: e.Issue}
		}
		return Verdict{Kind: KindXFail, Issue: e.Issue}
	case LedgerQuarantine:
		if untilExpired(e.Until, now) {
			return Verdict{Kind: KindFail, Reason: "quarantine expired " + e.Until}
		}
		if passed {
			return Verdict{Kind: KindPass}
		}
		return Verdict{Kind: KindQuarantined}
	}
	// A loaded ledger never reaches here; be conservative for a hand-built one.
	if passed {
		return Verdict{Kind: KindPass}
	}
	return Verdict{Kind: KindFail}
}

func parseDate(s string) (time.Time, error) {
	t, err := time.ParseInLocation(dateLayout, s, time.UTC)
	if err != nil {
		return time.Time{}, fmt.Errorf("not a YYYY-MM-DD date")
	}
	return t, nil
}

// untilExpired reports whether now is past the inclusive last day of a
// quarantine. An unparseable date counts as expired, so a broken rule fails
// the case rather than hiding it.
func untilExpired(until string, now time.Time) bool {
	t, err := parseDate(until)
	if err != nil {
		return true
	}
	n := now.UTC()
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	return today.After(t)
}
