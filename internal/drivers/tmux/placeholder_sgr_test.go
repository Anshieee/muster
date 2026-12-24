package tmux

import (
	"strings"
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

// muster#788: after a failed turn the runtime shows a hint in the empty box with
// its cursor drawn over the first letter, in reverse video. The rows below are
// what 2.1.358 painted, 80x24, against an unreachable API address. A corpus case
// cannot hold them: redaction rewrites the row.
const (
	failedTurnHintDark  = "\x1b[39m❯\u00a0\x1b[7mS\x1b[0;2mend a message to try again\x1b[0m"
	failedTurnHintLight = "\x1b[39m❯\u00a0\x1b[7mS\x1b[0m\x1b[38;5;240mend a message to try again\x1b[39m"
	failedTurnHintAnsi  = "\x1b[39m❯\u00a0\x1b[7mS\x1b[0m\x1b[90mend a message to try again\x1b[39m"
)

// Drafts with the cursor on their first letter, as the same build painted them.
var draftsUnderTheCursor = map[string]string{
	"the hint's own words, typed":           "\x1b[39m❯\u00a0\x1b[7mS\x1b[0mend a message to try again",
	"one letter":                            "\x1b[39m❯\u00a0\x1b[7mx\x1b[0m",
	"a command and its muted argument hint": "\x1b[39m❯\u00a0\x1b[7m/\x1b[0mmodel\x1b[38;5;248m[model]\x1b[39m",
	"a pasted block":                        "\x1b[39m❯\u00a0\x1b[7m[\x1b[0mPasted text #1 +5 lines]",
}

func failedTurnScreen(row string) string {
	return "\x1b[38;5;211m∷\x1b[39m \x1b[3m\x1b[38;5;211mAPI Error: Connection refused — a firewall or proxy may be blocking it\x1b[0m\n" +
		"  \x1b[3m\x1b[38;5;211m(ECONNREFUSED)\x1b[0m\n\n\n\n\n" +
		"\x1b[38;5;244m" + strings.Repeat("─", 57) + " a short made up name ─\n" + row + "\n" +
		"\x1b[38;5;244m" + strings.Repeat("─", 80) + "\n" +
		"\x1b[39m  \x1b[38;5;220m⏵⏵ auto mode on\x1b[38;5;248m (shift+tab to cycle) · ← for agents\x1b[39m\n"
}

func TestTheHintUnderTheCursorIsAnEmptyBox(t *testing.T) {
	for name, row := range map[string]string{
		"dark": failedTurnHintDark, "light": failedTurnHintLight, "light ansi": failedTurnHintAnsi,
	} {
		t.Run(name, func(t *testing.T) {
			raw := failedTurnScreen(row)
			s := newScreen(raw)
			if text, scan := composerText(s); scan != composerFound || text != "" {
				t.Errorf("composerText = %q, %v, want an empty, found composer", text, scan)
			}
			if segs, _ := composerSegments(s); len(segs) != 0 {
				t.Errorf("composerSegments = %q, want none", segs)
			}
			if st := classify(raw, true); st.WaitingOn == fleet.WaitingUnsentInput || st.ComposerDigest != "" {
				t.Errorf("state = %s/%s (%s), want no unsent input", st.Status, st.WaitingOn, st.Evidence)
			}
			got, f, _ := sendCardSession(t, raw, "do the thing")
			if got.Outcome == fleet.OutcomeRefused || len(f.pasteLog) != 1 || f.pasteLog[0] != "do the thing" {
				t.Errorf("outcome %q (%s), pasted %v, want the input accepted", got.Outcome, got.Reason, f.pasteLog)
			}
			// The redactor agrees, or a redacted capture of this screen would
			// read as a draft.
			if text, _ := composerText(newScreen(RedactCapture(raw))); text != "" {
				t.Errorf("the redacted screen holds %q", text)
			}
		})
	}
}

func TestADraftUnderTheCursorIsStillUnsent(t *testing.T) {
	for name, row := range draftsUnderTheCursor {
		t.Run(name, func(t *testing.T) {
			raw := failedTurnScreen(row)
			if text, scan := composerText(newScreen(raw)); scan != composerFound || text == "" {
				t.Fatalf("composerText = %q, %v, want the draft", text, scan)
			}
			got, f, _ := sendCardSession(t, raw, "do the thing")
			if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "unsent input") {
				t.Errorf("outcome %q (%s), want a refusal over the draft", got.Outcome, got.Reason)
			}
			nothingWritten(t, f)
			if text, _ := composerText(newScreen(RedactCapture(raw))); text == "" {
				t.Errorf("redaction turned the draft into an empty box")
			}
		})
	}
}

// Only the first rune is excused, only when it is in reverse video, and only
// with muted text after it.
func TestOnlyTheCursorsOwnLetterIsExcused(t *testing.T) {
	for name, frag := range map[string]string{
		"reverse video is over":     "\u00a0\x1b[7mS\x1b[27mend\x1b[2m later",
		"a second letter is normal": "\u00a0\x1b[7mS\x1b[0me\x1b[2mnd a message",
		"first letter, no reverse":  "\u00a0S\x1b[2mend a message",
		"reverse video, not first":  "\u00a0\x1b[2mSend \x1b[0;7ma\x1b[0;2m message",
		"one reversed letter":       "\u00a0\x1b[7mx\x1b[0m ",
		"reverse ended before it":   "\u00a0\x1b[7m\x1b[27mS\x1b[2mend a message",
		// The agent view's own box, behind an ordinary space.
		"an ordinary space after the marker": " \x1b[7md\x1b[0m\x1b[38;5;248mescribe a task for a new session\x1b[39m",
	} {
		if emptyBoxHint(frag) {
			t.Errorf("%s: %q reads as the hint", name, frag)
		}
	}
}

// The feedback card reads its own prompt row, and the hint there is empty too.
func TestAFeedbackCardOverTheHintUnderTheCursorIsAnswerable(t *testing.T) {
	rows := strings.Split(strings.TrimRight(corpusScreen(t, "feedback-card-over-clipped-composer"), "\n"), "\n")
	rows[len(rows)-1] = failedTurnHintDark
	c, ok := liveFeedbackCard(newScreen(strings.Join(rows, "\n")))
	if !ok || !c.rowEmpty || !c.answerable() {
		t.Errorf("card found=%v rowText=%q rowEmpty=%v, want an answerable card over an empty row", ok, c.rowText, c.rowEmpty)
	}
}

// The runtime's agent view, opened by Left on an empty box, as 2.1.358 painted
// its own input box. Enter there starts another session, so it is not this
// session's empty box.
const agentViewScreen = "  \x1b[1mWorking\x1b[0m\n" +
	"  \x1b[38;5;248mSessions at work, even after you exit.\x1b[39m\n\n" +
	"\x1b[2m────────────────────────────────────────────────────────────────────────────────\n" +
	"\x1b[0m\x1b[38;5;248m❯\x1b[39m \x1b[7md\x1b[0m\x1b[38;5;248mescribe a task for a new session\x1b[39m\n" +
	"\x1b[2m────────────────────────────────────────────────────────────────────────────────\n" +
	"\x1b[0m  \x1b[38;5;220m⏵⏵ auto mode\x1b[38;5;248m · enter to return · space to reply · ctrl+x to remove\x1b[39m\n"

func TestASendToTheAgentViewIsRefused(t *testing.T) {
	if text, scan := composerText(newScreen(agentViewScreen)); scan != composerFound || text == "" {
		t.Fatalf("composerText = %q, %v, want the view's box read as not empty", text, scan)
	}
	got, f, _ := sendCardSession(t, agentViewScreen, "do the thing")
	if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "unsent input") {
		t.Errorf("outcome %q (%s), want a refusal", got.Outcome, got.Reason)
	}
	nothingWritten(t, f)
	if text, _ := composerText(newScreen(RedactCapture(agentViewScreen))); text == "" {
		t.Errorf("redaction turned the view's box into an empty one")
	}
}
