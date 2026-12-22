package tmux

import (
	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// panePrefix opens the first line the terminal path adds for a labelled send.
const panePrefix = "[from: "

// personPrefix opens the first line the terminal path adds for a proven person
// (muster #604).
const personPrefix = "[person: "

// paneLabelled is the terminal path's form of the sender label (muster #158).
// That path has no envelope, so the label goes on as one short first
// line of the text, followed by the relayOfHuman declaration when asked for.
//
// It uses the normalised sender name, which also keeps it one line: SenderName
// drops every line and paragraph separator. A label that normalises to nothing
// adds no line at all.
//
// muster #604 adds the second line: when the send carries no printable `from`
// label and person is not empty, the text opens with `[person: <name>]`
// instead. person is already reduced (driver.PersonName) by the caller, so it
// is one printable line; a `from` that prints always wins, and the two are
// never both written.
//
// Send applies this AFTER the #53 runtime-syntax guard has judged the caller's
// own text. Prefixing first would move a leading slash command off the first
// line and past the guard, which is the opposite of what a label is for.
func paneLabelled(text string, from *fleet.MessageFrom, person string) string {
	text = driver.WithDeclaration(from, text)
	if name := driver.SenderName(driver.SenderLabel(from)); name != "" {
		return panePrefix + name + "]\n" + text
	}
	if person != "" {
		return personPrefix + person + "]\n" + text
	}
	return text
}
