package tmux

import (
	"strings"

	fleet "github.com/futurelastic/muster"
)

// The runtime draws a question card in two designs, and a session can show
// either (muster#822). The first opens with `←  ☐ <header>  ✔ Submit  →`, or one
// `☐ <header>` chip, and closes with a chat row. This file reads the second,
// measured live on builds 2.1.352 to 2.1.358:
//
//	──────────────────────────────
//	  Ask · Sizes                     one question
//	  Ask  Sizes ✔   Colour   Submit  several: the current tab is painted
//
//	  Which sizes should be stocked?
//	  ❯ 1. [ ] Small
//	    2. [ ] Large
//	    3. [ ] Type something else
//	       Submit                     "Next" inside a tabbed dialog
//
//	  ↑/↓ to navigate · space to toggle · esc to cancel
//
// It has no chat row, so what closes a multi-select question's boxes is the
// unnumbered Submit/Next row under them. An answered tab carries a `✔`, not a
// `☒`, and the review screen has no "Ready to submit your answers?" line.

const (
	// askTitle opens the header of the second design.
	askTitle = "Ask"
	// askLonePrefix is the whole header of a single question, before its name.
	askLonePrefix = askTitle + " · "
	// askSubmitTab closes a tabbed header.
	askSubmitTab = "Submit"
	// askAnswered follows the name of an answered tab.
	askAnswered = " ✔"
)

// isAskHeader reports whether a row, trimmed and without escapes, is that
// header. It is words a transcript can hold, so callers believe it only
// directly under a rule.
func isAskHeader(line string) bool {
	if name, ok := strings.CutPrefix(line, askLonePrefix); ok {
		return name != "" && !strings.Contains(name, "  ")
	}
	rest, ok := strings.CutPrefix(line, askTitle+"  ")
	return ok && strings.HasSuffix(rest, "  "+askSubmitTab)
}

// isClosingLabel is the unnumbered row that ends a multi-select question's
// boxes: "Submit", or "Next" inside a tabbed dialog.
func isClosingLabel(body string) bool { return body == askSubmitTab || body == "Next" }

// askSegment is one tab of a tabbed header: its text and where it sits in the
// row's visible text.
type askSegment struct {
	text       string
	start, end int
}

// askSegments splits a tabbed header's visible text into its tabs, Submit
// included. Tabs are two or more spaces apart. A single question's header has
// none.
func askSegments(visible string) []askSegment {
	at := strings.Index(visible, askTitle+"  ")
	if at < 0 || strings.TrimSpace(visible[:at]) != "" {
		return nil
	}
	var out []askSegment
	for i := at + len(askTitle); i < len(visible); {
		if visible[i] == ' ' {
			i++
			continue
		}
		end := strings.Index(visible[i:], "  ")
		if end < 0 {
			end = len(strings.TrimRight(visible[i:], " "))
		}
		out = append(out, askSegment{text: visible[i : i+end], start: i, end: i + end})
		i += end
	}
	return out
}

// askActive is the index into askSegments of the painted tab, or -1 when no
// single one is.
func askActive(raw string) (segments []askSegment, active int) {
	visible, runs := paintedRuns(raw)
	segments, active = askSegments(visible), -1
	if len(runs) != 1 {
		return segments, active
	}
	for i, s := range segments {
		// The paint covers the space either side of the name, so it can
		// start before the name does.
		if runs[0].at < s.end {
			return segments, i
		}
	}
	return segments, active
}

// askTabs reads a tabbed header from the row as captured, escapes included: what
// dialogTabs and dialogTabPosition read off the other design's. tabs is nil
// unless there are two question tabs or more and a highlight was read.
func askTabs(raw string) (tabs []fleet.PromptTab, current int, pos tabPosition) {
	segments, active := askActive(raw)
	current = -1
	if len(segments) == 0 {
		return nil, -1, pos
	}
	questions := segments[:len(segments)-1] // the last is Submit
	pos.Of = len(questions)
	if active >= 0 && active < len(questions) {
		pos.At = active + 1
	}
	if active < 0 || len(questions) < 2 {
		return nil, -1, pos
	}
	for i, s := range questions {
		name, answered := strings.CutSuffix(s.text, askAnswered)
		state := fleet.PromptTabPending
		if answered {
			state = fleet.PromptTabAnswered
		}
		if i == active {
			state, current = fleet.PromptTabCurrent, len(tabs)
		}
		tabs = append(tabs, fleet.PromptTab{Header: strings.TrimSpace(name), State: state})
	}
	return tabs, current, pos
}

// redactAskHeader keeps the header's chrome and discards each question's name,
// as redactHeader does for the other design: which tab is painted and which are
// ticked survive.
func redactAskHeader(raw string) string {
	segments, active := askActive(raw)
	if len(segments) == 0 {
		return askLonePrefix + placeholderToken
	}
	out := []string{askTitle}
	for i, s := range segments {
		text := s.text
		if i < len(segments)-1 {
			text = placeholderToken
			if strings.HasSuffix(s.text, askAnswered) {
				text += askAnswered
			}
		}
		if i == active {
			text = sgrReverseOn + text + sgrReverseOff
		}
		out = append(out, text)
	}
	return strings.Join(out, "  ")
}
