package fleet

import "testing"

// muster #639: a client hears of the messaging tool being lost or given back.
func TestMateriallyDiffersOnTheMessagingTool(t *testing.T) {
	base := ObservedState(StatusIdle, "x", nil)
	with := func(m *MessagingTool) SessionState {
		out := base
		out.MessagingTool = m
		return out
	}
	there := &MessagingTool{Available: true}
	if with(there).MateriallyDiffers(with(&MessagingTool{Available: true})) {
		t.Error("the same answer read twice is a change")
	}
	if !with(there).MateriallyDiffers(with(&MessagingTool{Reason: "why"})) || !with(nil).MateriallyDiffers(with(there)) {
		t.Error("a change in the tool is not material")
	}
}
