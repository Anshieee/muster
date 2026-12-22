package kit

import (
	"errors"
	"fmt"
	"testing"
)

func TestSkipNeedsAReason(t *testing.T) {
	if got := (Skip{}).Error(); got != "skip: skip without a reason" {
		t.Fatalf("empty skip reads %q", got)
	}
	if got := Skipf("no model named").Error(); got != "skip: no model named" {
		t.Fatalf("skip reads %q", got)
	}
}

func TestSkippedUnwraps(t *testing.T) {
	_, ok := Skipped(errors.New("nope"))
	if ok {
		t.Fatalf("a plain error was read as a skip")
	}
	wrapped := fmt.Errorf("outer: %w", Skip{Reason: "why"})
	sk, ok := Skipped(wrapped)
	if !ok || sk.Reason != "why" {
		t.Fatalf("wrapped skip not found: %v %v", sk, ok)
	}
}

func TestVerdictLabel(t *testing.T) {
	cases := []struct {
		v    Verdict
		want string
	}{
		{Verdict{Kind: KindPass}, "pass"},
		{Verdict{Kind: KindXFail, Issue: 613}, "xfail #613"},
		{Verdict{Kind: KindXPass, Issue: 7}, "xpass #7"},
		{Verdict{Kind: KindFail}, "fail"},
	}
	for _, c := range cases {
		if got := c.v.Label(); got != c.want {
			t.Errorf("Label(%+v) = %q, want %q", c.v, got, c.want)
		}
	}
}
