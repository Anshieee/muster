package kit

import (
	"context"
	"errors"
	"testing"
	"time"
)

func testRunner(ledger *Ledger) *Runner {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	return &Runner{
		Ledger:      ledger,
		MaxAttempts: 3,
		Now:         func() time.Time { return now },
		Sleep:       func(context.Context, time.Duration) {},
	}
}

func cell() Cell { return NewCell("machine-a", "machine-a", "claude-code", ModeNone) }

func TestRunnerPassFirstAttempt(t *testing.T) {
	r := testRunner(nil)
	res := r.Run(context.Background(), "L1", cell(), func(context.Context, int) error { return nil })
	if res.Verdict.Kind != KindPass || res.Attempts != 1 || res.Flaky {
		t.Fatalf("res = %+v", res)
	}
}

func TestRunnerFlakyPass(t *testing.T) {
	r := testRunner(nil)
	res := r.Run(context.Background(), "L1", cell(), func(_ context.Context, attempt int) error {
		if attempt < 2 {
			return errors.New("first time no")
		}
		return nil
	})
	if res.Verdict.Kind != KindPass || !res.Flaky || res.Attempts != 2 {
		t.Fatalf("res = %+v", res)
	}
	if len(res.Reasons) != 1 || res.Reasons[0] != "first time no" {
		t.Fatalf("reasons = %v", res.Reasons)
	}
}

func TestRunnerFailAfterAllAttempts(t *testing.T) {
	r := testRunner(nil)
	var calls int
	res := r.Run(context.Background(), "L1", cell(), func(context.Context, int) error {
		calls++
		return errors.New("always broken")
	})
	if res.Verdict.Kind != KindFail || res.Attempts != 3 || calls != 3 {
		t.Fatalf("res = %+v calls=%d", res, calls)
	}
	if res.Verdict.Reason != "always broken" {
		t.Fatalf("reason = %q", res.Verdict.Reason)
	}
}

func TestRunnerSkipIsNotRetried(t *testing.T) {
	r := testRunner(nil)
	var calls int
	res := r.Run(context.Background(), "L3", cell(), func(context.Context, int) error {
		calls++
		return Skipf("no model available")
	})
	if res.Verdict.Kind != KindSkip || calls != 1 {
		t.Fatalf("res = %+v calls=%d", res, calls)
	}
	if res.SkipReason != "no model available" {
		t.Fatalf("skip reason = %q", res.SkipReason)
	}
}

func TestRunnerBlankSkipGetsAReason(t *testing.T) {
	r := testRunner(nil)
	res := r.Run(context.Background(), "L3", cell(), func(context.Context, int) error { return Skip{} })
	if res.SkipReason == "" {
		t.Fatalf("blank skip carried no reason")
	}
}

func TestRunnerAppliesLedgerXFail(t *testing.T) {
	led := mustLedger(t, `[{"case":"L1/machine-a/claude-code/none/machine-a","kind":"xfail","issue":613}]`)
	r := testRunner(led)
	res := r.Run(context.Background(), "L1", cell(), func(context.Context, int) error { return errors.New("known bad") })
	if res.Verdict.Kind != KindXFail || res.Verdict.Issue != 613 {
		t.Fatalf("res = %+v", res)
	}
}

func TestRunnerDetectsXPass(t *testing.T) {
	led := mustLedger(t, `[{"case":"L1/machine-a/claude-code/none/machine-a","kind":"xfail","issue":613}]`)
	r := testRunner(led)
	res := r.Run(context.Background(), "L1", cell(), func(context.Context, int) error { return nil })
	if res.Verdict.Kind != KindXPass {
		t.Fatalf("res = %+v", res)
	}
}

func TestRunnerStopsOnContextCancel(t *testing.T) {
	r := testRunner(nil)
	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	res := r.Run(ctx, "L1", cell(), func(context.Context, int) error {
		calls++
		cancel()
		return errors.New("boom")
	})
	if calls != 1 {
		t.Fatalf("retried after cancel: calls=%d", calls)
	}
	if res.Verdict.Kind != KindFail {
		t.Fatalf("res = %+v", res)
	}
}

func TestRunAllCancelledContextMarksRemaining(t *testing.T) {
	r := testRunner(nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []Case{
		{ID: "L1", Cell: cell(), Fn: func(context.Context, int) error { return nil }},
	}
	res := r.RunAll(ctx, cases)
	if len(res) != 1 || res[0].Verdict.Kind != KindFail {
		t.Fatalf("res = %+v", res)
	}
	if res[0].Verdict.Reason == "" {
		t.Fatalf("not-run case had no reason")
	}
}

func TestFailedAndSummary(t *testing.T) {
	rs := []CaseResult{
		{Verdict: Verdict{Kind: KindPass}},
		{Verdict: Verdict{Kind: KindXPass}},
		{Verdict: Verdict{Kind: KindXFail}},
		{Verdict: Verdict{Kind: KindSkip}},
	}
	if !Failed(rs) {
		t.Fatalf("xpass should fail the run")
	}
	if Failed([]CaseResult{{Verdict: Verdict{Kind: KindXFail}}, {Verdict: Verdict{Kind: KindSkip}}}) {
		t.Fatalf("xfail/skip should not fail the run")
	}
	sum := Summary(rs)
	if sum[KindPass] != 1 || sum[KindXPass] != 1 {
		t.Fatalf("summary = %v", sum)
	}
	got := FormatCounts(rs)
	want := "pass=1 fail=0 skip=1 xfail=1 xpass=1 quarantined=0"
	if got != want {
		t.Fatalf("FormatCounts = %q, want %q", got, want)
	}
}
