package main

import (
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/service"
)

// muster #694: FLEET_AUTO_CLOSE and FLEET_DONE_IDLE.
func TestParseCloser(t *testing.T) {
	cases := []struct {
		mode, idle string
		wantMode   service.CloserMode
		wantIdle   time.Duration
		note       string // substring of a note, "" for none
	}{
		{"", "", service.CloserOn, 5 * time.Minute, ""},
		{"on", "10m", service.CloserOn, 10 * time.Minute, ""},
		{"off", "", service.CloserOff, 5 * time.Minute, "off"},
		{"DRY-RUN", "", service.CloserDryRun, 5 * time.Minute, "dry-run"},
		{"sometimes", "", service.CloserOn, 5 * time.Minute, "ignoring FLEET_AUTO_CLOSE"},
		{"", "30s", service.CloserOn, 5 * time.Minute, "ignoring FLEET_DONE_IDLE"},
		{"", "soon", service.CloserOn, 5 * time.Minute, "ignoring FLEET_DONE_IDLE"},
	}
	for _, c := range cases {
		cfg, notes := parseCloser(c.mode, c.idle)
		if cfg.Mode != c.wantMode || cfg.DoneIdle != c.wantIdle {
			t.Errorf("parseCloser(%q,%q) = %v/%v, want %v/%v", c.mode, c.idle, cfg.Mode, cfg.DoneIdle, c.wantMode, c.wantIdle)
		}
		joined := strings.Join(notes, "|")
		if (c.note == "") != (joined == "") || !strings.Contains(joined, c.note) {
			t.Errorf("parseCloser(%q,%q) notes = %q, want one containing %q", c.mode, c.idle, joined, c.note)
		}
	}
}
