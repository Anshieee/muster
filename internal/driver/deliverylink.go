package driver

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	fleet "github.com/futurelastic/muster"
)

// A delivery link ties one delivery to the entry it becomes in the runtime's own
// record (muster #738), so the record can say who sent it without reading the
// sender out of the text.
//
// The rule every user of a link keeps: no sender is better than a wrong one. A
// link that cannot name its entry makes a same-worded entry read unknown; it
// never guesses one.

// SenderFacts is what a service verified about the caller of a send or a create.
// Its JSON is the Fleet-Sender header a relaying machine sends (muster #612).
type SenderFacts struct {
	// Kind is "session", "service", "channel" or "unknown". A create carries no
	// session (muster #612); a send does (#738).
	Kind fleet.OpenerKind `json:"kind"`
	// Name is the principal's or the session's name, empty when there is none.
	Name string `json:"name,omitempty"`
	// Session is the sending session's id, for Kind "session" only.
	Session string `json:"session,omitempty"`
	// Machine is where the call entered the fleet.
	Machine fleet.MachineId `json:"machine,omitempty"`
}

// DeliveryLink is what is kept about one write into a session. It never holds
// the text.
type DeliveryLink struct {
	// ID is the store's own key for the link, empty until it is first stored.
	ID string `json:"id"`
	// Delivery is the input-audit id of the call that wrote the text, empty for
	// a write no call asked for, such as a session's opening prompt. A link
	// with a Delivery goes when that record goes.
	Delivery string `json:"delivery,omitempty"`
	// Runtime and Session name the session written to, as it was then.
	Runtime fleet.RuntimeId `json:"runtime,omitempty"`
	Session string          `json:"session,omitempty"`
	// Conversation is the id of the conversation written into, empty when it
	// could not be named.
	Conversation string `json:"conversation,omitempty"`
	// Run names one run of the session, for a driver whose runs outlive a
	// conversation id's being known.
	Run string `json:"run,omitempty"`
	// TextSHA256 is the hash of the text as delivered, label line included, in
	// the driver's own comparison form.
	TextSHA256 string `json:"textSha256"`
	// Labelled says a label line was added to the text.
	Labelled bool `json:"labelled,omitempty"`
	// Written is when the link was made, just before the write.
	Written time.Time `json:"written"`
	// Message and SentAt are the proof that names the entry: the runtime's id
	// for it, or the time the entry repeats. Both empty: the link is unproven.
	Message string    `json:"message,omitempty"`
	SentAt  time.Time `json:"sentAt,omitzero"`
	// Until is when the write that was to create the message ended.
	Until time.Time `json:"until,omitzero"`
	// Mixed marks a link whose text another caller then submitted: it is never
	// proven again.
	Mixed bool `json:"mixed,omitempty"`
}

// Proven reports whether the link names its entry.
func (l DeliveryLink) Proven() bool {
	return !l.Mixed && (l.Message != "" || !l.SentAt.IsZero())
}

// DeliveryLinks is where links are kept. The service's implementation writes
// them beside the input audit, with its retention.
type DeliveryLinks interface {
	// PutLink stores a link, replacing the one with the same ID, and returns its
	// ID. It is durable when it returns: a link is written before the text is.
	PutLink(DeliveryLink) string
	// RemoveLink ends a link.
	RemoveLink(id string)
	// Links returns, oldest first, the links of the conversation and those of
	// the session run. An empty argument matches nothing.
	Links(conversation, run string) []DeliveryLink
	// SameSender reports whether two deliveries were sent by the same facts. An
	// empty id has none, and is the same only as another empty id.
	SameSender(a, b string) bool
}

// DeliveryLinker is implemented by a driver that links its writes to its record
// entries. The service hands it the store before the driver takes a call.
type DeliveryLinker interface {
	SetDeliveryLinks(DeliveryLinks)
}

// LinkTextSHA256 is the hash a link keeps of a text already in its comparison
// form.
func LinkTextSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
