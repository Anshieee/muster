package kit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// feedBuilder numbers frames the way a relaying entry does.
type feedBuilder struct {
	frames              []Frame
	cursor, origin      int64
	mark, promptMark    int
	originEpoch, sessID string
}

func newFeedBuilder() *feedBuilder {
	return &feedBuilder{originEpoch: "p1", sessID: "sess-1", origin: 10}
}

func (b *feedBuilder) add(kind, payload string, relayed bool) *feedBuilder {
	b.cursor++
	f := Frame{Cursor: b.cursor, Epoch: "e1", Machine: "peer", Kind: kind, Payload: json.RawMessage(payload)}
	if relayed {
		b.origin++
		f.Origin = &Origin{Cursor: b.origin, Epoch: b.originEpoch}
	}
	b.frames = append(b.frames, f)
	return b
}

func (b *feedBuilder) state(relayed bool) *feedBuilder {
	return b.add(FrameSessionState, `{"ref":{"id":"`+b.sessID+`"}}`, relayed)
}
func (b *feedBuilder) source(status string, relayed bool) *feedBuilder {
	return b.add(FrameSourceStatus, `{"status":"`+status+`"}`, relayed)
}
func (b *feedBuilder) resync(reason string) *feedBuilder {
	return b.add(FrameControlResync, `{"reason":"`+reason+`"}`, true)
}

// expired is a resync a peer writes for one subscriber: it has no coordinate.
func (b *feedBuilder) expired() *feedBuilder {
	b.add(FrameControlResync, `{"reason":"cursor_expired"}`, false)
	b.frames[len(b.frames)-1].Origin = &Origin{Epoch: b.originEpoch}
	return b
}
func (b *feedBuilder) restart() *feedBuilder { b.mark = len(b.frames); return b }
func (b *feedBuilder) prompt() *feedBuilder  { b.promptMark = len(b.frames); return b }

func (b *feedBuilder) observed() PeerRestart {
	return PeerRestart{
		Frames: b.frames, Mark: b.mark, PromptMark: b.promptMark, Peer: "peer", SessionID: b.sessID,
		BeforeEpoch: "p1", AfterEpoch: b.originEpoch, PeerListedOK: true,
	}
}

func TestJudgePeerRestart(t *testing.T) {
	start := func() *feedBuilder { return newFeedBuilder().state(true).restart() }
	down := func() *feedBuilder { return start().source(SourceUnreachable, false) }
	clean := func() *feedBuilder { return down().source(SourceOK, true).resync(ResyncFeedGap) }
	end := func(b *feedBuilder) PeerRestart { return b.prompt().state(true).observed() }

	cases := []struct {
		name string
		o    PeerRestart
		fail string // "" is a pass
		note string
	}{
		{name: "clean restart", o: end(clean())},
		{name: "repeated unreachable and a relayed degraded", o: end(down().
			source(SourceUnreachable, false).source(SourceUnreachable, false).
			source(SourceDegraded, true).source(SourceOK, true).resync(ResyncFeedGap))},
		{name: "a further degraded then ok pair", o: end(clean().
			source(SourceDegraded, true).source(SourceOK, true).resync(ResyncFeedGap))},
		{name: "a second resync with no pair", o: end(clean().resync(ResyncFeedGap)), fail: "feed_gap resyncs"},
		{name: "cursor_expired as well", o: end(down().expired().source(SourceOK, true).resync(ResyncFeedGap)),
			note: "announced twice"},
		{name: "cursor_expired instead", o: end(down().expired()), note: "alone"},
		{name: "cursor_expired twice", o: end(down().expired().expired()), fail: "at most one"},
		{name: "no resync at all", o: end(down().source(SourceOK, true)), fail: "silent gap"},
		{name: "never unreachable", o: end(start().source(SourceOK, true).resync(ResyncFeedGap)), fail: "unreachable"},
		{name: "resync before ok", o: end(down().resync(ResyncFeedGap).source(SourceOK, true)), fail: "before the peer read ok"},
		{name: "no state after the prompt", o: clean().prompt().observed(), fail: "session.state"},
	}
	epoch := end(down().source(SourceOK, true).resync("epoch_changed"))
	epoch.AfterEpoch = "p2"
	listed := end(clean())
	listed.PeerListedOK = false
	cases = append(cases,
		struct {
			name       string
			o          PeerRestart
			fail, note string
		}{name: "a new sequence", o: epoch, fail: "new sequence"},
		struct {
			name       string
			o          PeerRestart
			fail, note string
		}{name: "not listed ok", o: listed, fail: "machine list"},
	)

	for _, c := range cases {
		notes, err := JudgePeerRestart(c.o)
		switch {
		case c.fail == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.fail != "" && (err == nil || !strings.Contains(err.Error(), c.fail)):
			t.Errorf("%s: err = %v, want %q", c.name, err, c.fail)
		}
		if got := strings.Join(notes, "; "); c.fail == "" && ((c.note == "") != (got == "") || !strings.Contains(got, c.note)) {
			t.Errorf("%s: notes = %q, want %q", c.name, got, c.note)
		}
	}
}

func TestJudgePeerRestartFindsDuplicates(t *testing.T) {
	build := func() *feedBuilder {
		return newFeedBuilder().state(true).restart().source(SourceUnreachable, false).
			source(SourceOK, true).resync(ResyncFeedGap).prompt().state(true)
	}
	// Equal payloads under new cursors are not duplicates.
	b := build().state(true).state(true)
	if _, err := JudgePeerRestart(b.observed()); err != nil {
		t.Fatalf("equal payloads: %v", err)
	}
	judge := func(name, want string, change func(f []Frame)) {
		t.Helper()
		b := build()
		change(b.frames)
		_, err := JudgePeerRestart(b.observed())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
	}
	last := func(f []Frame) *Frame { return &f[len(f)-1] }
	judge("repeated origin", "delivered twice", func(f []Frame) { last(f).Origin.Cursor = f[0].Origin.Cursor })
	judge("origin going back", "arrived after", func(f []Frame) { last(f).Origin.Cursor = f[0].Origin.Cursor - 1 })
	judge("entry cursor repeated", "entry cursor", func(f []Frame) { last(f).Cursor = f[len(f)-2].Cursor })
	judge("entry epoch changed", "epoch changed", func(f []Frame) { last(f).Epoch = "e2" })
}

func TestOpenFeedReadsFramesAndSaysWhenItEnds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		for i := 1; i <= 2; i++ {
			fmt.Fprintf(w, "id: %d\nevent: session.state\ndata: {\"cursor\":%d,\"epoch\":\"e\",\"kind\":\"session.state\","+
				"\"origin\":{\"cursor\":%d,\"epoch\":\"p\"}}\n\n", i, i, i+100)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	feed, err := NewClient(srv.URL, "tok", 0).OpenFeed(ctx, "/v1/events")
	if err != nil {
		t.Fatalf("OpenFeed: %v", err)
	}
	defer feed.Close()
	if !feed.WaitFor(ctx, 2*time.Second, func(f []Frame) bool { return len(f) == 2 }) {
		t.Fatalf("frames = %+v", feed.Frames())
	}
	if f := feed.Frames()[1]; f.Cursor != 2 || f.Origin == nil || f.Origin.Cursor != 102 {
		t.Errorf("frame = %+v", f)
	}
	if feed.WaitFor(ctx, 2*time.Second, func([]Frame) bool { return false }) || feed.Err() == nil {
		t.Errorf("an ended stream is not reported")
	}
	if _, err := NewClient(srv.URL, "no", 0).OpenFeed(ctx, "/v1/events"); err == nil {
		t.Errorf("a refused attach opened")
	}
}
