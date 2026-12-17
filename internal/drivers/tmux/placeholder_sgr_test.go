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
		"truecolour not dim":   "\x1b[38;2;2;20;200mtyped",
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

// The light themes paint the suggestion in a grey foreground and set no dim
// attribute at all, so a rule that looked only for dim read the same Claude Code
// build as an empty composer on one host and as a draft on another (#606). The
// bytes below are what a fresh session painted in each theme, as the
// multiplexer captured them.
func TestGreyForegroundPlaceholderIsEmpty(t *testing.T) {
	for name, hint := range map[string]string{
		"light theme (256-colour grey)":   "\x1b[38;5;240mTry \"refactor <filepath>\"\x1b[39m",
		"light ansi theme (bright black)": "\x1b[90mTry \"create a util logging.py that…\"\x1b[39m",
		"bright black as a 256 colour":    "\x1b[38;5;8mTry \"fix lint errors\"\x1b[39m",
		"truecolour grey":                 "\x1b[38;2;102;102;102mTry \"fix typecheck errors\"\x1b[39m",
		"grey after a reset":              "\x1b[0;38;5;244mTry \"how do I log an error?\"\x1b[0m",
	} {
		t.Run(name, func(t *testing.T) {
			raw := "transcript\n" + rule + "\n\x1b[39m❯\u00a0" + hint + "\n" + rule + "\n  \x1b[38;5;220m⏵⏵ auto mode on\x1b[39m"
			text, scan := composerText(newScreen(raw))
			if scan != composerFound {
				t.Fatalf("composer not found, scan=%v", scan)
			}
			if text != "" {
				t.Errorf("a grey hint reads as a draft: %q", text)
			}
		})
	}
}

// ...while input that is coloured, or only partly grey, is still somebody's text.
func TestColouredOrMixedInputIsStillADraft(t *testing.T) {
	for name, frag := range map[string]string{
		"typed after a grey hint":   "\x1b[38;5;240mTry\x1b[39m typed",
		"grey then default":         "\x1b[90mTry \x1b[39mmine",
		"blue (a coloured mention)": "\x1b[34m@file\x1b[39m",
		"256 colour blue":           "\x1b[38;5;33m/command\x1b[39m",
		"truecolour not grey":       "\x1b[38;2;10;100;200mtyped\x1b[39m",
		"bright red":                "\x1b[91mtyped\x1b[39m",
		"default colour":            "\x1b[39mtyped",
		"grey ended by a reset":     "\x1b[90mgrey\x1b[0m default",
	} {
		if allDim(frag) {
			t.Errorf("%s: %q reads as a wholly muted hint, so a draft would be treated as empty", name, frag)
		}
	}
}
