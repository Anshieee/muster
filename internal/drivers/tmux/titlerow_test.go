package tmux

import (
	"context"
	"os"
	"reflect"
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

// muster#799: the runtime draws the title row under a dialog too, as the last row
// of the pane. The dialogs below are 2.1.358's at 80 columns, against a stub
// model, with their paint; under is the title row, or "" for an untitled session,
// which draws nothing there. A corpus case cannot hold the titled ones:
// redaction drops the title's words.

const (
	dialogBlue = "\x1b[38;5;153m"
	hintGrey   = "\x1b[38;5;248m"

	titleOpensAHighlight = boxGrey + " ❯ 1. a made up title that is quite long so that it runs past the whole width… ─"
	titleOpensAThird     = boxGrey + " 3. a made up title that is quite long so that it runs past the whole width o… ─"
	titleOpensAFourth    = boxGrey + " 4. a made up title that is quite long so that it runs past the whole width o… ─"
	titleQuotesAFooter   = boxGrey + " a made up title about Tab to amend and how it runs past the whole width of… ─"
	titleQuotesACount    = boxGrey + " the agent will automatically deny this request in 1:00 and then some more… ─"
)

var titlesUnderADialog = map[string]string{
	"opens a highlighted option": titleOpensAHighlight,
	"opens a third option":       titleOpensAThird,
	"opens a fourth option":      titleOpensAFourth,
	"quotes a footer":            titleQuotesAFooter,
	"quotes a countdown":         titleQuotesACount,
	"leaves one rule rune":       boxGrey + "─ ❯ 1. a made up title that leaves one rule rune on the left of this row here ─",
	"no colour at all":           stripEscapes(titleOpensAFourth),
	"a short title":              boxGrey + strings.Repeat("─", 64) + " short made up ─",
	"a short title that quotes":  boxGrey + strings.Repeat("─", 66) + " Tab to amend ─",
}

func underDialog(body, under string) string {
	transcript := "\x1b[38;5;248m\x1b[48;5;236m❯ \x1b[38;5;231mplease do the sample task\x1b[39m\x1b[49m\n\n"
	rows := transcript + dialogBlue + strings.Repeat("─", 80) + "\n" + body
	if under != "" {
		rows += under + "\n"
	}
	return rows
}

// threeOptionPermission is a Bash permission dialog.
const threeOptionPermission = " \x1b[1m" + dialogBlue + "Bash command\x1b[0m\n" +
	" Create a sample file\n" +
	"\x1b[38;5;239m╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n" +
	"\x1b[39m touch made-up-marker.txt\n" +
	"\x1b[38;5;239m╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n" +
	"\x1b[39m Do you want to proceed?\n" +
	" " + dialogBlue + "❯\x1b[39m " + hintGrey + "1. " + dialogBlue + "Yes\x1b[39m\n" +
	"   " + hintGrey + "2. \x1b[39mYes, and don't ask again for touch commands\n" +
	"   " + hintGrey + "3. \x1b[39mNo\n\n" +
	" " + hintGrey + "tab to amend · esc to cancel\x1b[39m\n"

// twoOptionPermission is the dialog a rule that says to ask raises.
const twoOptionPermission = " \x1b[1m" + dialogBlue + "Bash command\x1b[0m\n" +
	" touch made-up-marker.txt\n" +
	" Rule Bash(touch:*) from command line arguments says to ask.\n\n" +
	" Do you want to proceed?\n" +
	" " + dialogBlue + "❯\x1b[39m " + hintGrey + "1. " + dialogBlue + "Yes\x1b[39m\n" +
	"   " + hintGrey + "2. \x1b[39mNo\n\n" +
	" " + hintGrey + "tab to amend · esc to cancel\x1b[39m\n"

const questionCard = "  Ask · Colour\n\n" +
	"  Which sample colour should it use?\n" +
	"  " + dialogBlue + "❯\x1b[39m " + hintGrey + "1. " + dialogBlue + "Teal\x1b[39m\n" +
	"       " + hintGrey + "the first sample colour\x1b[39m\n" +
	"    " + hintGrey + "2.\x1b[39m Amber\n" +
	"       " + hintGrey + "the second sample colour\x1b[39m\n" +
	"    " + hintGrey + "3.\x1b[39m Plum\n" +
	"       " + hintGrey + "the third sample colour\x1b[39m\n" +
	"    " + hintGrey + "4. Type something else\x1b[39m\n\n" +
	"  " + hintGrey + "↑/↓ to navigate · enter to select · esc to cancel\x1b[39m\n"

// multiSelectCard's key hint carries none of the menu footers.
const multiSelectCard = "  Which sample sizes?\n\n" +
	"  ❯ 1. [ ] Small\n" +
	"           the small one\n" +
	"    2. [ ] Large\n" +
	"           the large one\n" +
	"    3. [ ] Type something else\n" +
	"       Next\n\n" +
	"  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel\n"

// reviewCard keeps blank rows between its hint and the title row.
const reviewCard = "  Colour:  Teal\n  Size:    Small\n\n" +
	"  ❯ 1. Submit answers\n    2. Cancel\n\n" +
	"  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel\n\n\n"

// amendLastCard closes with the other footer order, which no "· esc to cancel"
// ending covers.
const amendLastCard = " Do you want to proceed?\n ❯ 1. Yes\n   2. No\n\n Esc to cancel · Tab to amend\n"

// hintlessReviewCard is the review screen of a build that draws no hint there.
const hintlessReviewCard = "Ready to submit your answers?\n\n ❯ 1. Submit answers\n   2. Cancel\n\n"

func TestATitleUnderADialogIsNotPartOfIt(t *testing.T) {
	for dialog, body := range map[string]string{
		"three options": threeOptionPermission, "two options": twoOptionPermission,
		"question card": questionCard, "multi-select": multiSelectCard,
		"review": reviewCard, "review with no hint": hintlessReviewCard,
		"the other footer order": amendLastCard,
	} {
		want, wantShape := readPrompt(newScreen(underDialog(body, "")))
		if want == nil {
			t.Fatalf("%s: the untitled dialog is not read as a prompt", dialog)
		}
		wantState := classify(underDialog(body, ""), true)
		for name, title := range titlesUnderADialog {
			raw := underDialog(body, title)
			got, shape := readPrompt(newScreen(raw))
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(shape, wantShape) {
				t.Errorf("%s, title %s: prompt = %+v, want %+v", dialog, name, got, want)
			}
			if st := classify(raw, true); st.Status != wantState.Status || st.Evidence != wantState.Evidence {
				t.Errorf("%s, title %s: state = %s (%s), want %s (%s)",
					dialog, name, st.Status, st.Evidence, wantState.Status, wantState.Evidence)
			}
		}
	}
}

// What the dialogs must read as, so that the parity above is not parity with a
// misreading.
func TestPermissionDialogsUnderATitleKeepTheirKindAndOptions(t *testing.T) {
	for _, tc := range []struct {
		body, title string
		options     int
	}{
		{threeOptionPermission, titleOpensAHighlight, 3},
		{threeOptionPermission, titleOpensAFourth, 3},
		{twoOptionPermission, titleOpensAThird, 2},
	} {
		p, _ := readPrompt(newScreen(underDialog(tc.body, tc.title)))
		if p == nil || p.Kind != fleet.PromptToolPermission || len(p.Options) != tc.options || p.Selected != 1 {
			t.Errorf("title %q: prompt = %+v, want a tool permission with %d options", stripEscapes(tc.title), p, tc.options)
		}
	}
}

// Every screen in the corpus that reads as a prompt reads the same with a title
// row under it.
func TestNoCorpusPromptChangesUnderATitle(t *testing.T) {
	entries, err := os.ReadDir("testdata/corpus")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		raw := strings.TrimRight(corpusScreen(t, e.Name()), "\n")
		want, _ := readPrompt(newScreen(raw))
		if want == nil || want.Kind == fleet.PromptFeedbackReview {
			continue // no dialog on this screen
		}
		checked++
		// A capture that already has a title row under its dialog gets this one in
		// its place: the runtime draws one.
		rows := strings.Split(raw, "\n")
		if dialogTitleRow(strings.Split(stripEscapes(raw), "\n")) {
			rows = rows[:len(rows)-1]
		}
		got, _ := readPrompt(newScreen(strings.Join(rows, "\n") + "\n" + titleOpensAFourth + "\n"))
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: prompt = %+v, want %+v", e.Name(), got, want)
		}
	}
	if checked < 10 {
		t.Fatalf("checked %d corpus prompts, want the dialog cases", checked)
	}
}

// A row ending like a title is dropped only under a dialog: elsewhere it is the
// top of an input box, its closing rule or output, and dropping it would lose it.
func TestOnlyARowUnderADialogIsATitleToDrop(t *testing.T) {
	const hint = " tab to amend · esc to cancel"
	for name, raw := range map[string]string{
		"an input box cut off under its title":                  "  transcript line\n\n" + cutTitle,
		"a title row under an option list in the transcript":    "  1. one\n  2. two\n\n" + cutTitle,
		"a box's closing rule under a draft that quotes a hint": cutTitle + "\n" + emptyRow + "press · esc to cancel\n" + strings.Repeat("─", 80),
		"words under a hint that only end like a title":         hint + "\nsome output ─",
		"a hint and then a row that ends otherwise":             hint + "\n a row with no rule rune",
	} {
		if dialogTitleRow(strings.Split(raw, "\n")) {
			t.Errorf("%s: read as a title under a dialog", name)
		}
	}
}

// A corpus case of a titled dialog keeps the shape and loses the words.
func TestRedactionKeepsATitleUnderADialogOutOfTheDialog(t *testing.T) {
	for _, body := range []string{threeOptionPermission, multiSelectCard, reviewCard} {
		for _, title := range []string{titleOpensAFourth, titleOpensAHighlight} {
			raw := underDialog(body, title)
			red := RedactCapture(raw)
			if strings.Contains(red, "made up title") {
				t.Errorf("the title's words survived:\n%s", red)
			}
			want, _ := readPrompt(newScreen(RedactCapture(underDialog(body, ""))))
			got, _ := readPrompt(newScreen(red))
			if want == nil || !reflect.DeepEqual(got, want) {
				t.Errorf("redacted prompt = %+v, want %+v\n%s", got, want, red)
			}
			if again := RedactCapture(red); again != red {
				t.Errorf("redaction is not a fixed point:\n%s\n---\n%s", red, again)
			}
		}
	}
}

// Dialogs at widths that wrap their key hint, as 2.1.358 painted them; the
// plan's file name and the working directory are replaced. Each is the screen
// from the dialog's opening rows to the row above the title.
const planApproval50 = "  \x1b[38;5;153m──────────────────────────────────────────────\x1b[39m\n" +
	"   Would you like to proceed?\n" +
	"\n" +
	"   \x1b[38;5;153m❯\x1b[39m \x1b[38;5;248m1. \x1b[38;5;153mYes, and use auto mode\x1b[39m\n" +
	"     \x1b[38;5;248m2. \x1b[39mYes, manually approve edits\n" +
	"     \x1b[38;5;248m3. Tell Claude what to change\x1b[39m\n" +
	"        \x1b[38;5;248mshift+tab to approve with this feedback\x1b[39m\n" +
	"\n" +
	"   \x1b[38;5;248mctrl+g to edit in Vim · …a-plan.md · esc \x1b[39m\n" +
	"   \x1b[38;5;248mto cancel\x1b[39m\n"

const planApproval44 = "  \x1b[38;5;153m────────────────────────────────────────\x1b[39m\n" +
	"   Would you like to proceed?\n" +
	"\n" +
	"   \x1b[38;5;153m❯\x1b[39m \x1b[38;5;248m1. \x1b[38;5;153mYes, and use auto mode\x1b[39m\n" +
	"     \x1b[38;5;248m2. \x1b[39mYes, manually approve edits\n" +
	"     \x1b[38;5;248m3. Tell Claude what to change\x1b[39m\n" +
	"        \x1b[38;5;248mshift+tab to approve with this \x1b[39m\n" +
	"        \x1b[38;5;248mfeedback\x1b[39m\n" +
	"\n" +
	"   \x1b[38;5;248mctrl+g to edit in Vim · …a-plan.md ·\x1b[39m\n" +
	"   \x1b[38;5;248mesc to cancel\x1b[39m\n"

const planApproval28 = "  \x1b[38;5;153m────────────────────────\x1b[39m\n" +
	"   Would you like to\n" +
	"   proceed?\n" +
	"\n" +
	"   \x1b[38;5;153m❯\x1b[39m \x1b[38;5;248m1. \x1b[38;5;153mYes, and use auto\x1b[39m\n" +
	"        \x1b[38;5;153mmode\x1b[39m\n" +
	"     \x1b[38;5;248m2. \x1b[39mYes, manually\n" +
	"        approve edits\n" +
	"     \x1b[38;5;248m3. Tell Claude what \x1b[39m\n" +
	"        \x1b[38;5;248mto change\x1b[39m\n" +
	"        \x1b[38;5;248mshift+tab to \x1b[39m\n" +
	"        \x1b[38;5;248mapprove with this\x1b[39m\n" +
	"        \x1b[38;5;248mfeedback\x1b[39m\n" +
	"\n" +
	"   \x1b[38;5;248mctrl+g to edit in Vim \x1b[39m\n" +
	"   \x1b[38;5;248m· …a-plan.md · esc \x1b[39m\n" +
	"   \x1b[38;5;248mto cancel\x1b[39m\n"

const bashPermission28 = "\x1b[38;5;153m────────────────────────────\n" +
	"\x1b[39m \x1b[1m\x1b[38;5;153mBash command\x1b[0m\n" +
	" \x1b[38;5;248mCreate a sample file\x1b[39m\n" +
	"\n" +
	"\x1b[38;5;239m╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n" +
	"\x1b[39m touch made-up-marker.txt\n" +
	"\x1b[38;5;239m╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n" +
	"\n" +
	"\x1b[39m Do you want to proceed?\n" +
	" \x1b[38;5;153m❯\x1b[39m \x1b[38;5;248m1. \x1b[38;5;153mYes\x1b[39m\n" +
	"   \x1b[38;5;248m2. \x1b[39mYes, and always allow\n" +
	"      access to \x1b[1m/tmp/made-up-\x1b[0m\n" +
	"      \x1b[1msample-dir/w\x1b[0m from\n" +
	"      this project\n" +
	"   \x1b[38;5;248m3. \x1b[39mYes, and switch to\n" +
	"      auto mode\x1b[38;5;248m · auto mode\x1b[39m\n" +
	"      \x1b[38;5;248mhandles these \x1b[39m\n" +
	"      \x1b[38;5;248mprompts for you\x1b[39m\n" +
	"   \x1b[38;5;248m4. \x1b[39mNo\n" +
	"\n" +
	" \x1b[38;5;248mtab to amend · esc to \x1b[39m\n" +
	" \x1b[38;5;248mcancel\x1b[39m\n"

const hookFlaggedWrite44 = "\x1b[38;5;239m╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\n" +
	"\n" +
	"\x1b[39m Do you want to create \x1b[1msample.txt\x1b[0m?\n" +
	" \x1b[38;5;153m❯\x1b[39m \x1b[38;5;248m1. \x1b[38;5;153mYes\x1b[39m\n" +
	"   \x1b[38;5;248m2. \x1b[39mYes, and switch to \x1b[1maccept edits \x1b[0m\n" +
	"      \x1b[1m(auto-approve file edits and common \x1b[0m\n" +
	"      \x1b[1mfile commands)\x1b[0m for this session\n" +
	"      \x1b[1m(shift+tab)\x1b[0m\n" +
	"   \x1b[38;5;248m3. \x1b[39mNo\n" +
	"\x1b[38;5;220m ↑ 92 more lines\x1b[38;5;248m · \x1b[38;5;220mflagged by a hook \x1b[39m\n" +
	" \x1b[38;5;248mtab to amend · esc to cancel\x1b[39m\n"

// The longer hint a hook-flagged write shows while background agents run (the
// corpus holds it on one row), wrapped by hand at two places a narrow pane can
// break it: this part is not a recording.
func hookFlaggedLongHint(firstRow, secondRow string) string {
	return hookFlaggedWrite44[:strings.LastIndex(hookFlaggedWrite44, " \x1b[38;5;248mtab to amend")] +
		" " + firstRow + "\n " + secondRow + "\n"
}

// A narrow pane wraps the key hint, and the title row still sits under it
// (muster#799).
func TestATitleUnderAWrappedKeyHintIsNotPartOfTheDialog(t *testing.T) {
	for dialog, body := range map[string]string{
		"plan approval, 50 columns": planApproval50, "plan approval, 44": planApproval44,
		"plan approval, 28": planApproval28, "bash permission, 28": bashPermission28,
		"hook-flagged write, 44": hookFlaggedWrite44,
		"long hint, broken in its last words": hookFlaggedLongHint(
			"Tab to amend · ctrl+x ctrl+k twice to stop background agents · Esc to", "cancel"),
		"long hint, broken before them": hookFlaggedLongHint(
			"Tab to amend · ctrl+x ctrl+k twice to stop", "background agents · Esc to cancel"),
	} {
		want, wantShape := readPrompt(newScreen(body))
		if want == nil {
			t.Errorf("%s: the untitled dialog is not read as a prompt", dialog)
			continue
		}
		wantState := classify(body, true)
		redacted, _ := readPrompt(newScreen(RedactCapture(body)))
		for name, title := range titlesUnderADialog {
			raw := body + title + "\n"
			got, shape := readPrompt(newScreen(raw))
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(shape, wantShape) {
				t.Errorf("%s, title %s: prompt = %+v, want %+v", dialog, name, got, want)
			}
			if st := classify(raw, true); st.Status != wantState.Status || st.Evidence != wantState.Evidence {
				t.Errorf("%s, title %s: state = %s (%s), want %s (%s)",
					dialog, name, st.Status, st.Evidence, wantState.Status, wantState.Evidence)
			}
			red := RedactCapture(raw)
			if strings.Contains(red, "made up title") || strings.Contains(red, "a-plan.md") {
				t.Errorf("%s, title %s: the title's words or the file's name survived:\n%s", dialog, name, red)
			}
			if again := RedactCapture(red); again != red {
				t.Errorf("%s, title %s: redaction is not a fixed point:\n%s\n---\n%s", dialog, name, red, again)
			}
			if p, _ := readPrompt(newScreen(red)); !reflect.DeepEqual(p, redacted) {
				t.Errorf("%s, title %s: redacted prompt = %+v, want %+v\n%s", dialog, name, p, redacted, red)
			}
		}
	}
}
