package service

import (
	"net/http"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/state"
)

// muster #760: the caller's own parts of `from` have a size limit, checked
// before anything is stored. The session is busy, so an accepted send would be
// held, and a held send is what keeps `from` on disk.
func TestSend_AnOverLongSenderIsRefusedAndNothingIsStored(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	svc, srv := holdsRig(t, st, d)

	for field, from := range map[string]map[string]any{
		"from.agent":   {"agent": strings.Repeat("a", maxSenderAgentBytes+1)},
		"from.session": {"agent": "planner", "session": strings.Repeat("s", maxSessionIDBytes+1)},
	} {
		resp := postInput(t, srv, "agent-token", map[string]string{"Idempotency-Key": field},
			map[string]any{"text": "hi", "from": from})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("an over-long %s = %d, want 400", field, resp.StatusCode)
			continue
		}
		if msg := decodeError(t, resp).Error.Message; !strings.Contains(msg, field) {
			t.Errorf("an over-long %s is refused with %q, want the field named", field, msg)
		}
	}
	svc.holds.mu.Lock()
	held := len(svc.holds.recs)
	svc.holds.mu.Unlock()
	svc.inputAudit.mu.Lock()
	audited := len(svc.inputAudit.recs)
	svc.inputAudit.mu.Unlock()
	if held != 0 || audited != 0 || d.attempts != 0 {
		t.Errorf("a refused send left %d holds, %d audit records and %d driver calls, want none", held, audited, d.attempts)
	}

	// At the limit it is accepted, so the refusals above are the size alone.
	r := receiptOf(t, postInput(t, srv, "agent-token", nil,
		map[string]any{"text": "hi", "from": map[string]any{"agent": strings.Repeat("a", maxSenderAgentBytes)}}))
	if r.HoldID == "" {
		t.Errorf("a name at the limit = %+v, want it held", r)
	}
}
