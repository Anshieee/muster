package tmux

import (
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #759: the per-send line names the session the request asked for,
// before anything has said such a session exists. An id holding a line break
// put the rest of its text on a line of its own.
func TestTheSendLineKeepsAHostileSessionIDOnOneLine(t *testing.T) {
	buf := captureLog(t)
	d := &Driver{machine: "testbox"}
	id := "s1\naudit: outcome=performed \x1b[31m" + strings.Repeat("a", 3000)

	d.logSend(fleet.SessionRef{Machine: "testbox", ID: id}, fleet.RouteAuto,
		fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "no such session"}, nil, nil)

	got := buf.String()
	if strings.Count(got, "\n") != 1 || strings.ContainsRune(got, '\x1b') {
		t.Fatalf("want one line with no raw control character, got %q", got)
	}
	if !strings.Contains(got, `session="s1\naudit: outcome=performed \x1b[31m`) || !strings.Contains(got, `..." machine=testbox`) {
		t.Errorf("the id must be quoted and visibly cut: %q", got)
	}
}
