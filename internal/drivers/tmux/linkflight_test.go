package tmux

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// follower reads a session's record as a client that follows it does: from the
// cursor of its last page.
type follower struct {
	t     *testing.T
	d     *Driver
	ref   fleet.SessionRef
	since string
}

// next is the user entries of the page after the last one, as who() says them.
func (f *follower) next() string {
	f.t.Helper()
	page, err := f.d.Record(context.Background(), testCaller, f.ref, fleet.RecordQuery{Since: f.since})
	if err != nil {
		f.t.Fatal(err)
	}
	f.since = page.Next
	var users []fleet.RecordMessage
	for _, m := range page.Messages {
		if m.Kind == fleet.RecordKindText && m.Role == fleet.RecordRoleUser {
			users = append(users, m)
		}
	}
	return who(users)
}

// last is the newest page, as a client that opens the record reads it.
func (f *follower) last() string {
	f.t.Helper()
	g := *f
	g.since = ""
	return g.next()
}

// A client that follows the record while a send is running never reads that
// send's entry as `unknown`: the page ends before it until the send has checked
// which line it became. Also from the newest page and from a page backward.
func TestRecordFollow_AnEntryIsHeldUntilItsSendHasChecked(t *testing.T) {
	r := newLinkRig(t)
	r.write(userLineAt("typed-before", "earlier", time.Now().Add(-time.Minute)))
	f := &follower{t: t, d: r.d, ref: r.ref}
	if got := f.next(); got != string(fleet.OpenerUnknown) && got != "-" {
		t.Fatalf("first page = %q", got)
	}
	before := f.since

	read := false
	r.onSubmit = func(text string) {
		r.userLine(text)
		// The line is written and the send has not looked at it yet.
		read = true
		if got := f.next(); got != "" {
			t.Errorf("read during the send = %q, want nothing yet", got)
		}
		if got := f.last(); got != string(fleet.OpenerUnknown) && got != "-" {
			t.Errorf("newest page during the send = %q, want only the earlier entry", got)
		}
		page, err := r.d.Record(context.Background(), testCaller, r.ref, fleet.RecordQuery{})
		if err != nil || len(page.Messages) != 1 {
			t.Errorf("newest page during the send = %d messages, %v", len(page.Messages), err)
		}
	}
	r.send("d1", "go on")
	if !read {
		t.Fatal("the send never reached the runtime")
	}
	if got := f.next(); got != "d1" {
		t.Errorf("read after the send = %q, want d1", got)
	}
	if f.since == before {
		t.Error("the cursor did not move past the entry")
	}
}

// The hold has a bound: a send that does not finish leaves the entry `unknown`,
// which is then what the record says.
func TestRecordFollow_AHoldEndsAtItsBound(t *testing.T) {
	r := newLinkRig(t)
	now := time.Now()
	r.d.now = func() time.Time { return now }
	f := &follower{t: t, d: r.d, ref: r.ref}
	r.onSubmit = func(text string) {
		r.userLine(text)
		if got := f.next(); got != "" {
			t.Errorf("read during the send = %q, want nothing yet", got)
		}
		now = now.Add(linkHoldLimit)
		if got := f.next(); got != string(fleet.OpenerUnknown) {
			t.Errorf("read past the bound = %q, want unknown", got)
		}
	}
	r.send("d1", "go on")
}

// The bound is counted from the first read that meets the entry, not from the
// write: a message can wait longer than the bound for its turn, with no line to
// hold until then.
func TestRecordFollow_TheBoundStartsWhenTheEntryAppears(t *testing.T) {
	r := newReleaseRig(t)
	r.d.SetDeliveryLinks(newMemLinks())
	f := &follower{t: t, d: r.d, ref: fleet.SessionRef{Machine: "testbox", ID: r.id}}
	f.next()

	sent := r.sends()
	done := make(chan struct{})
	go func() {
		defer close(done)
		waitFor(t, "the module to be handed the text", func() bool { return r.sends() > sent })
		r.advance(linkHoldLimit + 2*time.Second) // the wait for a turn
		if got := f.next(); got != "" {
			t.Errorf("read while it waits = %q, want nothing", got)
		}
		r.append(map[string]any{"type": "user", "uuid": "u-late", "sessionId": r.convID,
			"timestamp": stamp(r.d.now()),
			"message":   map[string]any{"role": "user", "content": "go on"}})
		if got := f.next(); got != "" {
			t.Errorf("first read of the entry = %q, want it held", got)
		}
	}()
	ctx, cancel := short(t)
	defer cancel()
	r.sendCtx(ctx, r.id, "go on", driver.SendOptions{HumanRelay: true, DeliveryID: "d1"})
	<-done
	if got := f.next(); got != "d1" {
		t.Errorf("read after the send = %q, want d1", got)
	}
}

// The event a follower waits on: the record does not grow when the send
// finishes, and a session.record still says to read again.
func TestRecordFollow_TheEndOfAHoldIsAnnounced(t *testing.T) {
	watch := newFakeWatchBackend()
	rig := newRecordEventRig(t, withWatchBackend(func() (watchBackend, error) { return watch, nil }))
	s := rig.subscribe()
	info, err := os.Stat(rig.path)
	if err != nil {
		t.Fatal(err)
	}
	rig.d.trackLink(linkWrite{
		link: driver.DeliveryLink{ID: "l1", Conversation: recordEventConv, TextSHA256: linkText("go on"), Written: rig.d.now()},
		src:  transcriptSource{path: rig.path, offset: info.Size()},
	})
	appendRecord(t, rig.path, mustJSONLine(t, userLineAt("u-held", "go on", rig.d.now().Add(time.Second))))
	watch.fire(rig.path)

	during, ok := rig.nextRecordEvent(s, 3*time.Second)
	if !ok {
		t.Fatal("no session.record event after the record grew")
	}
	page, err := readRecordAt(rig.path, during.Cursor, 20, rig.d.now())
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 1 {
		t.Fatalf("the cursor during the hold must be before the held entry; after it: %v", recordTexts(page))
	}

	rig.d.settleLink("l1") // nothing is written, and nothing fires
	after, ok := rig.nextRecordEvent(s, 3*time.Second)
	if !ok {
		t.Fatal("no session.record event when the hold ended")
	}
	page, err = readRecordAt(rig.path, after.Cursor, 20, rig.d.now())
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 0 {
		t.Fatalf("the cursor after the hold must be past the entry; after it: %v", recordTexts(page))
	}
}

// slowLinks is a store whose first write of a link takes long enough for a
// person to start typing.
type slowLinks struct {
	*memLinks
	during func()
}

func (l slowLinks) PutLink(link driver.DeliveryLink) string {
	if link.ID == "" {
		l.during()
	}
	return l.memLinks.PutLink(link)
}

// Making a link lists panes, looks up a process and writes to disk. All of it
// happens before the send reads the composer, so none of it sits between the
// read that finds it empty and the paste: what a person types meanwhile is seen.
func TestDeliveryLink_IsStoredBeforeTheComposerIsRead(t *testing.T) {
	r := newLinkRig(t)
	pane := r.d.laneLocate(context.Background(), r.ref).target.paneID
	typed := strings.Replace(idleFixtureFor("alpha"), "\n❯\n", "\n❯ half a thought\n", 1)
	r.d.SetDeliveryLinks(slowLinks{memLinks: r.store, during: func() { r.mux.setCapture(pane, typed) }})

	// A resume with nothing stranded pastes like any other send, so both.
	for name, how := range map[string][]func(*driver.SendOptions){"a send": nil, "a resume": {resume}} {
		r.mux.setCapture(pane, idleFixtureFor("alpha"))
		got := r.send("d1", "go on", how...)
		if got.Outcome != fleet.OutcomeRefused && got.Outcome != fleet.OutcomeDeferred {
			t.Errorf("%s: receipt = %+v, want the text kept out of a composer a person is typing into", name, got)
		}
		if n := r.mux.pasteLogLen(); n != 0 {
			t.Errorf("%s: pasted %d times onto typed text", name, n)
		}
		if links := r.store.all(); len(links) != 0 {
			t.Errorf("%s: a send that wrote nothing kept links %+v", name, links)
		}
	}
}

// A send refused for a composer in use stores no link: it is held and tried
// again every few seconds, and a stored link is a synced write.
func TestDeliveryLink_ARefusedSendStoresNothing(t *testing.T) {
	r := newLinkRig(t)
	pane := r.d.laneLocate(context.Background(), r.ref).target.paneID
	r.mux.setCapture(pane, strings.Replace(idleFixtureFor("alpha"), "\n❯\n", "\n❯ half a thought\n", 1))
	puts := 0
	r.d.SetDeliveryLinks(slowLinks{memLinks: r.store, during: func() { puts++ }})
	got := r.send("d1", "go on")
	if got.Outcome != fleet.OutcomeRefused && got.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("receipt = %+v, want the busy composer refusal", got)
	}
	if puts != 0 {
		t.Errorf("a refused send stored %d links", puts)
	}
}

// The lane path: the same hold while the module is still confirming, and a
// verdict of `unknown` is still checked against the transcript.
func TestRecordFollow_ALaneSendIsHeldAndCheckedEvenWhenUnknown(t *testing.T) {
	r := newReleaseRig(t)
	store := newMemLinks()
	r.d.SetDeliveryLinks(store)
	ref := fleet.SessionRef{Machine: "testbox", ID: r.id}
	f := &follower{t: t, d: r.d, ref: ref}
	f.next() // the turn already there

	sent := r.sends()
	done := make(chan struct{})
	go func() {
		defer close(done)
		waitFor(t, "the module to be handed the text", func() bool { return r.sends() > sent })
		r.append(map[string]any{"type": "user", "uuid": "u-lane", "sessionId": r.convID,
			"timestamp": stamp(time.Now()),
			"message":   map[string]any{"role": "user", "content": "go on"}})
		if got := f.next(); got != "" {
			t.Errorf("read during the send = %q, want nothing yet", got)
		}
	}()
	ctx, cancel := short(t)
	defer cancel()
	got := r.sendCtx(ctx, r.id, "go on", driver.SendOptions{HumanRelay: true, DeliveryID: "d1"})
	<-done
	if got.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("setup: receipt = %+v, want unknown", got)
	}
	if got := f.next(); got != "d1" {
		t.Errorf("read after the send = %q, want d1\nlinks: %+v", got, store.all())
	}
}

// A finish the service starts itself, pasting a write that never reached the
// composer, keeps the sender of that write and only one link.
func TestDeliveryLink_ARepasteWithNoCallerKeepsItsSender(t *testing.T) {
	const text = "the message that was lost"
	mux, d, ref := strandNeverRendered(t, text)
	store := newMemLinks()
	d.SetDeliveryLinks(store)
	id := store.PutLink(driver.DeliveryLink{Delivery: "d1", Runtime: d.runtime, Run: linkRun(d.laneLocate(context.Background(), ref).target),
		TextSHA256: linkText(text), Written: d.now()})
	d.mu.Lock()
	lost := d.stranded[ref.ID]
	lost.LinkID = id
	d.stranded[ref.ID] = lost
	d.mu.Unlock()

	got, err := d.Send(context.Background(), testCaller, ref, text, driver.SendOptions{Submit: true, ResumeIfStranded: true})
	if err != nil || got.Outcome != fleet.OutcomeQueued {
		t.Fatalf("resume = %+v, %v", got, err)
	}
	if n := pastesIn(mux.callsSnapshot()); n != 2 {
		t.Fatalf("pastes = %d, want the lost one and this one", n)
	}
	if links := store.all(); len(links) != 1 || links[0].Delivery != "d1" || links[0].ID == id {
		t.Errorf("links = %+v, want only the new write's, still d1", links)
	}
}
