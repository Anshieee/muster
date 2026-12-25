package tmux

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster#837: the permission dialog after Tab, and the plan approval dialog,
// have rows that take typed text and are not question cards.

// The escapes are the ones captured from the runtime (2.1.358, dark theme).
const (
	tdAccent = "\x1b[38;2;177;185;249m"
	tdGrey   = "\x1b[38;2;168;168;168m"
	tdPlain  = "\x1b[39m"
)

// textDialog models either dialog as measured: a highlighted text row takes
// every character key, Up leaves it (wrapping from the first row to the last),
// and Enter or a digit answers.
type textDialog struct {
	plan   bool
	sel    int
	field  [5]bool   // which rows (1-based) are text fields
	typed  [5]string // what each holds
	closed bool
	// picked is the option that answered, 0 for a cancel; words is what the
	// model was handed with it.
	picked  int
	words   string
	swallow map[string]int
}

func permDialog(sel int, fields ...int) *textDialog {
	g := &textDialog{sel: sel, swallow: map[string]int{}}
	for _, f := range fields {
		g.field[f] = true
	}
	return g
}

func planDialog(sel int) *textDialog {
	g := &textDialog{plan: true, sel: sel, swallow: map[string]int{}}
	g.field[3] = true
	return g
}

func (g *textDialog) labels() []string {
	if g.plan {
		return []string{"Yes, and use auto mode", "Yes, manually approve edits", "Tell Claude what to change"}
	}
	return []string{"Yes", "Yes, and switch to auto mode", "Yes, and allow it here", "No"}
}

func (g *textDialog) paste(string) {}

func (g *textDialog) answer(n int) {
	g.closed, g.picked = true, n
	switch {
	case g.plan:
		g.words = g.typed[3] // the words go along with any answer
	case g.field[n]:
		g.words = g.typed[n]
	}
}

func (g *textDialog) press(key string) {
	if g.closed {
		return
	}
	if g.swallow[key] > 0 {
		g.swallow[key]--
		return
	}
	n := len(g.labels())
	switch key {
	case "Up":
		g.sel = (g.sel+n-2)%n + 1
		return
	case "Escape":
		g.closed = true
		return
	case "C-m":
		g.answer(g.sel)
		return
	case "Space":
		key = " "
	}
	if g.field[g.sel] {
		g.typed[g.sel] += key
		return
	}
	d, err := strconv.Atoi(key)
	switch {
	case err != nil || d < 1 || d > n:
	case g.plan && d == 3 && g.typed[3] == "":
		g.sel = 3 // an empty text row is only highlighted
	default:
		g.answer(d)
	}
}

// row draws option n. A highlighted field carries the one-cell cursor, over the
// first letter of its placeholder or after the last word.
func (g *textDialog) row(n int) string {
	label, typed := g.labels()[n-1], g.typed[n]
	head := "   " + tdGrey + strconv.Itoa(n) + ". " + tdPlain
	if g.sel == n {
		head = " " + tdAccent + "❯" + tdPlain + " " + tdGrey + strconv.Itoa(n) + ". " + tdAccent
	}
	lead := ""
	if g.field[n] && !g.plan {
		lead = label + ", "
		label = "and tell Claude what to do next"
	}
	switch {
	case g.field[n] && g.sel == n && typed == "":
		return head + lead + "\x1b[7m" + tdPlain + label[:1] + "\x1b[0;2m" + label[1:] + "\x1b[0m"
	case g.field[n] && g.sel == n:
		// A long text wraps, and the cursor follows onto the last row.
		return head + lead + tdPlain + strings.ReplaceAll(typed, "\n", "\n           ") + "\x1b[7m \x1b[0m"
	case g.field[n] && typed != "":
		return head + lead + strings.ReplaceAll(typed, "\n", "\n           ")
	case g.field[n] && !g.plan:
		return head + g.labels()[n-1]
	}
	return head + label + tdPlain
}

func (g *textDialog) screen() string {
	if g.closed {
		return "  transcript line\n● done.\n\n" + rule + "\n❯ \n" + rule + "\n  ? for shortcuts"
	}
	var b strings.Builder
	b.WriteString("  transcript line\n" + rule + "\n")
	footer := "tab to amend · esc to cancel"
	if g.plan {
		b.WriteString("   Would you like to proceed?\n")
		footer = "ctrl+g to edit in Vim · ~/plans/a-plan.md · esc to cancel"
	} else {
		b.WriteString(" Bash command\n touch probe-ran\n Do you want to proceed?\n")
		if g.field[g.sel] || (g.sel != 1 && g.sel != len(g.labels())) {
			footer = "esc to cancel"
		}
	}
	for n := range g.labels() {
		b.WriteString(g.row(n+1) + "\n")
	}
	if g.plan {
		b.WriteString("        " + tdGrey + planNotesHint + tdPlain + "\n")
	}
	b.WriteString("\n " + tdGrey + footer + tdPlain)
	return b.String()
}

// textRowCases is each dialog with the highlight on its text row, and another
// option a caller may choose from there.
var textRowCases = []struct {
	name       string
	mk         func() *textDialog
	row, other int
}{
	{"permission, Yes row", func() *textDialog { return permDialog(1, 1) }, 1, 4},
	{"permission, No row", func() *textDialog { return permDialog(4, 4) }, 4, 1},
	{"plan", func() *textDialog { return planDialog(3) }, 3, 2},
}

func forEachTextRow(t *testing.T, fn func(t *testing.T, g *textDialog, row, other int, words string)) {
	t.Helper()
	for _, c := range textRowCases {
		for name, words := range map[string]string{"empty": "", "filled": "half typed", "wrapped": "half typed\nand more"} {
			t.Run(c.name+", "+name, func(t *testing.T) {
				g := c.mk()
				g.typed[c.row] = words
				fn(t, g, c.row, c.other, words)
			})
		}
	}
}

func noWordsIn(t *testing.T, got fleet.DeliveryReceipt) {
	t.Helper()
	if strings.Contains(got.Reason, "half typed") || strings.Contains(got.Reason, "and more") {
		t.Errorf("the receipt repeats the row: %q", got.Reason)
	}
}

func TestChoiceOnADialogTextRowTypesNoDigit(t *testing.T) {
	forEachTextRow(t, func(t *testing.T, g *textDialog, row, other int, words string) {
		f, d := armFreeText(t, g)

		got := respondWithNonce(t, d, f, other)
		if got.Outcome != fleet.OutcomeSubmitted || !strings.Contains(got.Reason, "off the text field") {
			t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
		}
		if want := fmt.Sprintf("[Up %d]", other); fmt.Sprint(sendCalls(f)) != want {
			t.Errorf("key sends = %v, want %s", sendCalls(f), want)
		}
		if g.picked != other || g.typed[row] != words {
			t.Errorf("picked = %d, row = %q", g.picked, g.typed[row])
		}
		noWordsIn(t, got)
	})
}

func TestChoiceNamingTheTextRowAnswersItOrRefuses(t *testing.T) {
	forEachTextRow(t, func(t *testing.T, g *textDialog, row, _ int, words string) {
		f, d := armFreeText(t, g)

		got := respondWithNonce(t, d, f, row)
		noWordsIn(t, got)
		if g.typed[row] != words {
			t.Errorf("the row changed: %q", g.typed[row])
		}
		if g.plan && words == "" {
			if got.Outcome != fleet.OutcomeRefused || len(sendCalls(f)) != 0 {
				t.Fatalf("respond = %q (%s), keys %v", got.Outcome, got.Reason, sendCalls(f))
			}
			return
		}
		if got.Outcome != fleet.OutcomeSubmitted || g.picked != row || g.words != words {
			t.Fatalf("respond = %q (%s), picked %d, words %q", got.Outcome, got.Reason, g.picked, g.words)
		}
	})
}

func TestAcceptingADialogTextRowIsRefused(t *testing.T) {
	forEachTextRow(t, func(t *testing.T, g *textDialog, row, _ int, words string) {
		f, d := armFreeText(t, g)

		got := respondWithNonce(t, d, f, 0)
		if got.Outcome != fleet.OutcomeRefused || len(sendCalls(f)) != 0 {
			t.Fatalf("respond = %q (%s), keys %v", got.Outcome, got.Reason, sendCalls(f))
		}
		if g.closed || g.typed[row] != words {
			t.Errorf("closed = %v, row = %q", g.closed, g.typed[row])
		}
		noWordsIn(t, got)
	})
}

func TestTheEmptyPlanTextRowIsRefusedFromAnotherRow(t *testing.T) {
	g := planDialog(1)
	f, d := armFreeText(t, g)

	got := respondWithNonce(t, d, f, 3)
	if got.Outcome != fleet.OutcomeRefused || len(sendCalls(f)) != 0 {
		t.Fatalf("respond = %q (%s), keys %v", got.Outcome, got.Reason, sendCalls(f))
	}
}

// Once the highlight is elsewhere a filled row looks like any other option, and
// the receipt still must not quote what a person typed.
func TestAReceiptNeverQuotesAFilledRowTheHighlightLeft(t *testing.T) {
	cases := map[string]struct {
		g      *textDialog
		choice int
		word   string
	}{
		"Yes row": {permDialog(4, 1), 1, "(Yes)"},
		"No row":  {permDialog(1, 4), 4, "(No)"},
		"plan":    {planDialog(1), 3, "(the text already in the text row)"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			row := c.choice
			c.g.typed[row] = "half typed"
			f, d := armFreeText(t, c.g)

			got := respondWithNonce(t, d, f, c.choice)
			if got.Outcome != fleet.OutcomeSubmitted || !strings.Contains(got.Reason, c.word) {
				t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
			}
			noWordsIn(t, got)
		})
	}
}

// Both rows of a permission dialog can be fields, so one Up may land on the
// other one.
func TestChoiceWalksPastASecondTextRow(t *testing.T) {
	g := permDialog(1, 1, 4)
	g.typed[1], g.typed[4] = "half typed", "other words"
	f, d := armFreeText(t, g)

	got := respondWithNonce(t, d, f, 2)
	if got.Outcome != fleet.OutcomeSubmitted || g.picked != 2 || g.words != "" {
		t.Fatalf("respond = %q (%s), picked %d", got.Outcome, got.Reason, g.picked)
	}
	if want := "[Up Up 2]"; fmt.Sprint(sendCalls(f)) != want {
		t.Errorf("key sends = %v, want %s", sendCalls(f), want)
	}
}

func TestNoDigitIsSentWhenUpDidNotLeaveADialogTextRow(t *testing.T) {
	g := planDialog(3)
	g.swallow["Up"] = 1
	f, d := armFreeText(t, g)

	got := respondWithNonce(t, d, f, 2)
	if got.Outcome != fleet.OutcomeUnknown || g.closed {
		t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
	}
	if want := "[Up]"; fmt.Sprint(sendCalls(f)) != want {
		t.Errorf("key sends = %v, want %s", sendCalls(f), want)
	}
}

func TestCancelFromADialogTextRowIsOneEscape(t *testing.T) {
	g := permDialog(1, 1)
	g.typed[1] = "half typed"
	f, d := armFreeText(t, g)

	got, err := d.Respond(t.Context(), testCaller,
		fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, fleet.Response{Cancel: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := "[Escape]"; fmt.Sprint(sendCalls(f)) != want || got.Outcome != fleet.OutcomeSubmitted {
		t.Errorf("respond = %q (%s), keys %v", got.Outcome, got.Reason, sendCalls(f))
	}
	noWordsIn(t, got)
}

func TestOnlyAOneCellReverseRunIsACursor(t *testing.T) {
	cases := map[string]bool{
		"3. \x1b[7m\x1b[39mT\x1b[0;2mell Claude what to change\x1b[0m": true,
		"3. \x1b[39mhalf typed\x1b[7m \x1b[0m":                         true,
		"   nineteen twenty\x1b[7m":                                    true, // the cell is trimmed
		"3. 日本\x1b[7m語\x1b[27m":                                        true,
		"\x1b[7m❯ 1. Yes, painted whole\x1b[0m":                        false,
		"\x1b[38;5;7m1. Yes\x1b[39m":                                   false, // colour 7, not reverse
		"\x1b[38;2;7;7;7m1. Yes\x1b[39m":                               false,
		"1. Yes":                                                       false,
	}
	got := []string{}
	for raw, want := range cases {
		if drawsCursor(raw) != want {
			got = append(got, fmt.Sprintf("%q: want %v", raw, want))
		}
	}
	slices.Sort(got)
	if len(got) > 0 {
		t.Error(strings.Join(got, "\n"))
	}
}
