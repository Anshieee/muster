package tmux

import (
	"testing"

	fleet "github.com/futurelastic/muster"
)

// The composer's placeholder is told from typed input by intensity alone
// (allDim). tmux does not always write "dim on" as the bare sequence ESC[2m: a
// cell that follows bold, underlined or coloured cells opens with ESC[0;2m, and
// a styled placeholder can carry other parameters in the same sequence
// (ESC[2;38;5;248m). A reader that matched only the bare bytes took every such
// placeholder for a draft, so a create stopped at unsent input and never
// delivered its first prompt (#606).
func TestDimPlaceholderIsEmptyWhateverSequenceOpensTheDim(t *testing.T) {
	const reset = "\x1b[0m"
	for name, open := range map[string]string{
		"bare dim":                "\x1b[2m",
		"reset then dim":          "\x1b[0;2m",
		"dim with a 256 colour":   "\x1b[2;38;5;248m",
		"bold then dim":           "\x1b[1;2m",
		"dim after a reset":       "\x1b[m\x1b[2m",
		"dim, colour, reset-free": "\x1b[39m\x1b[2m",
		"dim as a sub-parameter":  "\x1b[2;3m",
	} {
		t.Run(name, func(t *testing.T) {
			// The auto-mode footer with the agents hint is part of the screen the
			// host showed; it sits below the composer's second rule.
			raw := "transcript\n" + rule + "\n\x1b[1m❯\u00a0" + open + "Try \"refactor <filepath>\"" + reset + "\n" + rule + "\n" +
				"  \x1b[38;5;220m⏵⏵ auto mode on\x1b[39m \x1b[38;5;248m(shift+tab to cycle) · ← for agents\x1b[39m"
			text, scan := composerText(newScreen(raw))
			if scan != composerFound {
				t.Fatalf("composer not found, scan=%v", scan)
			}
			if text != "" {
				t.Errorf("placeholder opened by %q reads as a draft: %q", open, text)
			}
		})
	}
}

// ...and the same parse must not make real input look like a placeholder.
func TestTypedTextAfterAnEndedDimIsStillADraft(t *testing.T) {
	for name, raw := range map[string]string{
		"dim ended by 22":      "\x1b[2mTry\x1b[22m typed",
		"dim ended by reset":   "\x1b[0;2mTry\x1b[0m typed",
		"dim ended by 0;1":     "\x1b[2mTry\x1b[0;1m typed",
		"truecolour not dim":   "\x1b[38;2;2;2;2mtyped",
		"256 colour 2 not dim": "\x1b[38;5;2mtyped",
		"background not dim":   "\x1b[48;5;2mtyped",
		"no escapes":           "typed",
	} {
		if allDim(raw) {
			t.Errorf("%s: %q reads as wholly dim, so a draft would be treated as empty", name, raw)
		}
	}
}

// The footer shape from the report: a fresh session in auto mode. The
// classifier must see an idle, empty composer, not unsent input.
func TestAutoModeFooterWithAgentsHintDoesNotMakeAFreshComposerADraft(t *testing.T) {
	raw := "transcript\n" + rule + "\n\x1b[1m❯\u00a0\x1b[0;2mTry \"refactor <filepath>\"\x1b[0m\n" + rule + "\n" +
		"  \x1b[38;5;220m⏵⏵ auto mode on\x1b[39m \x1b[38;5;248m(shift+tab to cycle) · ← for agents\x1b[39m"
	if got := classify(raw, true); got.Status == fleet.StatusWaitingInput {
		t.Errorf("status = %s (%s); an empty composer must not read as unsent input", got.Status, got.Evidence)
	}
	if st, scan := composerText(newScreen(raw)); st != "" || scan != composerFound {
		t.Errorf("composer = %q scan=%v, want empty and found", st, scan)
	}
}
