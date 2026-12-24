package tmux

import (
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// With reduced motion on, the running status line opens with ●, the glyph that
// is also the response bullet on Linux (muster#832). The rows below are as the
// runtime painted them (2.1.358, Linux), escape sequences included, because the
// paint is what tells a status from an answer worded like one.

const (
	rmStatusBare   = "\x1b[38;5;174m\x1b[49m●\x1b[39m \x1b[38;5;174mDoing… \x1b[39m"
	rmStatusMeter  = "\x1b[38;5;174m\x1b[49m●\x1b[39m \x1b[38;5;174mLollygagging… \x1b[38;5;248m(15s · ↓\x1b[39m \x1b[38;5;248m5 tokens)\x1b[39m"
	rmStatusOwn    = "\x1b[38;5;211m\x1b[49m●\x1b[39m \x1b[38;5;211mReticulating the splines… \x1b[39m"
	rmStatusANSI   = "\x1b[91m\x1b[49m●\x1b[39m \x1b[91mHonking… \x1b[39m"
	rmStatusLight  = "\x1b[38;5;125m\x1b[49m●\x1b[39m \x1b[38;5;125mHerding… \x1b[39m"
	rmAnswer       = "\x1b[38;5;231m\x1b[49m●\x1b[39m Done, now checking…"
	rmAnswerOne    = "\x1b[38;5;231m\x1b[49m●\x1b[39m Checking…"
	rmAnswerANSI   = "\x1b[97m\x1b[49m●\x1b[39m Done, now checking…"
	rmToolRow      = "\x1b[38;5;231m\x1b[49m●\x1b[39m Waiting for the build\x1b[38;5;248m · 15s\x1b[39m"
	rmFinishedLine = "\x1b[38;5;248m✻\x1b[39m \x1b[38;5;248mBrewed for 0s · done 4:56 AM"
)

// rmScreen puts transcript rows above an empty composer.
func rmScreen(rows ...string) string {
	rule := strings.Repeat("─", 60)
	return "❯ please carry on\n\n" + strings.Join(rows, "\n\n") + "\n\n" +
		"\x1b[38;5;244m" + rule + "\x1b[39m\n❯ \n\x1b[38;5;244m" + rule + "\x1b[39m\n  ⏵⏵ auto mode on (shift+tab to cycle)"
}

func TestReducedMotionStatusLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  string
		want bool
	}{
		{"one verb, painted", rmStatusBare, true},
		{"verb and meter, painted", rmStatusMeter, true},
		{"a configured verb of several words", rmStatusOwn, true},
		{"the ANSI theme", rmStatusANSI, true},
		{"a light theme", rmStatusLight, true},
		{"an answer worded like a status", rmAnswer, false},
		{"a one-word answer", rmAnswerOne, false},
		{"an answer under the ANSI theme", rmAnswerANSI, false},
		{"a running tool's row", rmToolRow, false},

		// No colour on the bullet: the words alone.
		{"plain verb", "● Nucleating…", true},
		{"plain verb and meter", "● Nucleating… (1m 2s · ↓ 3.1k tokens)", true},
		{"plain compaction", "● Compacting conversation… (0s)", true},
		{"plain answer worded like a status", "● Done, now checking…", false},
		{"plain answer with a bracket", "● Let me check the logs… (5 files)", false},
		{"plain read group", "● Searching for 3 patterns… (ctrl+o to expand)", false},
		{"plain cut-short tool call", "● Bash(make build for the release…)", false},
		{"plain finished form", "● Worked for 2m 7s", false},
		{"not in the first column", "  ● Nucleating…", false},
		{"the effort indicator", "                    ● high · /effort", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScreen(tc.row)
			if got := reducedMotionStatus(s, 0); got != tc.want {
				t.Errorf("reducedMotionStatus(%q) = %v, want %v", tc.row, got, tc.want)
			}
		})
	}
}

// A capture states a colour once and it holds into the rows below, so the
// bullet's colour is read from the screen, not from its own row. Read from the
// row alone, this bullet looks unpainted and the one-word answer behind it
// passes for a verb.
func TestReducedMotionStatusReadsCarriedColour(t *testing.T) {
	s := newScreen("\x1b[38;5;231man earlier row\n● \x1b[39mChecking…")
	if reducedMotionStatus(s, 1) {
		t.Error("an answer whose bullet inherits its colour was read as a status line")
	}
}

func TestReducedMotionSessionState(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []string
		want fleet.Status
	}{
		{"a turn waiting on its first reply", []string{rmStatusBare}, fleet.StatusWorking},
		{"a running turn under an earlier finished one", []string{rmAnswer, rmFinishedLine, rmStatusMeter}, fleet.StatusWorking},
		{"a finished turn", []string{rmAnswer, rmFinishedLine}, fleet.StatusIdle},
		{"a finished turn under a tool's row", []string{rmToolRow, rmFinishedLine}, fleet.StatusIdle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(rmScreen(tc.rows...), true); got.Status != tc.want {
				t.Errorf("status = %s (%s), want %s", got.Status, got.Evidence, tc.want)
			}
		})
	}
}

// With no finished line under it, an answer worded like a status must still not
// make the session read as working.
func TestReducedMotionAnswerIsNotARunningTurn(t *testing.T) {
	for _, row := range []string{rmAnswer, rmAnswerOne, rmAnswerANSI, rmToolRow} {
		if got := classify(rmScreen(row), true); got.Status == fleet.StatusWorking {
			t.Errorf("%q read as working (%s)", row, got.Evidence)
		}
	}
}

// The usage-limit scan reads a ● row in the first column as agent output. The
// status line is not: it must weigh exactly as the animated one does.
func TestReducedMotionStatusInUsageLimit(t *testing.T) {
	notice := "  ⎿  You've hit your weekly limit · resets Aug 10"
	plain := rmScreen(notice, "\x1b[38;5;174m✻\x1b[39m \x1b[38;5;174mDoing… \x1b[39m")
	motionless := rmScreen(notice, rmStatusBare)
	wantHint, wantBlocked := usageLimit(newScreen(plain))
	hint, blocked := usageLimit(newScreen(motionless))
	if hint != wantHint || blocked != wantBlocked {
		t.Errorf("usageLimit = %q, %v; the animated status line gives %q, %v", hint, blocked, wantHint, wantBlocked)
	}
	// Past a bullet, the rows are a running turn's own output.
	running := rmScreen("● An earlier answer.", notice, rmStatusBare)
	if _, blocked := usageLimit(newScreen(running)); blocked {
		t.Error("a running turn was read as refused")
	}
}

// The status line is never the head of the agent's text above a prompt, and the
// redactor keeps it only when every word of it is the runtime's.
func TestReducedMotionStatusInOtherReaders(t *testing.T) {
	for _, row := range []string{
		"● Nucleating…",
		"● Lollygagging… (15s · ↓ 5 tokens)",
		"● Twisting… (15s · ↓ 130 tokens · still thinking)",
		"● Compacting conversation… (15s)",
	} {
		if got := redactLine(row); got != row {
			t.Errorf("redactLine(%q) = %q, want it kept", row, got)
		}
	}
	for _, row := range []string{
		"● Done, now checking…",
		"● Reticulating the splines…",
		"● Reading the notes… (ctrl+o to expand)",
	} {
		if got := redactLine(row); got != "● "+placeholderToken {
			t.Errorf("redactLine(%q) = %q, want the words discarded", row, got)
		}
	}
}
