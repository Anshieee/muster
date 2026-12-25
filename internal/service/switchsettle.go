package service

import (
	"context"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// settleSwitches asks a driver what the runtime has since answered to the model
// and effort commands it typed and did not see answered, and records what was
// applied (muster #775). There is no timer: a read of the session asks, so a
// switch a person accepted is reported from the next read on.
//
// id narrows it to one session; rows, when given, are a listing just taken. A
// session that the listing shows started at another time has replaced the one
// the command was typed into, and records nothing from it.
func (s *Service) settleSwitches(ctx context.Context, rt fleet.RuntimeId, d driver.Driver, id string, rows []fleet.Session) {
	settler, ok := d.(driver.SwitchSettler)
	if !ok {
		return
	}
	changed := false
	for _, w := range s.history.unanswered(rt, id) {
		if replacedIn(rows, w.id, w.typed.StartedAt) {
			continue
		}
		verdict, now := settler.SettleSwitch(ctx, w.typed, w.cwd, w.conversation)
		if s.history.answered(rt, w.id, w.typed, now, verdict) {
			changed = true
		}
	}
	if changed {
		s.lists.invalidate()
	}
}

// replacedIn reports whether rows shows id held by a session that started at
// another time than startedAt.
func replacedIn(rows []fleet.Session, id string, startedAt fleet.Timestamp) bool {
	for _, row := range rows {
		if row.ID == id && row.StartedAt != nil && !row.StartedAt.Equal(startedAt) {
			return true
		}
	}
	return false
}
