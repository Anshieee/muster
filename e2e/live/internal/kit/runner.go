package kit

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// CaseFunc is one attempt of a case. attempt is 1-based. Returning nil is a
// pass, a Skip means the case did not apply here, and any other error is a
// failure the runner may retry.
type CaseFunc func(ctx context.Context, attempt int) error

// CaseResult is what the runner hands the report.
type CaseResult struct {
	CaseID   string
	Cell     Cell
	Verdict  Verdict
	Attempts int
	Flaky    bool
	// Reasons holds each attempt's error message, in order, so a flaky pass
	// still shows what went wrong the first time.
	Reasons []string
	// SkipReason is set when the case skipped, always non-empty.
	SkipReason string
	// StartedAt and Ms bracket the case for the report.
	StartedAt time.Time
	Ms        int64
}

// Runner runs cases with retries and applies the ledger. It is deliberately
// small: the retry policy and the ledger classification are the whole of it,
// and both are unit-tested.
type Runner struct {
	Ledger *Ledger
	// MaxAttempts defaults to 3 (at most 2 retries).
	MaxAttempts int
	// Now defaults to time.Now; injectable for deterministic expiry tests.
	Now func() time.Time
	// Sleep between attempts; defaults to a short pause, injectable for tests.
	Sleep func(context.Context, time.Duration)
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) sleep(ctx context.Context, d time.Duration) {
	if r.Sleep != nil {
		r.Sleep(ctx, d)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// Run executes a case and returns its result. A Skip is returned at once, with
// no retry: retrying a condition that is not about the code would only waste a
// model call. A pass after the first attempt is marked flaky.
func (r *Runner) Run(ctx context.Context, caseID string, cell Cell, fn CaseFunc) CaseResult {
	attempts := r.MaxAttempts
	if attempts <= 0 {
		attempts = 3
	}
	res := CaseResult{CaseID: caseID, Cell: cell, StartedAt: r.now()}

	passed := false
	last := 0
	for attempt := 1; attempt <= attempts; attempt++ {
		last = attempt
		err := fn(ctx, attempt)
		if err == nil {
			passed = true
			break
		}
		if sk, ok := Skipped(err); ok {
			res.Attempts = attempt
			res.SkipReason = skipReason(sk)
			res.Verdict = Verdict{Kind: KindSkip, Reason: res.SkipReason}
			res.Ms = r.now().Sub(res.StartedAt).Milliseconds()
			return res
		}
		res.Reasons = append(res.Reasons, err.Error())
		if ctx.Err() != nil {
			break
		}
		if attempt < attempts {
			r.sleep(ctx, 2*time.Second)
		}
	}
	res.Attempts = last
	res.Flaky = passed && last > 1
	entry := r.Ledger.Match(cell.CaseKey(caseID))
	res.Verdict = Classify(passed, entry, r.now())
	if !passed {
		res.Verdict.Reason = lastReason(res.Reasons)
	}
	res.Ms = r.now().Sub(res.StartedAt).Milliseconds()
	return res
}

// skipReason refuses an empty skip reason, naming the oversight instead of
// letting a blank line through to the report.
func skipReason(s Skip) string {
	if strings.TrimSpace(s.Reason) == "" {
		return "skip without a reason"
	}
	return s.Reason
}

func lastReason(reasons []string) string {
	if len(reasons) == 0 {
		return ""
	}
	return reasons[len(reasons)-1]
}

// RunAll runs the given cases sequentially, returning their results in order.
// It is a convenience for the live suite; the ordering it preserves is what
// makes a run reproducible.
func (r *Runner) RunAll(ctx context.Context, cases []Case) []CaseResult {
	out := make([]CaseResult, 0, len(cases))
	for _, c := range cases {
		if ctx.Err() != nil {
			out = append(out, CaseResult{
				CaseID: c.ID, Cell: c.Cell, Attempts: 0,
				Verdict: Verdict{Kind: KindFail, Reason: "not run: run deadline reached"},
			})
			continue
		}
		out = append(out, r.Run(ctx, c.ID, c.Cell, c.Fn))
	}
	return out
}

// Case pairs an id, a cell and a body.
type Case struct {
	ID   string
	Cell Cell
	Fn   CaseFunc
}

// Failed reports whether a result should make the run exit non-zero: a real
// failure, or an unexpectedly passing xfail (a stale ledger entry).
func Failed(rs []CaseResult) bool {
	for _, r := range rs {
		switch r.Verdict.Kind {
		case KindFail, KindXPass:
			return true
		}
	}
	return false
}

// Summary counts results by kind.
func Summary(rs []CaseResult) map[Kind]int {
	m := map[Kind]int{}
	for _, r := range rs {
		m[r.Verdict.Kind]++
	}
	return m
}

// FormatCounts renders a count map in a fixed kind order, for a one-line
// summary.
func FormatCounts(rs []CaseResult) string {
	order := []Kind{KindPass, KindFail, KindSkip, KindXFail, KindXPass, KindQuarantined}
	counts := Summary(rs)
	parts := make([]string, 0, len(order))
	for _, k := range order {
		parts = append(parts, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	return strings.Join(parts, " ")
}
