package kit

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The entry's event feed, read for D3: every frame is kept, because what the
// case judges is what did NOT arrive as much as what did.

// Origin is a relayed frame's coordinates in the sequence of the service that
// produced it.
type Origin struct {
	Cursor int64  `json:"cursor"`
	Epoch  string `json:"epoch"`
}

// Frame is one event of `GET /v1/events`.
type Frame struct {
	Cursor  int64           `json:"cursor"`
	Epoch   string          `json:"epoch"`
	Machine MachineID       `json:"machine"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
	Origin  *Origin         `json:"origin"`
}

// The frame kinds and payload values D3 reads.
const (
	FrameSessionState  = "session.state"
	FrameSourceStatus  = "source.status"
	FrameControlResync = "control.resync"

	SourceOK          = "ok"
	SourceDegraded    = "degraded"
	SourceUnreachable = "unreachable"

	ResyncFeedGap       = "feed_gap"
	ResyncCursorExpired = "cursor_expired"
)

// SourceState is a source.status frame's status, else "".
func (f Frame) SourceState() string {
	if f.Kind != FrameSourceStatus {
		return ""
	}
	var p struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(f.Payload, &p)
	return p.Status
}

// ResyncReason is a control.resync frame's reason, else "".
func (f Frame) ResyncReason() string {
	if f.Kind != FrameControlResync {
		return ""
	}
	var p struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(f.Payload, &p)
	return p.Reason
}

// Feed is an open event stream and every frame it has delivered.
type Feed struct {
	mu     sync.Mutex
	frames []Frame
	err    error // why the stream ended; nil while it is open

	cancel context.CancelFunc
	done   chan struct{}
}

// OpenFeed attaches to an event stream. path is `/v1/events` with its query; no
// cursor is sent, so the attach is a fresh one. The stream outlives any client
// timeout and ends with Close or when the service ends it.
func (c *Client) OpenFeed(ctx context.Context, path string) (*Feed, error) {
	sctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(sctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4000))
		resp.Body.Close()
		cancel()
		return nil, &StatusError{Status: resp.StatusCode, Body: raw}
	}
	f := &Feed{cancel: cancel, done: make(chan struct{})}
	go f.read(resp.Body)
	return f, nil
}

func (f *Feed) read(body io.ReadCloser) {
	defer close(f.done)
	defer body.Close()
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		var fr Frame
		err := json.Unmarshal([]byte(strings.TrimSpace(rest)), &fr)
		f.mu.Lock()
		if err != nil {
			// A frame that cannot be read may be the duplicate or the resync
			// the case is looking for: the reading is no longer complete.
			f.err = fmt.Errorf("unreadable frame: %w", err)
			f.mu.Unlock()
			return
		}
		f.frames = append(f.frames, fr)
		f.mu.Unlock()
	}
	f.mu.Lock()
	if f.err = sc.Err(); f.err == nil {
		f.err = errors.New("the service ended the stream")
	}
	f.mu.Unlock()
}

// Frames returns a copy of what has arrived, oldest first.
func (f *Feed) Frames() []Frame {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Frame(nil), f.frames...)
}

// Len is how many frames have arrived. It marks a position in Frames.
func (f *Feed) Len() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.frames)
}

// Err is why the stream ended, or nil while it is open.
func (f *Feed) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// WaitFor polls until pred holds over the frames, the budget is spent, the
// stream has ended or ctx is done. It reports whether pred held.
func (f *Feed) WaitFor(ctx context.Context, budget time.Duration, pred func([]Frame) bool) bool {
	deadline := time.Now().Add(budget)
	for {
		ended := f.Err() != nil
		if pred(f.Frames()) {
			return true
		}
		if ended || time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Close ends the stream.
func (f *Feed) Close() {
	f.cancel()
	select {
	case <-f.done:
	case <-time.After(2 * time.Second):
	}
}

// PeerRestart is what D3 observed: one stream held open on the entry across a
// restart of a peer.
type PeerRestart struct {
	Frames []Frame
	// Mark is the index of the first frame that arrived after the restart was
	// issued; PromptMark, of the first after the new prompt that followed it.
	Mark, PromptMark int
	Peer             MachineID
	SessionID        string
	// BeforeEpoch and AfterEpoch are the peer's own health epoch either side of
	// the restart: they say whether its sequence was carried over.
	BeforeEpoch, AfterEpoch string
	// PeerListedOK says the entry's machine list reads `ok` for the peer at the
	// end.
	PeerListedOK bool
}

// JudgePeerRestart is D3's verdict. A peer restart must be announced on the
// entry's stream and nothing may be delivered twice: at least one `unreachable`,
// then `ok`, then exactly one `control.resync` with reason `feed_gap` (one more
// for each further `degraded` then `ok` pair, since each runtime has its own
// subscription), and a later prompt's state frame. A peer that stopped without
// saving its last cursor announces `cursor_expired` as well, or instead; that is
// a pass with a note, as the gap was announced.
func JudgePeerRestart(o PeerRestart) (notes []string, err error) {
	problems := duplicates(o.Frames)
	fail := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }

	sameEpoch := o.BeforeEpoch == o.AfterEpoch
	if !sameEpoch {
		fail("the peer started a new sequence")
	}

	var unreachable, restored, pending bool
	var feedGaps, extra, expired, otherResync int
	for _, f := range after(o.Frames, o.Mark) {
		if f.Machine != o.Peer {
			continue
		}
		switch f.SourceState() {
		case SourceUnreachable:
			unreachable = true
		case SourceDegraded:
			pending = restored
		case SourceOK:
			if !unreachable {
				continue
			}
			if restored && pending {
				extra++
				pending = false
			}
			restored = true
		}
		switch f.ResyncReason() {
		case "":
		case ResyncFeedGap:
			if !restored {
				fail("a feed_gap resync arrived before the peer read ok again")
			}
			feedGaps++
		case ResyncCursorExpired:
			expired++
		default:
			otherResync++
		}
	}
	if !unreachable {
		fail("the feed never marked the peer unreachable")
	}
	if expired > 1 {
		fail("%d cursor_expired resyncs, at most one is expected", expired)
	}
	switch {
	case feedGaps == 0 && expired == 0 && (sameEpoch || otherResync == 0):
		fail("a silent gap: no control.resync announced the restart")
	case feedGaps == 0 && expired > 0 && !restored:
		notes = append(notes, "the gap was announced by cursor_expired alone: the peer stopped without saving its last cursor")
	default:
		if !restored {
			fail("the feed never said the peer was ok again")
		}
		if feedGaps != 1+extra {
			fail("%d feed_gap resyncs, want %d (one, plus one per further degraded then ok pair; a runtime that registered late would add one)", feedGaps, 1+extra)
		}
		if expired > 0 {
			notes = append(notes, "cursor_expired arrived as well: the gap was announced twice")
		}
	}

	state := false
	for _, f := range after(o.Frames, o.PromptMark) {
		if f.Machine == o.Peer && f.Kind == FrameSessionState && strings.Contains(string(f.Payload), o.SessionID) {
			state = true
			break
		}
	}
	if !state {
		fail("no session.state frame for the session after a new prompt")
	}
	if !o.PeerListedOK {
		fail("the machine list does not read ok for the peer at the end")
	}

	if len(problems) > 0 {
		return notes, errors.New(strings.Join(problems, "; "))
	}
	return notes, nil
}

func after(frames []Frame, mark int) []Frame {
	if mark < 0 || mark > len(frames) {
		return nil
	}
	return frames[mark:]
}

// duplicates checks the whole stream: the entry's epoch does not change and its
// cursor only rises, and no relayed coordinate appears twice or goes back.
// Frames with no origin, or a zero origin cursor (a resync made for one
// subscriber), have no coordinate to repeat. Equal payloads under different
// cursors are not duplicates.
func duplicates(frames []Frame) []string {
	var problems []string
	var epoch string
	var cursor int64
	type source struct {
		machine MachineID
		epoch   string
	}
	seen := map[source]map[int64]bool{}
	last := map[source]int64{}
	for _, f := range frames {
		if f.Cursor > 0 {
			switch {
			case epoch == "":
				epoch = f.Epoch
			case f.Epoch != epoch:
				problems = append(problems, "the entry's epoch changed on an open stream")
				epoch, cursor = f.Epoch, 0
			}
			if f.Cursor <= cursor {
				problems = append(problems, fmt.Sprintf("entry cursor %d arrived after %d", f.Cursor, cursor))
			}
			cursor = f.Cursor
		}
		if f.Origin == nil || f.Origin.Cursor == 0 {
			continue
		}
		s := source{f.Machine, f.Origin.Epoch}
		if seen[s] == nil {
			seen[s] = map[int64]bool{}
		}
		switch {
		case seen[s][f.Origin.Cursor]:
			problems = append(problems, fmt.Sprintf("a frame was delivered twice (origin cursor %d)", f.Origin.Cursor))
		case f.Origin.Cursor < last[s]:
			problems = append(problems, fmt.Sprintf("origin cursor %d arrived after %d", f.Origin.Cursor, last[s]))
		}
		seen[s][f.Origin.Cursor] = true
		last[s] = max(last[s], f.Origin.Cursor)
	}
	return problems
}
