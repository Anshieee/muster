package tmux

import (
	"context"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// A session title wider than the pane leaves the rule above the input box with
// one rule rune, or none (muster#773). The real captures are in the corpus
// (testdata/corpus/long-title-*); these rows are their shapes, mutated.

const (
	boxGrey   = "\x1b[38;5;244m"
	plainInk  = "\x1b[39m"
	cutTitle  = " a long made up title that runs past the width of the pane and is cut… ─"
	emptyRow  = "❯\u00a0"
	titleNote = "composerSpan = %v, want %v"
)

// titledScreen is a turn's end over an input box: above is painted in the
// box's colour, rows in the terminal's own.
func titledScreen(above, rows string) string {
	return "  transcript line\n✻ Brewed for 1m 0s\n\n" + boxGrey + above + "\n" + plainInk + rows + "\n" +
		boxGrey + strings.Repeat("─", 80) + "\n" + plainInk + "  ⏵⏵ auto mode on"
}

func TestTitleRowIsTheTopOfTheInputBox(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want composerScan
		text string
	}{
		{"a cut title, one rule rune", titledScreen(cutTitle, emptyRow), composerFound, ""},
		{"a title that leaves two rule runes", titledScreen("─ a made up title ─", emptyRow), composerFound, ""},
		{"no rule rune at all", titledScreen(" a long made up title filling the whole row", emptyRow), composerFound, ""},
		{"wide characters", titledScreen(" 見本の請求書を二つ比べて合計の合わない行をすべて書き出す… ─", emptyRow), composerFound, ""},
		{"unsent text", titledScreen(cutTitle, emptyRow+"half a thought"), composerFound, "half a thought"},
		{"unsent text wrapped", titledScreen(cutTitle, emptyRow+"half a thought\n  and the rest"), composerFound, "half a thought and the rest"},
		{"a shell-mode row", titledScreen(cutTitle, "!\u00a0ls sample"), composerFound, "!\u00a0ls sample"},
		{"no colour at all", stripEscapes(titledScreen(cutTitle, emptyRow)), composerFound, ""},

		// Not provably a title row: the rest of the box is there, so "cannot tell".
		{"no colour and no rule rune", stripEscapes(titledScreen(" some words", emptyRow)), composerClipped, ""},
		{"a row painted otherwise than the box", titledScreen(plainInk+" some words ─", emptyRow), composerClipped, ""},
		{"partly in another colour", titledScreen(" some \x1b[38;5;153mwords"+boxGrey+" ─", emptyRow), composerClipped, ""},
		{"a title row's paint and ending over a row with an ordinary space", titledScreen(cutTitle, "❯ some words"), composerClipped, ""},

		// A menu draws its highlighted option with the same marker and an
		// ordinary space: text, marker row, rule is not an input box.
		{"a menu of the same shape", titledScreen(plainInk+"  Which name should it use?", "❯ the first option"), composerAbsent, ""},
		{"a menu whose question is in the rule's colour", titledScreen("  Which name should it use?", "❯ the first option"), composerAbsent, ""},
		{"a menu under a line ending like a title", titledScreen(plainInk+" options ─", "❯ the first option"), composerAbsent, ""},
		{"a menu with no colour", stripEscapes(titledScreen(cutTitle, "❯ the first option")), composerAbsent, ""},
		{"a blank row between the title and the prompt row", titledScreen(cutTitle+"\n", emptyRow), composerAbsent, ""},
	} {
		s := newScreen(tc.raw)
		if _, _, got := composerSpan(s); got != tc.want {
			t.Errorf("%s: "+titleNote, tc.name, got, tc.want)
		}
		if text, _ := composerText(s); text != tc.text {
			t.Errorf("%s: composerText = %q, want %q", tc.name, text, tc.text)
		}
	}
}

// The menu of the same shape reads as it did: a question for a person.
func TestAMenuOfTheTitleRowsShapeStillReadsAsAMenu(t *testing.T) {
	menu := titledScreen(plainInk+"  Which name should it use?", "❯ 1. the first\n  2. the second")
	if got := classify(menu, true); got.Status != fleet.StatusWaitingInput || got.Prompt == nil {
		t.Errorf("status = %q, prompt = %+v, want the menu", got.Status, got.Prompt)
	}
}

// "Cannot tell" says why, and not that the composer is too tall.
func TestAnUnprovenTopRowNamesItsOwnCause(t *testing.T) {
	s := newScreen(titledScreen(plainInk+" some words ─", emptyRow))
	if got := composerClippedCause(s); !strings.Contains(got, "top edge") || strings.Contains(got, "capture window") {
		t.Errorf("cause = %q", got)
	}
}

// oldPasteScreen is a box under a transcript that still shows an earlier
// paste's row. top is the row above the prompt row.
func oldPasteScreen(top string) string {
	return "❯ [Pasted text #1 +20 lines]\n● done\n✻ Brewed for 1m 0s\n\n" + boxGrey + top + "\n" +
		plainInk + emptyRow + "\n" + boxGrey + strings.Repeat("─", 80) + "\n" + plainInk + "  mode\n"
}

// A top row nobody can prove leaves the screen unreadable, not one whose every
// row is the box: an earlier paste's row in the transcript is not this send's,
// and nothing is submitted on it.
func TestAnUnprovenTopRowNeverConfirmsADelivery(t *testing.T) {
	unproven := oldPasteScreen(plainInk + " Allow this tool to run? ─")
	if rows, scan := composerRegion(newScreen(unproven)); rows != nil || scan != composerClipped {
		t.Fatalf("composerRegion = %q, %v, want no rows of a clipped screen", rows, scan)
	}

	f := twoSessions()
	f.noEcho = true
	f.setCapture("%1", oldPasteScreen("──── a name ─"))
	changed := false
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "load-buffer" && !changed {
			changed = true
			f.setCapture("%1", unproven)
		}
		return f.exec(ctx, name, args...)
	}
	d := New("testbox", withExec(exec), withNonce(func() string { return testNonce }),
		withClock(newTestDriver(f).now))
	got, err := d.Send(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"},
		"my new message", driver.SendOptions{Submit: true})
	if err != nil {
		t.Fatal(err)
	}
	if !changed || submitsIn(f.callsSnapshot()) != 0 || got.Outcome == fleet.OutcomeQueued {
		t.Fatalf("changed=%v submits=%d outcome=%q (%s), want no Enter", changed, submitsIn(f.callsSnapshot()), got.Outcome, got.Reason)
	}
}

// The same screen after Enter: no rows to count a marker in is not a marker
// that left the box.
func TestAnUnreadableScreenIsNotASubmittedMarker(t *testing.T) {
	f := twoSessions()
	f.setCapture("%1", oldPasteScreen(plainInk+" Allow this tool to run? ─"))
	d := newTestDriver(f)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if d.confirmSubmitted(ctx, "%1", pasteKey{index: 1, lines: 20}, 1) {
		t.Fatal("confirmed a submit on a screen whose box could not be read")
	}
}

// The walk up for the prompt row stops at a shell box's title row: an echoed
// command in the transcript above is not this box's prompt.
func TestAShellRowUnderATitleIsNotPassedOverForAnEchoedCommand(t *testing.T) {
	raw := "❯ /model\n  ⎿ Kept the model\n" + titledScreen(cutTitle, "!\u00a0ls sample")
	s := newScreen(raw)
	prompt, _, scan := composerSpan(s)
	if scan != composerFound || !isShellModeRow(s.lines[prompt]) {
		t.Fatalf("prompt row %d, scan %v: %q", prompt, scan, s.lines)
	}
}

// A title is a person's words. It is not the agent's output, and not a status
// line.
func TestATitleRowIsNotReadAsTheTranscript(t *testing.T) {
	for _, tc := range []struct{ name, title string }{
		{"a usage notice's words", " you've hit your usage limit · resets 3pm and the rest of the title… ─"},
		{"an error banner's words", " API Error: 500 overloaded, find out why this keeps happening to the… ─"},
		{"a running status line's shape", " ✳ Planning the next release of the sample project and all of the… ─"},
	} {
		raw := "  transcript line\n\n" + boxGrey + tc.title + "\n" + plainInk + emptyRow + "\n" +
			boxGrey + strings.Repeat("─", 80) + "\n" + plainInk + "  ⏵⏵ auto mode on"
		s := newScreen(raw)
		if _, blocked := usageLimit(s); blocked {
			t.Errorf("%s: read as a usage limit", tc.name)
		}
		if end, failed := lastTurnFailed(s); failed {
			t.Errorf("%s: read as a failed turn: %+v", tc.name, end)
		}
		if running, found := spinner(s); found {
			t.Errorf("%s: read as a status line (running=%v)", tc.name, running)
		}
	}
}

// The feedback-draft card is read against the box's top rule, whole or cut off
// by the pane.
func TestAFeedbackCardOverATitledBoxIsStillFound(t *testing.T) {
	for _, tall := range []bool{true, false} {
		plain := cardScreen(cardOpts{tall: tall, body: []string{"- What happened: it did a thing"}})
		titled := strings.Replace(plain, strings.Repeat("─", 53)+" some-session ─", cutTitle, 1)
		titled = strings.Replace(titled, "\n❯", "\n"+emptyRow, 1)
		want, wantOK := liveFeedbackCard(newScreen(plain))
		got, ok := liveFeedbackCard(newScreen(titled))
		if !wantOK || !ok {
			t.Fatalf("tall=%v: card found plain=%v titled=%v", tall, wantOK, ok)
		}
		if got.composerFound != want.composerFound || got.answerable() != want.answerable() {
			t.Errorf("tall=%v: found=%v answerable=%v, want %v and %v", tall,
				got.composerFound, got.answerable(), want.composerFound, want.answerable())
		}
	}
}

// A scroll label's rule also carries the session's name, in the two measured
// shapes. Anything else that says "more" is still not a label.
func TestScrollLabelBesideASessionName(t *testing.T) {
	fill := strings.Repeat("─", 20)
	for _, tc := range []struct {
		line string
		ok   bool
	}{
		{"─── ↑ 14 more " + fill + " a made up name ─", true},
		{"─── ↑ 14 more  a long made up name that is cut… ─", true},
		{"─── ↑ 14 more rows ─", false},
		{"─── ↑ 14 more rows ──", false},
		{"─── ↓ 14 more  a name… ─", false},
		{"── ↑ 14 more  a name… and no rule at the end", false},
		{"─── ↑ 14 more  words with no rule rune at the end", false},
		{" ↑ 14 more  a line of prose about rules ─", false},
	} {
		if _, hidden, ok := composerScrollLabel(tc.line); ok != tc.ok || (ok && hidden != 14) {
			t.Errorf("composerScrollLabel(%q) hidden=%d ok=%v, want ok=%v", tc.line, hidden, ok, tc.ok)
		}
	}
}

// Redaction keeps what the classifier reads a title row by, and no word of it.
func TestRedactionKeepsATitleRowsShape(t *testing.T) {
	raw := titledScreen(cutTitle, emptyRow+"half a thought")
	red := RedactCapture(raw)
	if strings.Contains(red, "made up title") || strings.Contains(red, "thought") {
		t.Fatalf("words survived redaction: %q", red)
	}
	if RedactCapture(red) != red {
		t.Fatalf("not a fixed point: %q then %q", red, RedactCapture(red))
	}
	s := newScreen(red)
	if text, scan := composerText(s); scan != composerFound || text == "" {
		t.Fatalf("redacted screen reads scan=%v text=%q", scan, text)
	}
	scrolled := "─── ↑ 14 more  a long made up name that is cut… ─"
	if got := redactRuleLine(scrolled); strings.Contains(got, "made up") {
		t.Errorf("a scrolled box's name survived: %q", got)
	} else if _, _, ok := composerScrollLabel(got); !ok {
		t.Errorf("redacted label no longer parses: %q", got)
	}
}

// The closing rule of a titled box is kept as captured for its colour, unless
// it carries a hyperlink, whose address is not this repository's to publish.
func TestRedactionDropsAHyperlinkOnATitledBoxsClosingRule(t *testing.T) {
	rule := strings.Repeat("─", 80)
	raw := boxGrey + cutTitle + "\n" + plainInk + emptyRow + "\n" +
		boxGrey + "\x1b]8;;https://example.invalid/private\x1b\\" + rule + "\x1b]8;;\x1b\\\n" + plainInk + "  mode"
	if red := RedactCapture(raw); strings.Contains(red, "example.invalid") {
		t.Fatalf("an address survived redaction: %q", red)
	}
}

// The captured screen accepts input, and the same screen holding a draft
// refuses it.
func TestSendUnderALongTitle(t *testing.T) {
	for _, tc := range []struct {
		screen  string
		refused bool
	}{
		{"long-title-empty-composer", false},
		{"long-title-session-colour", false},
		{"long-title-unsent-draft", true},
		{"long-title-scrolled-draft", true},
		{"titled-composer-scrolled-draft", true},
	} {
		got, f, _ := sendCardSession(t, corpusScreen(t, tc.screen), "do the thing")
		if refused := got.Outcome == fleet.OutcomeRefused; refused != tc.refused {
			t.Errorf("%s: outcome %q (%s), want refused=%v", tc.screen, got.Outcome, got.Reason, tc.refused)
			continue
		}
		if tc.refused {
			nothingWritten(t, f)
			if !strings.Contains(got.Reason, "unsent input") {
				t.Errorf("%s: refused for %q, want the draft", tc.screen, got.Reason)
			}
		} else if len(f.pasteLog) != 1 || f.pasteLog[0] != "do the thing" {
			t.Errorf("%s: pasted %v", tc.screen, f.pasteLog)
		}
	}
}

// A rename of such a session reaches the runtime's own title, so the long name
// does not come back.
func TestSyncTitleUnderALongTitle(t *testing.T) {
	d, f, ref, recordOnSubmit, _ := titleSyncSession(t)
	f.captures["%1"] = corpusScreen(t, "long-title-empty-composer")
	req := withStartedAt(testCaller, startedAtFixture())
	const to = "alpha-renamed💬"
	if _, err := d.Rename(context.Background(), req, ref, to); err != nil {
		t.Fatalf("rename: %v", err)
	}
	recordOnSubmit(localCommandEcho("rename", to))
	recordOnSubmit(localCommandResult("rename", to))
	recordOnSubmit(map[string]any{"type": "custom-title", "customTitle": to})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	got := d.SyncTitle(ctx, req, fleet.SessionRef{Machine: "testbox", ID: to})
	if got.Status != fleet.TitleSynced {
		t.Fatalf("status = %s, evidence = %q, want synced", got.Status, got.Evidence)
	}
	if len(f.pasteLog) != 1 || f.pasteLog[0] != "/rename "+to {
		t.Fatalf("pasted %v, want the rename command", f.pasteLog)
	}
}
