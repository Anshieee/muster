package tmux

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
)

// answerFreeText answers a single-select question in the caller's own words
// (muster#206): it puts the highlight on the runtime's free-text row,
// types the text into it, reads the row back, and only then confirms. A
// multi-select question takes the same text through answerMultiSelect, which
// owns the boxes around it.
//
// # What was measured (one runtime build, live, disposable session)
//
// On a numbered menu — a single question, or one tab of a multi-question
// dialog — the free-text row behaves differently from every other row:
//
//   - a digit naming it moves the highlight there and COMMITS NOTHING (a digit
//     on any other row commits, #168). The footer gains an "edit in an
//     external editor" hint, which is the field taking focus;
//   - text pasted in lands INLINE: the row's label becomes the text
//     (`❯ 3. <text>`), an embedded newline stays in the field as a continuation
//     row, and a long line wraps under the label. A leading `!` or `/` is
//     plain text there — it reached the agent as the answer, unexecuted;
//   - Enter then commits it, and advances exactly as a digit does — to the next
//     tab, to the review screen after the last, or out of a single-question
//     dialog;
//   - Enter on the row while it is EMPTY does not answer with nothing: the
//     runtime treated it as declining the whole dialog, every question in it.
//
// # What follows from that
//
//   - The text is read back off the row before the confirm is ever sent. That
//     is the only thing standing between an empty field and a declined
//     dialog, so a paste that did not land (or landed somewhere else) confirms
//     nothing.
//   - A digit typed while the field already has focus is typed INTO it. So the
//     digit is sent only when the highlight is elsewhere; if it is already on
//     the row, the text goes straight in.
//   - Typing changes the row's label, and the nonce digests the options, so
//     the nonce changes on every keystroke's repaint. Nothing after the first
//     read can be judged by "same nonce"; it is judged by "same question, this
//     row aside" (sameQuestionAround), and "did the confirm land" is judged
//     against the nonce read AFTER the text was in, never the caller's.
//   - Every key is its own send-keys call and is read back before the next,
//     for the reason gotchas.d/204 records.
//
// # What the receipt means
//
// submitted is reported only when the question that was answered is no longer
// on screen. It never carries the text back: a receipt is not a place to
// copy an answer to.
func (d *Driver) answerFreeText(ctx context.Context, target *paneRow, before *fleet.SessionPrompt, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	text, refusal := freeTextPayload(resp)
	if refusal != "" {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: refusal}, nil
	}
	if !before.FreeText {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: notFreeTextReason(before)}, nil
	}
	idx := freeTextRow(before)
	paneID := target.paneID
	nonceNote := freeTextNonceNote(resp)

	// The highlight goes onto the row first — unless it is already there, when
	// a digit would be typed into the field as text.
	cur := before
	if cur.Selected != idx {
		if idx > 9 {
			return fleet.DeliveryReceipt{
				Outcome: fleet.OutcomeRefused,
				Reason:  "a digit reaches options 1-9 only, and the free-text row of this question is option " + strconv.Itoa(idx),
			}, nil
		}
		if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneID, strconv.Itoa(idx)); err != nil {
			return fleet.DeliveryReceipt{}, fmt.Errorf("respond: %w", err)
		}
		pre := cur
		verdict, now := d.awaitPrompt(ctx, paneID, func(now *fleet.SessionPrompt) promptVerdict {
			switch {
			case now == nil:
				return promptPending
			case !sameQuestionAround(pre, now, idx):
				return promptDiverged
			case now.Selected == idx:
				return promptArrived
			}
			return promptPending
		})
		if verdict != promptArrived {
			return fleet.DeliveryReceipt{
				Outcome: fleet.OutcomeUnknown,
				Reason: "pressed " + strconv.Itoa(idx) + " to put the highlight on the free-text row, and " +
					freeTextNotArrived(verdict) + "; nothing was typed and nothing was confirmed. " +
					"Read the state again before answering" + nonceNote,
			}, nil
		}
		cur = now
	}

	rcpt, typed, refused, err := d.typeIntoFreeTextRow(ctx, target, cur, idx, text, func(now *fleet.SessionPrompt) bool {
		return sameQuestionAround(cur, now, idx)
	})
	if err != nil || refused {
		return rcpt, err
	}
	if typed == nil {
		return rcpt, nil
	}

	if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneID, "C-m"); err != nil {
		return fleet.DeliveryReceipt{}, fmt.Errorf("respond: %w", err)
	}
	was := typed.Nonce
	verdict, next := d.awaitPrompt(ctx, paneID, func(now *fleet.SessionPrompt) promptVerdict {
		if now == nil || now.Nonce != was {
			return promptArrived
		}
		return promptPending
	})

	answered := freeTextTyped(text, idx)
	switch {
	case verdict != promptArrived:
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeUnknown,
			Reason: answered + " and pressed Enter, but the question is still on screen with the text in " +
				"its row, so the keypress may not have registered. Read the state again before " +
				"answering further" + nonceNote,
		}, nil
	case next == nil:
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeSubmitted,
			Reason:  answered + " and confirmed it; the question left the screen with no prompt in its place" + nonceNote,
		}, nil
	case reviewScreenPrompt(next):
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeSubmitted,
			Reason: answered + " and confirmed it, which moved the dialog on to its review screen. The " +
				"answers are NOT handed over yet: answer that screen with choice 1 (Submit answers) and " +
				"its own nonce" + nonceNote,
		}, nil
	}
	return fleet.DeliveryReceipt{
		Outcome: fleet.OutcomeSubmitted,
		Reason:  answered + " and confirmed it, which moved the dialog on to its next question" + nonceNote,
	}, nil
}

// typeIntoFreeTextRow pastes text into the free-text row the highlight is on
// and reads the row back. It is the step the single-select and multi-select
// paths share, and it never confirms anything.
//
// refused is true when the receipt is final (a refusal or an unknown) and the
// caller must return it; otherwise typed is the prompt as read back, with the
// text on its row. same judges "still the question we started on" — the
// caller's own notion of that, because a multi-select question also ignores
// its tick state. A multi-select caller additionally needs the row ticked
// (see rowReady).
func (d *Driver) typeIntoFreeTextRow(ctx context.Context, target *paneRow, cur *fleet.SessionPrompt, idx int, text string,
	same func(*fleet.SessionPrompt) bool) (rcpt fleet.DeliveryReceipt, typed *fleet.SessionPrompt, refused bool, err error) {

	// #180 H2: a pane whose foreground is a shell reads exactly like an
	// empty prompt under a frame the runtime left behind, and text pasted
	// there reaches the shell. Checked before anything is pasted, as send is.
	if ok, why := d.foregroundIsRuntime(ctx, target); !ok {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeRefused,
			Reason:  why + "; nothing was pasted",
		}, nil, true, nil
	}
	if err := d.pasteBracketed(ctx, target.paneID, text); err != nil {
		if errors.Is(err, errBracketPasteUnavailable) {
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: err.Error()}, nil, true, nil
		}
		return fleet.DeliveryReceipt{}, nil, true, fmt.Errorf("respond: %w", err)
	}

	verdict, now := d.awaitPrompt(ctx, target.paneID, func(now *fleet.SessionPrompt) promptVerdict {
		switch {
		case now == nil:
			return promptPending // mid-repaint, or a field taller than the scanned window: read on
		case !same(now):
			return promptDiverged
		case now.Selected == idx && freeTextLanded(now.Options[idx-1], text):
			return promptArrived
		}
		return promptPending
	})
	if verdict != promptArrived {
		return fleet.DeliveryReceipt{
			Outcome: fleet.OutcomeUnknown,
			Reason: "pasted " + strconv.Itoa(len(text)) + " byte(s) into the free-text row (option " +
				strconv.Itoa(idx) + "), and " + freeTextNotArrived(verdict) + " as text on that row; " +
				"nothing was confirmed, because confirming an empty or wrong field can decline the " +
				"whole dialog. The field may still hold the text: a text that wraps over many rows can " +
				"push the question out of the scanned window, and then keys() can reach it",
		}, nil, true, nil
	}
	return fleet.DeliveryReceipt{}, now, false, nil
}

// freeTextPayload turns Response.Text into the exact text to type, or the
// reason it must not be.
//
// The text is put through the same sanitiser send() uses (control bytes and
// the paste-bracket escapes are dropped — the C1 form of CSI included) and
// then trimmed of surrounding whitespace, because a leading blank row would
// leave the option's own row empty and unreadable, and a trailing newline is
// not part of an answer. What is left must not be empty: an empty field
// confirmed declines the whole dialog.
//
// send()'s other refusals — a leading "!" or "/" — are deliberately NOT
// applied. They exist because the composer reads those as its own syntax, and
// the answer field was measured not to (both arrive as plain text; "/var/log"
// is an ordinary answer). The byte cap is applied by the HTTP handler, as it is
// for input.
func freeTextPayload(resp fleet.Response) (text, refusal string) {
	if resp.Text == nil {
		return "", "no text to type"
	}
	text = strings.TrimSpace(sanitizeForBracketedPaste(*resp.Text))
	if text == "" {
		return "", "text is empty once control characters and surrounding whitespace are removed; " +
			"an empty free-text answer is never sent, because the runtime reads it as declining " +
			"the whole dialog"
	}
	return text, ""
}

// notFreeTextReason explains why a prompt cannot be answered through its
// free-text row, for the caller that sent text anyway.
func notFreeTextReason(p *fleet.SessionPrompt) string {
	answerWith := "choice"
	if p.MultiSelect {
		answerWith = "choices"
	}
	reason := "text answers through the free-text row, and this prompt is not recognised as " +
		"offering one (prompt.freeText is not set); answer it with " + answerWith
	if freeTextRow(p) == 0 {
		// The runtime appends a free-text row to every multi-select question, and
		// the free-text and chat rows together: either one showing with no
		// placeholder means the row no longer reads as one.
		filled := p.MultiSelect
		for _, o := range p.Options {
			if label, _, _ := checkboxLabel(o); isChatLabel(label) {
				filled = true
			}
		}
		if filled {
			return reason + ". It has no free-text placeholder: the row already holds text, typed by " +
				"a person or by an earlier attempt, and nothing is typed over it"
		}
	}
	return reason
}

func freeTextNonceNote(resp fleet.Response) string {
	if resp.Nonce == "" {
		return "; answered without a nonce, so nothing verified the prompt had not changed since it was read"
	}
	return ""
}

func freeTextTyped(text string, idx int) string {
	return "typed " + strconv.Itoa(len(text)) + " byte(s) into the free-text row (option " + strconv.Itoa(idx) + ")"
}

func freeTextNotArrived(v promptVerdict) string {
	if v == promptDiverged {
		return "the question on screen changed"
	}
	return "it did not read back"
}

// sameQuestionAround reports whether b is still the question a was, with
// option skip (1-based, the free-text row) set aside because typing into it is
// what changes it. Ticks are set aside too: on a multi-select question they
// are what the caller is changing.
func sameQuestionAround(a, b *fleet.SessionPrompt, skip int) bool {
	if a == nil || b == nil || len(a.Options) != len(b.Options) || a.Question != b.Question {
		return false
	}
	for i := range a.Options {
		if i == skip-1 {
			continue
		}
		la, _, _ := checkboxLabel(a.Options[i])
		lb, _, _ := checkboxLabel(b.Options[i])
		if la != lb {
			return false
		}
	}
	return true
}

// freeTextLanded reports whether the free-text row's option text shows the
// text that was pasted into it.
//
// The row shows the FIRST row of what was typed: an embedded newline continues
// on rows of its own (which carry no number, so the parser does not see them),
// and a long line wraps under the label. So the label must be a prefix of the
// text's first line, whitespace runs folded — and when that first line is
// short enough to certainly fit on one row it must show whole, which is what
// catches a paste that lost its tail. A label that is empty, or still the
// placeholder, is a paste that did not land.
func freeTextLanded(option, text string) bool {
	label, _, _ := checkboxLabel(option)
	fold := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	label = fold(label)
	if label == "" || isFreeTextLabel(label) {
		return false
	}
	first, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	first = fold(first)
	if !strings.HasPrefix(first, label) {
		return false
	}
	const fitsOneRow = 40 // runes; well inside any pane a prompt could be read from
	if len([]rune(first)) <= fitsOneRow && label != first {
		return false
	}
	return true
}

// # A choice while the text field has the highlight (muster#829)
//
// The free-text row of a question card is a text field, so what a key does there
// depends on where the highlight is. Measured on both card designs (builds
// 2.1.330 and 2.1.358, stub model):
//
//   - with the highlight on the row, a digit is typed INTO it, empty or not;
//   - on the rows below it (the chat row, the Submit row) a digit does nothing;
//   - one Up leaves the field, also when it holds several lines, and the digit
//     then answers — the row's own digit too, which hands in the text it holds;
//   - Space, the lead key of "accept the highlighted option", is typed into the
//     field, so the answer arrives with a trailing space;
//   - on the second design, a listed option chosen while the row holds text
//     takes that text along as notes. That is the runtime's own behaviour and
//     happens wherever the highlight is.

// textFieldRow is the 1-based option of a question card that takes typed text,
// or 0 on every other prompt. It is found by POSITION, because the row's label
// stops being a placeholder once somebody has typed: it sits directly above the
// chat row in the first card design, and is the last row in the second.
func textFieldRow(p *fleet.SessionPrompt, shape menuShape) int {
	if p == nil || shape.unnumbered || shape.preview || shape.shortcuts != nil || reviewScreenPrompt(p) {
		return 0
	}
	n := len(p.Options)
	switch {
	case n >= 2 && isChatLabel(p.Options[n-1]):
		return n - 1
	case shape.ask:
		return n
	}
	return freeTextRow(p)
}

// emptyTextRow reports whether the text field at row still reads as its
// placeholder.
func emptyTextRow(p *fleet.SessionPrompt, row int) bool {
	label, _, _ := checkboxLabel(p.Options[row-1])
	return isFreeTextLabel(label)
}

// leaveTextField moves the highlight up off the text field, and off the rows
// below it, onto a listed option. One key per call, each read back. rcpt is
// non-nil when the highlight did not get there; no digit has been sent then.
func (d *Driver) leaveTextField(ctx context.Context, paneID string, before *fleet.SessionPrompt, field int) (now *fleet.SessionPrompt, rcpt *fleet.DeliveryReceipt, err error) {
	cur := before
	for press := 0; cur.Selected < 1 || cur.Selected >= field; press++ {
		verdict, next := promptPending, (*fleet.SessionPrompt)(nil)
		if press <= len(before.Options)-field+1 {
			if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneID, "Up"); err != nil {
				return nil, nil, fmt.Errorf("respond: %w", err)
			}
			prev := cur
			verdict, next = d.awaitPrompt(ctx, paneID, func(now *fleet.SessionPrompt) promptVerdict {
				switch {
				case now == nil:
					return promptPending
				case !sameQuestionStill(prev, now, field):
					return promptDiverged
				case now.Selected != prev.Selected:
					return promptArrived
				}
				return promptPending
			})
		}
		if verdict != promptArrived {
			return nil, &fleet.DeliveryReceipt{
				Outcome: fleet.OutcomeUnknown,
				Reason: "the highlight was on the question's text field, where a digit is typed rather " +
					"than choosing, and pressing Up to leave it did not read back on a listed option; " +
					"no digit was sent and nothing was confirmed. Read the state again",
			}, nil
		}
		cur = next
	}
	return cur, nil, nil
}

// sameQuestionStill reports whether b is still the question a was, on the same
// tab, with option skip set aside: the row whose text a stray key changes.
func sameQuestionStill(a, b *fleet.SessionPrompt, skip int) bool {
	if a == nil || b == nil || (a.Tab == nil) != (b.Tab == nil) || (a.Tab != nil && *a.Tab != *b.Tab) {
		return false
	}
	return sameQuestionAround(a, b, skip)
}

// answeredPromptCleared is promptCleared for a choice: a prompt whose nonce
// changed only because one row's own words did is still the same question, not
// an answered one (muster#829). skip is that row — the text field, or the row
// the highlight was on.
func (d *Driver) answeredPromptCleared(ctx context.Context, paneID string, before *fleet.SessionPrompt, skip int) bool {
	verdict, _ := d.awaitPrompt(ctx, paneID, func(now *fleet.SessionPrompt) promptVerdict {
		if now == nil || (now.Nonce != before.Nonce && !sameQuestionStill(before, now, skip)) {
			return promptArrived
		}
		return promptPending
	})
	return verdict == promptArrived
}

// # Text rows that are not on a question card (muster#837)
//
// Two dialogs take typed text on a numbered row: the permission dialog after
// Tab on "Yes" or "No", and the plan approval dialog's "Tell Claude what to
// change". Measured on 2.1.358 (stub model):
//
//   - the row that has the highlight draws a one-cell cursor in reverse video,
//     on a continuation row when the text wraps; no other row does (same in the
//     dark, light and both ANSI themes);
//   - a digit sent then is typed into the row;
//   - one Up leaves it, also over several lines (from the first row it wraps to
//     the last), and the digit then answers;
//   - Escape cancels the dialog and hands in nothing;
//   - the plan dialog's words go along with an approval chosen elsewhere. That
//     is the runtime's own behaviour.

// textCursorOnHighlight reports whether the highlighted row of a numbered menu
// is drawing a text cursor. It reads from that row to the dialog's end, because
// the cursor sits on a continuation row once the text wraps.
func textCursorOnHighlight(s screen, p *fleet.SessionPrompt, shape menuShape) bool {
	if shape.unnumbered || shape.preview || p.Selected < 1 {
		return false
	}
	// The live menu is the lowest one on the screen.
	from := -1
	for i := len(s.lines) - 1; i >= 0 && from < 0; i-- {
		rest, marked := strings.CutPrefix(strings.TrimSpace(s.lines[i]), composerRuneMarker)
		if n, _, numbered := numberedOption(strings.TrimSpace(rest)); marked && numbered && n == p.Selected {
			from = i
		}
	}
	for i := from; i >= 0 && i < len(s.lines) && i < len(s.raw) && !isRule(s.lines[i]); i++ {
		if drawsCursor(s.raw[i]) {
			return true
		}
	}
	return false
}

// drawsCursor reports whether a raw row has a run of reverse video at most one
// character wide, which is how the runtime paints its text cursor. A longer run
// is something painted, not a cursor. The run may show no character at all: a
// cursor after the last word is a space, which the capture trims.
func drawsCursor(raw string) bool {
	var st sgrState
	run := 0
	for i := 0; i < len(raw); {
		if raw[i] == sgrEscape && i+1 < len(raw) && raw[i+1] == '[' {
			j := i + 2
			for j < len(raw) && raw[j] >= 0x20 && raw[j] <= 0x3f {
				j++
			}
			if j < len(raw) {
				if raw[j] == 'm' {
					was := st.reverse
					st.apply(raw[i+2 : j])
					switch {
					case was && !st.reverse && run <= 1:
						return true
					case !was && st.reverse:
						run = 0
					}
				}
				i = j + 1
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(raw[i:])
		if st.reverse && !unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf) {
			run++
		}
		i += size
	}
	return st.reverse && run <= 1
}

const (
	// planNotesHint is the line the plan dialog paints under its text row, and
	// planNotesPlaceholder is that row while nothing is typed in it.
	planNotesHint        = "shift+tab to approve with this feedback"
	planNotesPlaceholder = "Tell Claude what to change"
)

// planNotesRow is the 1-based option of the plan approval dialog that takes
// typed text, or 0. It is found by the hint under it, because its label becomes
// whatever was typed; lines of a longer text are read before the hint.
func planNotesRow(p *fleet.SessionPrompt) int {
	for i, o := range p.OptionDetails {
		if strings.HasSuffix(o.Description, planNotesHint) {
			return i + 1
		}
	}
	return 0
}

func isPlanNotesPlaceholder(label string) bool {
	return strings.EqualFold(strings.TrimSpace(label), planNotesPlaceholder)
}

// receiptLabel is what a receipt may call option n, or "" for nothing.
//
// A permission dialog's first row is "Yes" and its last is "No", and a person
// who pressed Tab can have typed behind either. Once the highlight is elsewhere
// that row looks like any other, so only its opening word is ever repeated. A
// row that was taking text when the call arrived is not quoted at all.
func receiptLabel(p *fleet.SessionPrompt, n int, typed bool) string {
	last := len(p.Options)
	if (p.Kind == "" || p.Kind == fleet.PromptToolPermission) && last >= 2 &&
		(n == 1 || n == last) && opensWith(p.Options[0], "Yes") && opensWith(p.Options[last-1], "No") {
		word, _, _ := strings.Cut(p.Options[n-1], ",")
		return word
	}
	if typed {
		return ""
	}
	return p.Options[n-1]
}

// opensWith reports whether label is word, alone or followed by a comma.
func opensWith(label, word string) bool {
	head, _, _ := strings.Cut(strings.TrimSpace(label), ",")
	return head == word
}

// leaveTextRow presses Up until the highlighted row is no longer taking text.
// One key per call, each read back. rcpt is non-nil when it did not get there;
// no digit has been sent then.
func (d *Driver) leaveTextRow(ctx context.Context, paneID string, before *fleet.SessionPrompt) (now *fleet.SessionPrompt, rcpt *fleet.DeliveryReceipt, err error) {
	cur := before
	// Both of a permission dialog's rows can be fields at once, so more than
	// one press can be needed.
	for range before.Options {
		if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneID, "Up"); err != nil {
			return nil, nil, fmt.Errorf("respond: %w", err)
		}
		prev, stillTyping := cur, false
		verdict, next := d.awaitPromptShape(ctx, paneID, func(now *fleet.SessionPrompt, shape menuShape) promptVerdict {
			switch {
			case now == nil:
				return promptPending
			case !sameMenuBut(prev, now, prev.Selected, now.Selected):
				return promptDiverged
			case now.Selected == prev.Selected:
				return promptPending
			}
			stillTyping = shape.typing
			return promptArrived
		})
		if verdict != promptArrived {
			break
		}
		if !stillTyping {
			return next, nil, nil
		}
		cur = next
	}
	return nil, &fleet.DeliveryReceipt{
		Outcome: fleet.OutcomeUnknown,
		Reason: "the highlight was on a row that is taking typed text, where a digit is typed rather " +
			"than choosing, and pressing Up to leave it did not read back on another row; no digit " +
			"was sent and nothing was confirmed. Read the state again",
	}, nil
}

// sameMenuBut reports whether b is still the menu a was, with the rows the
// highlight was on and is on set aside: a text row's words change as the
// highlight comes and goes.
func sameMenuBut(a, b *fleet.SessionPrompt, x, y int) bool {
	if a == nil || b == nil || len(a.Options) != len(b.Options) || a.Question != b.Question {
		return false
	}
	for i := range a.Options {
		if i != x-1 && i != y-1 && a.Options[i] != b.Options[i] {
			return false
		}
	}
	return true
}
