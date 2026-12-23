package driver

import (
	"strconv"

	fleet "github.com/futurelastic/muster"
)

// FromLine returns the first line a labelled send opens with, or "" when the
// sender's name does not print (muster #158). It is shared by every driver that
// writes the label, so the line reads the same whichever runtime receives it.
//
// number is the reply number the receiving session answers with (muster #638),
// or 0 for a message that records no request. It sits in the fixed prefix, and
// the name after the colon holds no bracket (LabelName), so a name can neither
// close the line early nor open another one with a number of its own.
func FromLine(from *fleet.MessageFrom, number int) string {
	name := LabelName(SenderLabel(from))
	if name == "" {
		return ""
	}
	if number > 0 {
		return "[from #" + strconv.Itoa(number) + ": " + name + "]"
	}
	return "[from: " + name + "]"
}
