package tmux

import (
	"fmt"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster#829: `choice` on a question card whose text field has the highlight.
// The digit was typed into the field and the receipt read submitted.

// textCard is one single-question card of either design, with its free-text row
// as option 3.
type textCard struct {
	name   string
	screen keyedScreen
	// put leaves text in the field and the highlight on row sel.
	put func(text string, sel int)
	// answer is what the model was handed, "" for nothing yet.
	answer func() string
	field  func() string
}

func textCards() []func() textCard {
	return []func() textCard{
		func() textCard {
			g := oneQuestion("Small", "Large")
			return textCard{
				name: "first design", screen: g,
				put:    func(text string, sel int) { g.typed[0], g.sel = text, sel },
				answer: func() string { return g.answers[0] },
				field:  func() string { return g.typed[0] },
			}
		},
		func() textCard {
			g := newFakeAsk(singleQ("size", "Small", "Large"))
			return textCard{
				name: "second design", screen: g,
				put: func(text string, sel int) { g.qs[0].typed, g.sel = text, sel },
				answer: func() string {
					switch {
					case !g.submitted:
						return ""
					case g.qs[0].choice > 0:
						return fmt.Sprintf("opt:%d", g.qs[0].choice)
					}
					return "text:" + g.qs[0].typed
				},
				field: func() string { return g.qs[0].typed },
			}
		},
	}
}

func forEachTextCard(t *testing.T, fn func(t *testing.T, c textCard)) {
	t.Helper()
	for _, mk := range textCards() {
		t.Run(mk().name, func(t *testing.T) { fn(t, mk()) })
	}
}

func TestChoiceWithTheHighlightOnTheTextFieldTypesNoDigit(t *testing.T) {
	for name, text := range map[string]string{"filled": "half typed", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			forEachTextCard(t, func(t *testing.T, c textCard) {
				c.put(text, 3)
				f, d := armFreeText(t, c.screen)

				got := respondWithNonce(t, d, f, 1)
				if got.Outcome != fleet.OutcomeSubmitted || !strings.Contains(got.Reason, "off the text field") {
					t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
				}
				if want := "[Up 1]"; fmt.Sprint(sendCalls(f)) != want {
					t.Errorf("key sends = %v, want %s", sendCalls(f), want)
				}
				if c.answer() != "opt:1" || c.field() != text {
					t.Errorf("answer = %q, field = %q", c.answer(), c.field())
				}
			})
		})
	}
}

func TestChoiceNamingTheFilledTextRowHandsInItsText(t *testing.T) {
	forEachTextCard(t, func(t *testing.T, c textCard) {
		c.put("private words", 3)
		f, d := armFreeText(t, c.screen)

		got := respondWithNonce(t, d, f, 3)
		if got.Outcome != fleet.OutcomeSubmitted || c.answer() != "text:private words" {
			t.Fatalf("respond = %q (%s), answer = %q", got.Outcome, got.Reason, c.answer())
		}
		if strings.Contains(got.Reason, "private words") {
			t.Errorf("the receipt repeats the field: %q", got.Reason)
		}
	})
}

// Space is typed into the field too, so accepting it is Enter alone.
func TestAcceptingTheFilledTextRowAddsNothingToIt(t *testing.T) {
	forEachTextCard(t, func(t *testing.T, c textCard) {
		c.put("private words", 3)
		f, d := armFreeText(t, c.screen)

		got := respondWithNonce(t, d, f, 0)
		if got.Outcome != fleet.OutcomeSubmitted || c.answer() != "text:private words" {
			t.Fatalf("respond = %q (%s), answer = %q", got.Outcome, got.Reason, c.answer())
		}
		if want := "[C-m]"; fmt.Sprint(sendCalls(f)) != want {
			t.Errorf("key sends = %v, want %s", sendCalls(f), want)
		}
		if strings.Contains(got.Reason, "private words") {
			t.Errorf("the receipt repeats the field: %q", got.Reason)
		}
	})
}

func TestTheEmptyTextRowIsNeverHandedIn(t *testing.T) {
	for _, choice := range []int{0, 3} {
		t.Run(fmt.Sprintf("choice %d", choice), func(t *testing.T) {
			forEachTextCard(t, func(t *testing.T, c textCard) {
				c.put("", 3)
				f, d := armFreeText(t, c.screen)

				got := respondWithNonce(t, d, f, choice)
				if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "empty") {
					t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
				}
				if len(sendCalls(f)) != 0 {
					t.Errorf("keys were sent: %v", sendCalls(f))
				}
			})
		})
	}
}

func TestNoDigitIsSentWhenTheHighlightDidNotLeaveTheTextField(t *testing.T) {
	g := oneQuestion("Small", "Large")
	g.typed[0], g.sel = "half typed", 3
	g.swallow["Up"] = 1
	f, d := armFreeText(t, g)

	got := respondWithNonce(t, d, f, 1)
	if got.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
	}
	if want := "[Up]"; fmt.Sprint(sendCalls(f)) != want {
		t.Errorf("key sends = %v, want %s", sendCalls(f), want)
	}
}

// Below the field, on the chat row, a digit does nothing.
func TestChoiceFromTheChatRowWalksUpToAListedOption(t *testing.T) {
	g := oneQuestion("Small", "Large")
	g.sel = 4
	f, d := armFreeText(t, g)

	got := respondWithNonce(t, d, f, 1)
	if got.Outcome != fleet.OutcomeSubmitted || g.answers[0] != "opt:1" {
		t.Fatalf("respond = %q (%s), answer = %q", got.Outcome, got.Reason, g.answers[0])
	}
	if want := "[Up Up 1]"; fmt.Sprint(sendCalls(f)) != want {
		t.Errorf("key sends = %v, want %s", sendCalls(f), want)
	}
}

// The first design redraws a field of several lines as one once the highlight
// leaves it, which changes the nonce between the walk and the digit.
func TestChoiceOverAFieldOfSeveralLines(t *testing.T) {
	g := oneQuestion("Small", "Large")
	g.typed[0], g.sel, g.joinOffFocus = "first line\nsecond line", 3, true
	f, d := armFreeText(t, g)

	got := respondWithNonce(t, d, f, 2)
	if got.Outcome != fleet.OutcomeSubmitted || g.answers[0] != "opt:2" {
		t.Fatalf("respond = %q (%s), answer = %q", got.Outcome, got.Reason, g.answers[0])
	}
}

// A digit on the free-text row of a multi-select question only ticks its box,
// which changed the nonce and read as submitted.
func TestChoiceOfAMultiSelectTextRowIsRefused(t *testing.T) {
	for name, g := range map[string]keyedScreen{
		"second design": newFakeAsk(multiQ("size", "Small", "Large")),
		"first design":  &stillScreen{text: multiCardScreen(1)},
	} {
		t.Run(name, func(t *testing.T) {
			f, d := armFreeText(t, g)
			got := respondWithNonce(t, d, f, 3)
			if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "multi-select") {
				t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
			}
			if len(sendCalls(f)) != 0 {
				t.Errorf("keys were sent: %v", sendCalls(f))
			}
		})
	}
}

// A menu this driver does not know to have a text field: a digit typed into the
// highlighted row changes that row's words, and the question is still up.
func TestARowThatOnlyChangedItsWordsIsNotSubmitted(t *testing.T) {
	g := &typingRow{}
	f, d := armFreeText(t, g)

	got := respondWithNonce(t, d, f, 1)
	if got.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("respond = %q (%s)", got.Outcome, got.Reason)
	}
}

// typingRow is a menu whose highlighted second row takes what is typed.
type typingRow struct{ typed string }

func (g *typingRow) paste(string)     {}
func (g *typingRow) press(key string) { g.typed += key }
func (g *typingRow) screen() string {
	return "  transcript line\n" + rule + "\nWould you like to proceed?\n  1. Yes\n❯ 2. No, keep going" +
		g.typed + "\n\nEnter to select · Esc to cancel"
}

// stillScreen never changes, whatever is pressed.
type stillScreen struct{ text string }

func (g *stillScreen) paste(string)   {}
func (g *stillScreen) press(string)   {}
func (g *stillScreen) screen() string { return g.text }

// multiCardScreen is the first design's multi-select card as captured on
// 2.1.330, with the highlight on row sel.
func multiCardScreen(sel int) string {
	mark := func(row int) string {
		if row == sel {
			return "❯ "
		}
		return "  "
	}
	return "  transcript line\n" + rule + "\n←  ☐ Sizes  ✔ Submit  →\n\nWhich sizes?\n\n" +
		mark(1) + "1. [ ] Small\n         about small\n" +
		mark(2) + "2. [ ] Large\n         about large\n" +
		mark(3) + "3. [ ] Type something\n     Submit\n" + rule + "\n" +
		mark(4) + "4. Chat about this\n\nEnter to select · ↑/↓ to navigate · Esc to cancel"
}
