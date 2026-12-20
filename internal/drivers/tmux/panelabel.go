package tmux

import (
	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// panePrefix opens the first line the terminal path adds for a labelled send.
const panePrefix = "[from: "

// paneLabelled is the terminal path's form of the sender label (muster
// #158). That path has no envelope, so the label goes on as one short first
// line of the text, followed by the relayOfHuman declaration when asked for.
//
// It uses the normalised sender name, which also keeps it one line: SenderName
// drops every line and paragraph separator. A label that normalises to nothing
// adds no line at all.
//
// Send applies this AFTER the #53 runtime-syntax guard has judged the caller's
// own text. Prefixing first would move a leading slash command off the first
// line and past the guard, which is the opposite of what a label is for.
func paneLabelled(text string, from *fleet.MessageFrom) string {
	text = driver.WithDeclaration(from, text)
	if name := driver.SenderName(driver.SenderLabel(from)); name != "" {
		return panePrefix + name + "]\n" + text
	}
	return text
}
