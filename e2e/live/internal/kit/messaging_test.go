package kit

import (
	"strings"
	"testing"
)

func TestJudgeSendStrict(t *testing.T) {
	cases := []struct {
		name string
		out  SendOutcome
		want string // a substring the error must carry; "" means nil
	}{
		{"delivered code is a refusal in strict mode", SendOutcome{Code: "200", Reason: "ok"}, "refused"},
		{"no reply", SendOutcome{NoReply: true}, "no reply"},
		{"no status", SendOutcome{Code: ""}, "no HTTP status"},
		{"zero status", SendOutcome{Code: "000", Reason: "connection refused"}, "no HTTP status"},
		{"empty reason", SendOutcome{Code: "500", Reason: "   "}, "no reason"},
		{"refused credential", SendOutcome{Code: "403", Reason: "forbidden"}, "refused"},
		{"refusal with reason", SendOutcome{Code: "501", Reason: "unsupported"}, "refused"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := JudgeSend(c.out, false)
			if c.want == "" {
				if err != nil {
					t.Fatalf("JudgeSend = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("JudgeSend = %v, want an error carrying %q", err, c.want)
			}
		})
	}
}

func TestJudgeSendLenient(t *testing.T) {
	// A refusal that names a reason is accepted; everything else still fails.
	if err := JudgeSend(SendOutcome{Code: "403", Reason: "forbidden"}, true); err != nil {
		t.Errorf("a refusal with a reason was rejected in lenient mode: %v", err)
	}
	for _, out := range []SendOutcome{
		{NoReply: true},
		{Code: ""},
		{Code: "000", Reason: "no route"},
		{Code: "500"},
	} {
		if err := JudgeSend(out, true); err == nil {
			t.Errorf("JudgeSend(%+v, lenient) = nil, want an error", out)
		}
	}
}
