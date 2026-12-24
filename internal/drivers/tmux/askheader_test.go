package tmux

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// fakeAsk models the second question-card design as measured live for
// muster#822 (builds 2.1.352 to 2.1.358 against a stub model):
//
//   - the header is `Ask · <name>` for one question, `Ask  <tabs>  Submit` for
//     several, the current tab painted and an answered one ticked;
//   - there is no chat row; a multi-select question's boxes are closed by an
//     unnumbered Submit row, or Next inside a tabbed dialog;
//   - on a lone multi-select question, Right from a box only puts the highlight
//     on the Submit row, and Enter there hands the question in: there is no
//     review screen;
//   - inside a tabbed dialog Right moves to the next tab, and the review screen
//     has no "Ready to submit your answers?" line;
//   - with the highlight on the free-text row, a digit is typed into the field
//     and the hint reads "enter to confirm" (multi) or "enter to submit".
type fakeAsk struct {
	qs        []askQuestion
	cur       int // the question on screen; len(qs) = the review screen
	sel       int // 1..n options, n+1 free text, n+2 the Submit row
	submitted bool
	swallow   map[string]int
	// above is transcript drawn over the dialog's rule.
	above string
}

type askQuestion struct {
	name, question string
	multi          bool
	options        []string
	ticks          []bool // one per option, plus the free-text row
	typed          string
	choice         int // a single question's answer, 1-based
}

func multiQ(name string, opts ...string) askQuestion {
	return askQuestion{name: name, question: "Which " + name + "?", multi: true,
		options: opts, ticks: make([]bool, len(opts)+1)}
}

func singleQ(name string, opts ...string) askQuestion {
	return askQuestion{name: name, question: "Which " + name + "?", options: opts, ticks: make([]bool, len(opts)+1)}
}

func newFakeAsk(qs ...askQuestion) *fakeAsk {
	return &fakeAsk{qs: qs, sel: 1, swallow: map[string]int{}}
}

func (g *fakeAsk) advance() {
	g.cur++
	g.sel = 1
	if len(g.qs) == 1 {
		g.submitted = true
	}
}

func (g *fakeAsk) paste(text string) {
	if g.submitted || g.cur >= len(g.qs) || g.sel != len(g.qs[g.cur].options)+1 {
		return
	}
	g.qs[g.cur].typed = text
	g.qs[g.cur].ticks[len(g.qs[g.cur].options)] = true
}

func (g *fakeAsk) press(key string) {
	if g.swallow[key] > 0 {
		g.swallow[key]--
		return
	}
	if g.submitted {
		return
	}
	if g.cur >= len(g.qs) {
		g.submitted = key == "1"
		return
	}
	q := &g.qs[g.cur]
	n := len(q.options)
	digit := len(key) == 1 && key[0] >= '1' && key[0] <= '9'
	switch {
	case digit && g.sel == n+1:
		q.typed += key
	case digit && g.sel == n+2:
		// muster#829: a digit does nothing on the Submit row
	case key == "Space" && g.sel == n+1:
		q.typed += " "
	case digit && q.multi:
		if i := int(key[0] - '0'); i <= n+1 {
			q.ticks[i-1] = !q.ticks[i-1]
		}
	case digit:
		if i := int(key[0] - '0'); i == n+1 && q.typed != "" {
			g.advance() // muster#829: a filled row's digit hands its text in
		} else if i == n+1 {
			g.sel = i
		} else if i <= n {
			q.choice = i
			g.advance()
		}
	case key == "Up" && g.sel > 1:
		g.sel--
	case key == "Down" && (g.sel <= n || (q.multi && g.sel == n+1)):
		g.sel++
	case key == "Right" && q.multi && g.sel <= n:
		if len(g.qs) == 1 {
			g.sel = n + 2
		} else {
			g.advance()
		}
	case key == "C-m" && q.multi && g.sel == n+2:
		g.advance()
	case key == "C-m" && !q.multi && g.sel == n+1 && q.typed != "":
		g.advance()
	}
}

// answered is what the model is handed for question i.
func (g *fakeAsk) answered(i int) []string {
	q := g.qs[i]
	var out []string
	if !q.multi {
		if q.choice > 0 {
			return []string{q.options[q.choice-1]}
		}
		return []string{q.typed}
	}
	for j, o := range q.options {
		if q.ticks[j] {
			out = append(out, o)
		}
	}
	if q.ticks[len(q.options)] {
		out = append(out, q.typed)
	}
	return out
}

func (g *fakeAsk) header() string {
	if len(g.qs) == 1 {
		return "  \x1b[1mAsk\x1b[0m · " + g.qs[0].name
	}
	row := "  \x1b[1mAsk\x1b[0m"
	tab := func(text string, current bool) {
		if current {
			row += " \x1b[1;7m " + text + " \x1b[0m"
		} else {
			row += "  " + text + " "
		}
	}
	for i, q := range g.qs {
		text := q.name
		if i < g.cur || q.choice > 0 || slices.Contains(q.ticks, true) {
			text += " ✔"
		}
		tab(text, i == g.cur)
	}
	tab("Submit", g.cur == len(g.qs))
	return row
}

func (g *fakeAsk) screen() string {
	if g.submitted {
		return idleFixtureFor("answered")
	}
	var b strings.Builder
	b.WriteString(g.above + "  transcript line\n" + rule + "\n" + g.header() + "\n\n")
	mark := func(row int) string {
		if row == g.sel {
			return "  ❯ "
		}
		return "    "
	}
	keys := "  ↑/↓ to navigate · "
	if len(g.qs) > 1 {
		keys += "←/→ to switch · "
	}
	if g.cur >= len(g.qs) {
		for i, q := range g.qs {
			fmt.Fprintf(&b, "  %s:   %s\n", q.name, strings.Join(g.answered(i), ", "))
		}
		fmt.Fprintf(&b, "\n  ❯ 1. %s\n    2. %s\n\n%senter to select · esc to cancel",
			reviewOptions[0], reviewOptions[1], keys)
		return b.String()
	}
	q := g.qs[g.cur]
	n := len(q.options)
	b.WriteString("  " + q.question + "\n")
	box := func(i int) string {
		switch {
		case !q.multi:
			return ""
		case q.ticks[i]:
			return "[✔] "
		}
		return "[ ] "
	}
	for i, o := range q.options {
		fmt.Fprintf(&b, "%s%d. %s%s\n           about %s\n", mark(i+1), i+1, box(i), o, o)
	}
	free := q.typed
	if free == "" {
		free = "Type something else"
	}
	fmt.Fprintf(&b, "%s%d. %s%s\n", mark(n+1), n+1, box(n), free)
	if q.multi {
		closing := "Submit"
		if len(g.qs) > 1 {
			closing = "Next"
		}
		fmt.Fprintf(&b, "%s   %s\n", mark(n+2), closing)
	}
	hint := "space to toggle"
	switch {
	case !q.multi && g.sel == n+1:
		hint = "enter to submit · ctrl+g to edit in Vim"
	case !q.multi:
		hint = "enter to select"
	case g.sel == n+1:
		hint = "enter to confirm · ctrl+g to edit in Vim"
	case g.sel == n+2:
		hint = "enter to confirm"
	}
	fmt.Fprintf(&b, "\n%s%s · esc to cancel", keys, hint)
	return b.String()
}

func armAsk(g *fakeAsk) (*fakeMux, *Driver) {
	f := twoSessions()
	armDialog(f, "%1", g)
	return f, newTestDriver(f)
}

func askPrompt(t *testing.T, g *fakeAsk) *fleet.SessionPrompt {
	t.Helper()
	p := parsePrompt(newScreen(g.screen()))
	if p == nil {
		t.Fatalf("not recognised as a prompt:\n%s", g.screen())
	}
	return p
}

func TestAskCardIsReadWithItsOwnChoices(t *testing.T) {
	g := newFakeAsk(multiQ("size", "Small", "Large"))
	p := askPrompt(t, g)
	if !p.MultiSelect || !p.FreeText || p.Question != "Which size?" {
		t.Fatalf("prompt = %+v", p)
	}
	if got := multiSelectBoxes(p, true); got != 2 {
		t.Errorf("boxes = %d, want the question's own 2", got)
	}
	if d := p.OptionDetails[2].Description; d != "" {
		t.Errorf("the Submit row was read as a description: %q", d)
	}

	// The highlight on the free-text row and on the Submit row are still this
	// card.
	for _, sel := range []int{3, 4} {
		g.sel = sel
		if q := askPrompt(t, g); !q.MultiSelect || !q.FreeText {
			t.Errorf("highlight on row %d: prompt = %+v", sel, q)
		}
	}
}

// A numbered list in the transcript above the dialog used to be read on into
// the card, which lost the header and with it multiSelect.
func TestAskCardUnderANumberedTranscriptKeepsItsHeader(t *testing.T) {
	g := newFakeAsk(multiQ("size", "Small", "Large"))
	g.above = "❯ 1. first thing\n  2. second thing\n  3. third thing\n  4. fourth thing\n"
	p := askPrompt(t, g)
	if !p.MultiSelect || len(p.Options) != 3 || p.Question != "Which size?" {
		t.Fatalf("prompt = %+v", p)
	}
}

// Each part of the shape alone is something a transcript can hold.
func TestAskCardIsNotGuessed(t *testing.T) {
	g := newFakeAsk(multiQ("size", "Small", "Large"))
	whole := g.screen()
	for name, screen := range map[string]string{
		"no rule above the header": strings.Replace(whole, rule+"\n", "", 1),
		"no header":                strings.Replace(whole, g.header()+"\n", "", 1),
		"no closing row":           strings.Replace(whole, "       Submit\n", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if p := parsePrompt(newScreen(screen)); p != nil && p.MultiSelect {
				t.Fatalf("read as multi-select: %q", p.Options)
			}
		})
	}
}

func TestAskChoicesOnALoneQuestionHandItIn(t *testing.T) {
	g := newFakeAsk(multiQ("size", "Small", "Large"))
	f, d := armAsk(g)

	got := respondChoices(t, d, f, currentNonce(t, f), 2)
	if got.Outcome != fleet.OutcomeSubmitted || !strings.Contains(got.Reason, "handed the question in") {
		t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
	}
	if want := "[2 Right C-m]"; fmt.Sprint(sendCalls(f)) != want {
		t.Errorf("key sends = %v, want %s", sendCalls(f), want)
	}
	if !g.submitted || fmt.Sprint(g.answered(0)) != "[Large]" {
		t.Errorf("submitted = %v, answered = %v", g.submitted, g.answered(0))
	}
}

func TestAskTextAndChoicesOnALoneQuestion(t *testing.T) {
	g := newFakeAsk(multiQ("size", "Small", "Large"))
	_, d := armAsk(g)

	got := respondText(t, d, askPrompt(t, g).Nonce, "Medium", 1)
	if got.Outcome != fleet.OutcomeSubmitted {
		t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
	}
	if !g.submitted || fmt.Sprint(g.answered(0)) != "[Small Medium]" {
		t.Errorf("submitted = %v, answered = %v", g.submitted, g.answered(0))
	}
}

// Enter is only pressed once the Submit row has read back as highlighted.
func TestAskEnterIsNotPressedWhenTheSubmitRowDidNotHighlight(t *testing.T) {
	g := newFakeAsk(multiQ("size", "Small", "Large"))
	g.swallow["Right"] = 1
	f, d := armAsk(g)

	got := respondChoices(t, d, f, currentNonce(t, f), 1)
	if got.Outcome != fleet.OutcomeUnknown || g.submitted {
		t.Fatalf("respond = %q (%s), submitted = %v", got.Outcome, got.Reason, g.submitted)
	}
	if slices.Contains(sendCalls(f), "C-m") {
		t.Errorf("Enter was pressed: %v", sendCalls(f))
	}
}

func TestAskReportsUnknownWhenEnterOnSubmitDidNotLand(t *testing.T) {
	g := newFakeAsk(multiQ("size", "Small", "Large"))
	g.swallow["C-m"] = 1
	f, d := armAsk(g)

	got := respondChoices(t, d, f, currentNonce(t, f), 1)
	if got.Outcome != fleet.OutcomeUnknown || g.submitted {
		t.Fatalf("respond = %q (%s), submitted = %v", got.Outcome, got.Reason, g.submitted)
	}
}

// A row a person typed into reads as one more box. Wherever the highlight was
// left, the set sent is the set handed in, no digit lands in the field, and the
// receipt does not repeat the person's words.
func TestAskChoicesOverAFilledFreeTextRow(t *testing.T) {
	for name, sel := range map[string]int{"on a box": 1, "on the typed row": 3, "on the Submit row": 4} {
		t.Run(name, func(t *testing.T) {
			g := newFakeAsk(multiQ("size", "Small", "Large"))
			g.qs[0].typed, g.qs[0].ticks[2], g.sel = "private words", true, sel
			f, d := armAsk(g)

			if p := askPrompt(t, g); !p.MultiSelect || p.FreeText {
				t.Fatalf("prompt = %+v, want multiSelect without freeText", p)
			}
			refused := respondText(t, d, currentNonce(t, f), "other")
			if refused.Outcome != fleet.OutcomeRefused || !strings.Contains(refused.Reason, "already holds text") {
				t.Fatalf("text = %q (%s)", refused.Outcome, refused.Reason)
			}
			got := respondChoices(t, d, f, currentNonce(t, f), 1)
			if got.Outcome != fleet.OutcomeSubmitted {
				t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
			}
			if fmt.Sprint(g.answered(0)) != "[Small]" || g.qs[0].typed != "private words" {
				t.Errorf("answered = %v, field = %q", g.answered(0), g.qs[0].typed)
			}
			if strings.Contains(got.Reason, "private words") {
				t.Errorf("the receipt repeats the field: %q", got.Reason)
			}
		})
	}
}

func TestAskTabbedDialogGoesThroughItsReviewScreen(t *testing.T) {
	g := newFakeAsk(multiQ("size", "Small", "Large"), singleQ("colour", "Red", "Blue"))
	f, d := armAsk(g)

	p := askPrompt(t, g)
	if p.Tab == nil || *p.Tab != 0 || len(p.Tabs) != 2 || p.Tabs[1].Header != "colour" ||
		p.Tabs[1].State != fleet.PromptTabPending {
		t.Fatalf("tabs = %+v, tab = %v", p.Tabs, p.Tab)
	}
	got := respondChoices(t, d, f, p.Nonce, 1)
	if got.Outcome != fleet.OutcomeSubmitted || !strings.Contains(got.Reason, "next question") {
		t.Fatalf("q1 = %q (%s)", got.Outcome, got.Reason)
	}
	q := askPrompt(t, g)
	if q.Tabs[0].State != fleet.PromptTabAnswered || q.Tab == nil || *q.Tab != 1 {
		t.Fatalf("tabs = %+v, tab = %v", q.Tabs, q.Tab)
	}
	got = respondText(t, d, q.Nonce, "Green")
	if got.Outcome != fleet.OutcomeSubmitted || !strings.Contains(got.Reason, "review screen") {
		t.Fatalf("q2 = %q (%s)", got.Outcome, got.Reason)
	}
	r := askPrompt(t, g)
	if !reviewScreenPrompt(r) || r.Tab != nil {
		t.Fatalf("not read as the review screen: %+v", r)
	}
	if fin := respondWithNonce(t, d, f, 1); fin.Outcome != fleet.OutcomeSubmitted || !g.submitted {
		t.Fatalf("confirm = %q (%s)", fin.Outcome, fin.Reason)
	}
}

// A multi-select last question moves on to the review screen, which the receipt
// must name: without its own line it was reported as a next question.
func TestAskMultiSelectLastTabNamesTheReviewScreen(t *testing.T) {
	g := newFakeAsk(singleQ("colour", "Red", "Blue"), multiQ("size", "Small", "Large"))
	g.qs[0].choice, g.cur = 1, 1
	f, d := armAsk(g)

	got := respondChoices(t, d, f, currentNonce(t, f), 2)
	if got.Outcome != fleet.OutcomeSubmitted || !strings.Contains(got.Reason, "review screen") {
		t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
	}
}
