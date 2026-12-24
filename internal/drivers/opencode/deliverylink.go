package opencode

import (
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Which record entry a delivery became, on this runtime (muster #738).
//
// The driver chooses the message's id and keeps it on the delivery's link before
// the post, so the link names its message before the message exists: a lost
// answer, a gap in the event stream or a restart changes nothing.
//
// The id proves nothing by itself. A session's own shell can read it and post to
// it again, and on 1.x that adds to the message. So the entry names a sender only
// while the message still holds exactly what was delivered.

var _ driver.DeliveryLinker = (*Driver)(nil)

// SetDeliveryLinks implements driver.DeliveryLinker. Set before the driver takes
// a call; without it the driver posts as it did and links nothing.
func (d *Driver) SetDeliveryLinks(l driver.DeliveryLinks) { d.links = l }

// linkSlack is how far outside the post a 1.x message's creation time may fall
// and still be the one the post made.
const linkSlack = 2 * time.Second

// messageIDs makes ids in the runtime's own shape: "msg_", twelve hex digits of
// the time in milliseconds times 0x1000 plus a counter (the low 48 bits, as the
// runtime writes them), then fourteen random characters.
type messageIDs struct {
	mu      sync.Mutex
	last    int64
	counter int64
}

const messageIDAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

func (g *messageIDs) next(at time.Time) string {
	g.mu.Lock()
	ms := at.UnixMilli()
	if ms > g.last {
		g.last, g.counter = ms, 0
	}
	g.counter++
	stamp := uint64(g.last*0x1000+g.counter) & (1<<48 - 1)
	g.mu.Unlock()

	var random [14]byte
	_, _ = rand.Read(random[:]) // documented never to fail
	for i, b := range random {
		random[i] = messageIDAlphabet[int(b)%len(messageIDAlphabet)]
	}
	return fmt.Sprintf("msg_%012x%s", stamp, random[:])
}

// linkMessage stores the link of a delivery about to be posted and returns it.
// The zero link means there is none to keep: no call asked for this post, or no
// store is wired.
func (d *Driver) linkMessage(session, delivery, text string, labelled bool) driver.DeliveryLink {
	if d.links == nil || delivery == "" {
		return driver.DeliveryLink{}
	}
	now := d.now()
	l := driver.DeliveryLink{
		Delivery:     delivery,
		Runtime:      d.runtime,
		Session:      session,
		Conversation: session,
		TextSHA256:   driver.LinkTextSHA256(text),
		Labelled:     labelled,
		Written:      now,
		Message:      d.msgIDs.next(now),
	}
	l.ID = d.links.PutLink(l)
	return l
}

// recordLinks is what a record read judges a session's user messages by.
type recordLinks struct {
	byMessage map[string]driver.DeliveryLink
	// timed says the runtime can add to a message it already holds, which moves
	// its creation time (1.x). 2.x ignores a repeated id.
	timed     bool
	postBound time.Duration
}

func (d *Driver) recordLinksOf(srv *server, session string) *recordLinks {
	if d.links == nil {
		return nil
	}
	out := &recordLinks{byMessage: map[string]driver.DeliveryLink{}, timed: srv.wire != wire2, postBound: d.sendPostBound()}
	for _, l := range d.links.Links(session, "") {
		if l.Runtime == d.runtime && l.Message != "" {
			out.byMessage[l.Message] = l
		}
	}
	return out
}

// nameUserMessage marks the text entries of a user message a link names. texts
// are the full texts of its text parts that are neither synthetic nor ignored;
// unread says a part could not be decoded, and so may be another of them.
//
// The message's one entry is the delivery's only when it holds exactly one such
// part, that part is the text delivered, and on 1.x the message was made while
// it was being posted. Anything else in the link's message reads unknown.
func (ls *recordLinks) nameUserMessage(rec *recordMessage, texts []string, unread bool, createdMs int64) {
	if ls == nil {
		return
	}
	l, ok := ls.byMessage[rec.id]
	if !ok {
		return
	}
	own := !unread && len(texts) == 1 && driver.LinkTextSHA256(texts[0]) == l.TextSHA256
	if own && ls.timed {
		until := l.Until
		if until.IsZero() {
			until = l.Written.Add(ls.postBound) // no answer came: the post's own limit
		}
		created := msAt(createdMs)
		own = !created.Before(l.Written.Add(-linkSlack).Truncate(time.Millisecond)) && !created.After(until.Add(linkSlack))
	}
	for i := range rec.parts {
		p := &rec.parts[i]
		if p.kind != partEntry || p.entry.Kind != fleet.RecordKindText {
			continue
		}
		if !own {
			p.entry.Sender = &fleet.RecordSender{Kind: fleet.SenderUnknown}
			continue
		}
		p.entry.Delivery = l.Delivery
		if l.Labelled {
			p.entry.LabelLine, _, _ = strings.Cut(texts[0], "\n")
		}
	}
}
