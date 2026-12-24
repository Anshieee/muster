package tmux

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The input box's top edge when it carries a long session title (muster#773).
//
// The runtime prints the session's title inside the rule above the input box,
// right-aligned, with one rule rune after it: "───── a title ─". A title wider
// than the box leaves no rule on the left, and the runtime cuts it short:
// " a long title… ─". That row holds one rule rune, so isRule rejects it, and
// the composer under it read as absent: unsent text went unseen and every send
// was refused.
//
// isRule's threshold is unchanged, because it also bounds dialogs and notices.
// What is added here is asked about one row only, the one directly above a
// composer's prompt row, and it wants evidence that prose does not carry:
//
//   - the prompt row is the runtime's input row, its marker followed by a
//     no-break space. A menu's highlighted option is drawn with the same marker
//     and an ordinary space;
//   - the row is painted in the colour of the box's closing rule, as text or,
//     for a session with its own colour, as the title's background. With colour
//     switched off both are unpainted, and the row must then end as a title row
//     does, in a space and a rule rune.
//
// Measured on 2.1.352 and 2.1.358, 80x24, dark and light themes, plan mode, a
// session colour and no colour.

// fenceVerdict is openingFence's answer about the row above a prompt row.
type fenceVerdict int

const (
	// fenceNo: not the composer's opening rule. A menu's preceding line.
	fenceNo fenceVerdict = iota
	// fenceUnsure: the rest of the input box is there, but this row cannot be
	// proved to be its top. A caller treats it as "cannot tell".
	fenceUnsure
	// fenceYes: the composer's opening rule.
	fenceYes
)

// openingFence judges row i as the opening rule of the composer whose prompt row
// is prompt and whose closing rule is closing, -1 when the screen shows none.
func openingFence(s screen, i, prompt, closing int) fenceVerdict {
	if i < 0 || i >= len(s.lines) {
		return fenceNo
	}
	if isRule(s.lines[i]) {
		return fenceYes
	}
	return titleRow(s, i, prompt, closing)
}

// titleRow is openingFence for a row that is not a rule.
func titleRow(s screen, i, prompt, closing int) fenceVerdict {
	if i < 0 || i != prompt-1 || prompt >= len(s.lines) || strings.TrimSpace(s.lines[i]) == "" {
		return fenceNo
	}
	line := s.lines[i]
	marked := composerMarked(s.lines[prompt])
	capped := titleCapped(line)
	// Neither mark: no verdict below can be anything but no, so the colours are
	// not walked. This runs on every read of a screen.
	if !marked && !capped {
		return fenceNo
	}
	if closing < 0 {
		// No closing rule to compare the paint with: never more than unsure.
		if marked && capped {
			return fenceUnsure
		}
		return fenceNo
	}
	colour, painted := paintedLikeRule(s, i, closing)
	fromBoxEdge := strings.HasPrefix(line, " ") || strings.HasPrefix(line, string(ruleRune))
	switch {
	case marked && fromBoxEdge && painted && (capped || colour != ""):
		return fenceYes
	case marked:
		return fenceUnsure
	case capped && painted && colour != "":
		return fenceUnsure
	}
	return fenceNo
}

// The runtime draws the same title row under a question or permission dialog,
// as the last row of the pane (muster#799):
//
//	 tab to amend · esc to cancel
//	 4. a made up title that is cut… ─
//
// There it tops nothing, and its words were read as the dialog's: a title
// opening "❯ 1." became the highlighted option, one opening "3." became a third
// option, and one quoting a footer named the dialog's kind. An untitled session
// draws no row there at all, so the row is dropped and the dialog reads as it
// would without a name.
//
// It is recognised by where it stands, not by its paint (the box's colour, or
// none at all): the last row of the screen, ending in a space and one rule rune,
// under the key hint of a dialog, with at most blank rows between (the review
// screen of a many-question dialog keeps some). A narrow pane wraps the hint,
// so its last two rows are also read as one. Measured on 2.1.358: permission
// dialogs at 28, 44 and 80 columns, the plan approval at 28, 44, 50 and 80,
// question cards at 44 and 80, the review screen at 80. A short title leaves the
// row a rule, and is dropped the same way.

// dialogTitleRow reports whether the last of lines is that row.
func dialogTitleRow(lines []string) bool {
	n := len(lines)
	if n < 2 {
		return false
	}
	row := lines[n-1]
	if !strings.HasSuffix(row, " "+string(ruleRune)) ||
		!(strings.HasPrefix(row, " ") || strings.HasPrefix(row, string(ruleRune))) {
		return false
	}
	above := firstNonBlankAbove(lines, n-1)
	if above < 0 {
		return false
	}
	return dialogKeyHint(lines[above]) || wrappedKeyHint(lines, above) || reviewScreenEnd(lines, above)
}

// wrappedKeyHint reports whether row i ends a key hint the pane wrapped: it and
// the row directly above it, read as one. Two rows are enough: a hint can take
// three at 28 columns, but the words it is known by end it.
func wrappedKeyHint(lines []string, i int) bool {
	if i < 1 || strings.TrimSpace(lines[i-1]) == "" {
		return false
	}
	return dialogKeyHint(joinedRows(lines[i-1], lines[i]))
}

// joinedRows is two rows a word wrap made of one.
func joinedRows(a, b string) string { return strings.TrimSpace(a) + " " + strings.TrimSpace(b) }

// dialogKeyHint reports whether a row is the key hint a dialog ends with: one of
// the menu footers, or a list of keys that closes with the way out. The second
// form is the multi-select question's and the plan approval's, "… · esc to
// cancel", which carry none of the footers.
func dialogKeyHint(line string) bool {
	return hasMenuFooter(line) || strings.HasSuffix(strings.ToLower(line), keyHintEnding)
}

// keyHintEnding is how a dialog's key hint without a menu footer closes.
const keyHintEnding = "· esc to cancel"

// reviewScreenEnd reports whether row i is the last option of a many-question
// dialog's review screen, which some builds draw with no key hint under it.
func reviewScreenEnd(lines []string, i int) bool {
	above := firstNonBlankAbove(lines, i)
	if above < 0 {
		return false
	}
	option := func(line string, n int) bool {
		body := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), composerRuneMarker))
		got, text, ok := numberedOption(body)
		return ok && got == n && text == reviewOptions[n-1]
	}
	return option(lines[above], 1) && option(lines[i], 2)
}

// isTitleRow reports whether row i is the top edge, carrying a title, of the
// input box whose prompt row is the next one. The readers of the transcript
// above the composer skip it: a title is a person's words, often a copy of a
// first prompt, and it can say anything a runtime notice says.
func isTitleRow(s screen, i int) bool {
	prompt := i + 1
	if i < 0 || prompt >= len(s.lines) || isRule(s.lines[i]) ||
		!(strings.HasPrefix(s.lines[prompt], composerRuneMarker) || isShellModeRow(s.lines[prompt])) {
		return false
	}
	closing := -1
	for j := prompt + 1; j < len(s.lines); j++ {
		if isRule(s.lines[j]) {
			closing = j
			break
		}
	}
	return titleRow(s, i, prompt, closing) != fenceNo
}

// composerMarked reports whether a row is the runtime's own input row: the
// prompt or shell marker in the first column, then a no-break space.
func composerMarked(line string) bool {
	return strings.HasPrefix(line, composerRuneMarker+"\u00a0") ||
		strings.HasPrefix(line, shellModeMarker+"\u00a0")
}

// titleCapped reports whether a row ends the way a title rule does: a space and
// then rule runes.
func titleCapped(line string) bool {
	body := strings.TrimRight(line, string(ruleRune))
	return body != line && strings.HasSuffix(body, " ")
}

// paintedLikeRule reports whether every visible rune of row i is painted in the
// foreground of the closing rule, returning that colour ("" for unpainted). A
// title on a session colour is painted over it instead, so a letter whose
// background is the colour counts too; a rule rune counts by its foreground
// only.
func paintedLikeRule(s screen, i, closing int) (colour string, ok bool) {
	var (
		cells    []paintedCell
		sawRule  bool
		ruleTint string
	)
	paintRows(s.raw, closing, func(row int, r rune, p paint) {
		switch {
		case row == i && !unicode.IsSpace(r):
			cells = append(cells, paintedCell{r, p})
		case row == closing && r == ruleRune && !sawRule:
			sawRule, ruleTint = true, p.fg
		}
	})
	if !sawRule || len(cells) == 0 {
		return "", false
	}
	for _, c := range cells {
		if c.paint.fg == ruleTint {
			continue
		}
		if c.r != ruleRune && ruleTint != "" && c.paint.bg == ruleTint {
			continue
		}
		return ruleTint, false
	}
	return ruleTint, true
}

// paint is a cell's colours, "" for the terminal's default.
type paint struct{ fg, bg string }

type paintedCell struct {
	r     rune
	paint paint
}

// paintRows walks the rows up to and including last, calling visit for every
// visible rune with the colours in force. It walks from the first row because a
// capture states a colour once, and it holds into the rows below until changed.
func paintRows(raw []string, last int, visit func(row int, r rune, p paint)) {
	var p paint
	for row := 0; row <= last && row < len(raw); row++ {
		line := raw[row]
		for i := 0; i < len(line); {
			if line[i] == sgrEscape && i+1 < len(line) {
				switch line[i+1] {
				case '[':
					j := i + 2
					for j < len(line) && line[j] >= 0x20 && line[j] <= 0x3f {
						j++
					}
					if j < len(line) {
						if line[j] == 'm' {
							p.apply(line[i+2 : j])
						}
						i = j + 1
						continue
					}
				case ']':
					if j, ok := oscEnd(line, i+2); ok {
						i = j
						continue
					}
				}
			}
			r, size := utf8.DecodeRuneInString(line[i:])
			visit(row, r, p)
			i += size
		}
	}
}

// apply folds one SGR sequence's parameters into the colours.
func (p *paint) apply(params string) {
	args := strings.FieldsFunc(params, func(r rune) bool { return r == ';' || r == ':' })
	if len(args) == 0 {
		*p = paint{}
		return
	}
	for k := 0; k < len(args); k++ {
		n, err := strconv.Atoi(args[k])
		if err != nil {
			continue
		}
		switch {
		case n == 0:
			*p = paint{}
		case n == 39:
			p.fg = ""
		case n == 49:
			p.bg = ""
		case (n >= 30 && n <= 37) || (n >= 90 && n <= 97):
			p.fg = args[k]
		case (n >= 40 && n <= 47) || (n >= 100 && n <= 107):
			p.bg = strconv.Itoa(n - 10) // the same words as the foreground's
		case n == 38 || n == 48 || n == 58:
			width := 0
			if k+1 < len(args) {
				switch args[k+1] {
				case "5":
					width = 2
				case "2":
					width = 4
				}
			}
			if width == 0 || k+width >= len(args) {
				return
			}
			value := strings.Join(args[k+1:k+width+1], ";")
			switch n {
			case 38:
				p.fg = value
			case 48:
				p.bg = value
			}
			k += width
		}
	}
}
