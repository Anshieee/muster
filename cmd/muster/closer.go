package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/service"
)

// parseCloser reads FLEET_AUTO_CLOSE and FLEET_DONE_IDLE (muster #694): whether
// this service closes the sessions that are done or past their idle lease, and
// how long a `done` session must be quiet first.
//
// FLEET_AUTO_CLOSE is `on` (the default when absent or empty), `off`, or
// `dry-run`, which judges exactly as `on` and reports what it would close on
// GET /v1/health and in the log without closing anything. FLEET_DONE_IDLE is a
// Go duration, at least one minute, default 5m. Anything else is not guessed at:
// it is reported in the returned notes and the default stands, so a typo never
// turns the closer off — nor makes it close faster than anybody wrote.
func parseCloser(mode, doneIdle string) (service.CloserConfig, []string) {
	cfg := service.CloserConfig{Mode: service.CloserOn, DoneIdle: service.DefaultDoneIdle}
	var notes []string
	switch m := strings.ToLower(strings.TrimSpace(mode)); m {
	case "", "on", "1", "true":
	case "off", "0", "false":
		cfg.Mode = service.CloserOff
		notes = append(notes, "session closer off (FLEET_AUTO_CLOSE)")
	case "dry-run", "dryrun":
		cfg.Mode = service.CloserDryRun
		notes = append(notes, "session closer in dry-run: it reports what it would close and closes nothing (FLEET_AUTO_CLOSE)")
	default:
		notes = append(notes, fmt.Sprintf("ignoring FLEET_AUTO_CLOSE=%q (want on, off or dry-run)", mode))
	}
	if raw := strings.TrimSpace(doneIdle); raw != "" {
		d, err := time.ParseDuration(raw)
		switch {
		case err != nil || d < time.Minute:
			notes = append(notes, fmt.Sprintf("ignoring FLEET_DONE_IDLE=%q (want a duration of at least 1m, like 5m)", doneIdle))
		default:
			cfg.DoneIdle = d
		}
	}
	return cfg, notes
}
