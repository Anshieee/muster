package driver

import (
	"strconv"
	"strings"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
)

// agentFloor and sessionFloor are what each of the first two parts of an
// over-long sender keeps at least, in code points, its ellipsis included
// (muster #760). Together with the two separators they leave the machine 26
// code points before it is cut at all.
const (
	agentFloor   = 16
	sessionFloor = 16
)

// unidentifiedSender stands for the agent of a sender that has none that prints.
const unidentifiedSender = "unidentified"

// senderSeparator joins the parts of a sender (SenderLabel).
const senderSeparator = " · "

// FromLine returns the first line a labelled send opens with, or "" when the
// sender's name does not print (muster #158). It is shared by every driver that
// writes the label, so the line reads the same whichever runtime receives it.
//
// number is the reply number the receiving session answers with (muster #638),
// or 0 for a message that records no request. It sits in the fixed prefix, and
// the name after the colon holds no bracket (LabelName), so a name can neither
// close the line early nor open another one with a number of its own.
func FromLine(from *fleet.MessageFrom, number int) string {
	name := PrintedSender(from)
	if name == "" {
		return ""
	}
	if number > 0 {
		return "[from #" + strconv.Itoa(number) + ": " + name + "]"
	}
	return "[from: " + name + "]"
}

// PrintedSender is from as a `[from: …]` line prints it, or "" when nothing can
// be printed. Whoever asks whether a sender gets a label asks this function, so
// that the answer and the line cannot disagree.
//
// A sender that fits the 64-code-point cap is LabelName of its whole
// SenderLabel. A longer one is not cut from the end, which would take the
// session and the machine off the line and leave only the name the caller
// chose (muster #760). Its parts are cut one by one instead, each cut ending
// in the ellipsis: the agent first, down to agentFloor; then the session, down
// to sessionFloor; and the machine only when those two are not enough.
func PrintedSender(from *fleet.MessageFrom) string {
	whole := SenderLabel(from)
	if utf8.RuneCountInString(cleanName(dropBrackets(whole))) <= nameCap {
		return LabelName(whole)
	}
	// Cleaned before they are measured: a character the line drops must not
	// count against the part that holds it.
	agent := cleanName(dropBrackets(from.Agent))
	session := cleanName(dropBrackets(from.Session))
	machine := cleanName(dropBrackets(string(from.Machine)))

	budget := nameCap
	printed := 0
	for _, p := range []string{agent, session, machine} {
		if p != "" {
			printed++
		}
	}
	if printed > 1 {
		budget -= (printed - 1) * utf8.RuneCountInString(senderSeparator)
	}
	size := utf8.RuneCountInString
	agent = cutName(agent, max(agentFloor, budget-size(session)-size(machine)))
	session = cutName(session, max(sessionFloor, budget-size(agent)-size(machine)))
	machine = cutName(machine, budget-size(agent)-size(session))

	var parts []string
	for _, p := range []string{agent, session, machine} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return LabelName(strings.Join(parts, senderSeparator))
}

// Labelable returns from, changed only as far as its `[from: …]` line needs to
// print (muster #787). The service passes it every sender that is not a human
// relay, so that none is delivered unlabelled, whatever from holds.
//
// A from that already prints is returned unchanged. Otherwise a session that
// does not print on its own is dropped, and an agent that does not print is
// replaced with "unidentified": a part that does print stays as it was. If the
// line still does not print, the machine is the cause and it is dropped too.
func Labelable(from fleet.MessageFrom) fleet.MessageFrom {
	if PrintedSender(&from) != "" {
		return from
	}
	if LabelName(from.Session) == "" {
		from.Session = ""
	}
	if LabelName(from.Agent) == "" {
		from.Agent = unidentifiedSender
	}
	if PrintedSender(&from) == "" {
		from.Machine = ""
	}
	return from
}
