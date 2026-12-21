package opencode

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/driver"
)

// What the driver asks of one runtime is bounded (muster #562): a runtime slow to
// answer a message read gets fewer overlapping reads, never more.

func anyQuery(string) bool { return true }

func messagePath(id string, query string) string {
	p := "/session/" + id + "/message"
	if query != "" {
		p += "?" + query
	}
	return p
}

// Callers of one path share one request while it is in flight, whatever their number.
func TestMessageReads_IdenticalConcurrentReadsShareOneRequest(t *testing.T) {
	f, d, ref := newRecordSession(t)
	f.addMessage(ref.ID, tUser("msg_u1", 1, "q"))
	known, _ := d.wasSeen(ref.ID)
	release := f.holdMessages()
	defer release()

	const callers = 20
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out []wireMessage
			errs <- d.do(context.Background(), known.srv, "GET", messagePath(ref.ID, "limit=32"), nil, &out)
		}()
	}
	waitFor(t, "the one read to reach the runtime", func() bool { return f.messageReads(anyQuery) >= 1 })
	time.Sleep(150 * time.Millisecond)
	if n := f.messageReads(anyQuery); n != 1 {
		t.Fatalf("%d callers of one path sent %d requests, want 1", callers, n)
	}
	release()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a sharer got %v", err)
		}
	}
	if n := f.messageReads(anyQuery); n != 1 {
		t.Fatalf("after the answer: %d requests, want 1", n)
	}
}

// A caller that runs out of time ends its own wait, not the request: the next one
// joins it, so a client that gives up and re-asks adds nothing to the runtime.
func TestMessageReads_ACallerGivingUpDoesNotCostASecondRequest(t *testing.T) {
	f, d, ref := newRecordSession(t)
	known, _ := d.wasSeen(ref.ID)
	release := f.holdMessages()
	defer release()
	path := messagePath(ref.ID, "limit=32")

	short, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	var out []wireMessage
	err := d.do(short, known.srv, "GET", path, nil, &out)
	if !isUnreachable(err) {
		t.Fatalf("a caller past its deadline got %v, want unreachable", err)
	}
	done := make(chan error, 1)
	go func() { done <- d.do(context.Background(), known.srv, "GET", path, nil, &out) }()
	time.Sleep(100 * time.Millisecond)
	release()
	if err := <-done; err != nil {
		t.Fatalf("the re-ask: %v", err)
	}
	if n := f.messageReads(anyQuery); n != 1 {
		t.Fatalf("a give-up and a re-ask sent %d requests, want 1", n)
	}
}

// A read that began before the record moved is not handed to a caller that arrives
// after: one read starts once the running one ends, and every later arrival shares it.
func TestMessageReads_AfterTheRecordMovedOneFreshReadServesEveryone(t *testing.T) {
	f, d, ref := newRecordSession(t)
	known, _ := d.wasSeen(ref.ID)
	release := f.holdMessages()
	defer release()
	path := messagePath(ref.ID, "limit=32")

	var wg sync.WaitGroup
	read := func() {
		defer wg.Done()
		var out []wireMessage
		_ = d.do(context.Background(), known.srv, "GET", path, nil, &out)
	}
	wg.Add(1)
	go read()
	waitFor(t, "the first read", func() bool { return f.messageReads(anyQuery) == 1 })
	known.srv.status.recordMoved() // a bus event said the record changed
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go read()
	}
	time.Sleep(150 * time.Millisecond)
	if n := f.messageReads(anyQuery); n != 1 {
		t.Fatalf("while the first read ran, %d requests were sent, want 1 (the fresh read waits its turn)", n)
	}
	release()
	wg.Wait()
	if n := f.messageReads(anyQuery); n != 2 {
		t.Fatalf("%d requests in all, want 2: the one that began before the change and one after it", n)
	}
	if peak := f.messagePeak(); peak != 1 {
		t.Fatalf("%d reads of one path were in flight at once, want 1", peak)
	}
}

// A read is announced as ended only after it has left its slot: a caller that wakes
// on the announcement and asks again must find an empty slot (or the read queued
// behind), never the finished read it was just handed (muster #681). The status
// cache's lock is held across the moment the runtime answers, so a driver that
// announces first has done so by the time the lock is looked at again, while the
// read is still in its slot; one that empties the slot first is still waiting for
// the lock and has announced nothing.
func TestMessageReads_AReadIsOutOfItsSlotBeforeItIsAnnouncedEnded(t *testing.T) {
	f, d, ref := newRecordSession(t)
	known, _ := d.wasSeen(ref.ID)
	release := f.holdMessages()
	defer release()
	path := messagePath(ref.ID, "limit=32")
	cache := &known.srv.status
	before := f.messageReads(anyQuery)

	done := make(chan error, 1)
	go func() {
		var out []wireMessage
		done <- d.do(context.Background(), known.srv, "GET", path, nil, &out)
	}()
	waitFor(t, "the read to reach the runtime", func() bool { return f.messageReads(anyQuery) == before+1 })

	cache.mu.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			cache.mu.Unlock()
		}
	}
	defer unlock()
	slot := cache.msgSlots[path]
	if slot == nil || slot.cur == nil {
		t.Fatal("the running read is not in its slot")
	}
	fl := slot.cur
	release()
	time.Sleep(200 * time.Millisecond) // the runtime has answered; the driver is at its next step
	announced := false
	select {
	case <-fl.done:
		announced = true
	default:
	}
	inSlot := cache.msgSlots[path] != nil && cache.msgSlots[path].cur == fl
	unlock()
	if announced && inSlot {
		t.Fatal("the read was announced as ended while still in its slot: a caller arriving now would be handed an answer read before it asked")
	}
	if err := <-done; err != nil {
		t.Fatalf("the caller: %v", err)
	}
	if fresh, start := cache.joinMessageRead(path); !start {
		t.Fatalf("a caller arriving after the read ended joined %+v, want a read of its own", fresh)
	} else {
		cache.endMessageRead(path, fresh)
	}
}

// The runtime is never asked for more than engineMaxInflight requests at once.
func TestEngineRequests_AreCappedPerRuntime(t *testing.T) {
	f, d, ref := newRecordSession(t)
	known, _ := d.wasSeen(ref.ID)
	release := f.holdMessages()
	defer release()

	const callers = engineMaxInflight * 3
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var out []wireMessage
			// a path of its own each, so none is shared
			_ = d.do(context.Background(), known.srv, "GET", messagePath(ref.ID, fmt.Sprintf("limit=%d", i+1)), nil, &out)
		}(i)
	}
	waitFor(t, "the cap to fill", func() bool { return f.messageReads(anyQuery) >= engineMaxInflight })
	time.Sleep(200 * time.Millisecond)
	if peak := f.messagePeak(); peak > engineMaxInflight {
		t.Fatalf("%d requests in flight to one runtime, cap is %d", peak, engineMaxInflight)
	}
	release()
	wg.Wait()
	if n := f.messageReads(anyQuery); n != callers {
		t.Fatalf("%d reads reached the runtime, want all %d once released", n, callers)
	}
}

// A burst of hints while a window's read is slow produces one read in flight, then
// one more for everything that arrived meanwhile — never one per window.
func TestSubscribe_RecordReadsNeverOverlapOnASlowRuntime(t *testing.T) {
	f, d, ref := newRecordSession(t)
	f.addMessage(ref.ID, tUser("msg_u1", 1, "q"))
	s := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })
	release := f.holdMessages()
	defer release()

	sessionReads := func() int {
		n := 0
		for _, r := range f.requestsSnapshot() {
			if r.method == "GET" && r.path == "/session/"+ref.ID {
				n++
			}
		}
		return n
	}
	f.emit(growthHint("message.part.delta", ref.ID))
	waitFor(t, "the window's read", func() bool { return f.messageReads(anyQuery) == 1 })
	sessionBase := sessionReads()
	// The runtime is slow; the model keeps streaming for several windows.
	for i := 0; i < 8; i++ {
		f.emit(growthHint("message.part.delta", ref.ID))
		time.Sleep(recordWindow)
	}
	if n := f.messageReads(anyQuery); n != 1 {
		t.Fatalf("%d record reads reached a slow runtime across 8 windows, want 1", n)
	}
	if n := sessionReads() - sessionBase; n != 0 {
		t.Fatalf("%d more session reads started while the window's read was still in flight, want 0", n)
	}
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 9, rSettled("answer", 3, 4)))
	release()
	p := recordPayload(t, next(t, s))
	if p.Cursor == "" {
		t.Fatal("no cursor on the event")
	}
	// The hints that arrived during the read are said once more, and then no more.
	waitFor(t, "the follow-up read", func() bool { return f.messageReads(anyQuery) >= 2 })
	time.Sleep(3 * recordWindow)
	if n := f.messageReads(anyQuery); n != 2 {
		t.Fatalf("%d record reads in all, want 2 (the slow one and one follow-up)", n)
	}
	if peak := f.messagePeak(); peak != 1 {
		t.Fatalf("%d record reads were in flight at once, want 1", peak)
	}
}

// Usage: a failed whole-history read is not repeated at once, and the lock is not
// held while the runtime is being asked.
func TestUsage_AFailedWholeReadFallsBackToTheTail(t *testing.T) {
	f := newFakeServer(t)
	clock := time.Now()
	d, err := newDriverWithOptions(t, f, withClock(func() time.Time { return clock }))
	if err != nil {
		t.Fatal(err)
	}
	ref := createOne(t, d, "/work/x", "k1")
	for i := 0; i < usageTailWindow+10; i++ {
		f.addMessage(ref.ID, tUser(fmt.Sprintf("msg_u%03d", i), int64(i+1), "q"))
	}
	known, _ := d.wasSeen(ref.ID)

	wholeNow := func() int { return f.messageReads(func(q string) bool { return q == "" }) }
	f.mu.Lock()
	f.messagesDown = true
	f.mu.Unlock()
	d.usageOf(context.Background(), known.srv, ref.ID, true)
	f.mu.Lock()
	f.messagesDown = false
	f.mu.Unlock()
	base := wholeNow() // the failed read, however many times the transport tried it

	before := f.messageReads(anyQuery)
	for i := 0; i < 5; i++ {
		d.usageOf(context.Background(), known.srv, ref.ID, true)
	}
	if got := wholeNow() - base; got != 0 {
		t.Fatalf("%d whole-history reads after one failed, want 0 while it is held off", got)
	}
	if got := f.messageReads(anyQuery) - before; got == 0 {
		t.Fatal("no tail read was made after the failure")
	}

	clock = clock.Add(usageWholeRetry + time.Second)
	d.usageOf(context.Background(), known.srv, ref.ID, true)
	if got := wholeNow() - base; got != 1 {
		t.Fatalf("%d whole reads after the hold-off ended, want 1", got)
	}
}

func TestUsage_AReadInFlightDoesNotHoldTheMemo(t *testing.T) {
	f, d, ref := newRecordSession(t)
	f.addMessage(ref.ID, tUser("msg_u1", 1, "q"))
	known, _ := d.wasSeen(ref.ID)
	release := f.holdMessages()
	defer release()

	done := make(chan struct{})
	go func() { d.usageOf(context.Background(), known.srv, ref.ID, true); close(done) }()
	waitFor(t, "the usage read", func() bool { return f.messageReads(anyQuery) == 1 })

	answered := make(chan struct{})
	go func() { _ = d.usageSnapshot(ref.ID, true); close(answered) }()
	select {
	case <-answered:
	case <-time.After(2 * time.Second):
		t.Fatal("a snapshot waited behind a usage read the runtime was slow to answer")
	}
	release()
	<-done
}

// A `since` cursor minted on an empty record is answered from the tail window, not a
// whole read.
func TestRecord_AnEmptyAnchorSinceReadsTheTail(t *testing.T) {
	f, d, ref := newRecordSession(t)
	cursor := getRecord(t, d, ref, "", 0).Next
	f.addMessage(ref.ID, tUser("msg_u1", 1, "hello"))
	f.addMessage(ref.ID, tAsst("msg_a1", 2, 9, rSettled("hi", 3, 4)))

	if got := getRecord(t, d, ref, cursor, 0); len(got.Messages) != 2 {
		t.Fatalf("a since read from an empty record's cursor answered %q, want both entries", shapes(got))
	}
	reqs := f.requestsSnapshot()
	last := reqs[len(reqs)-1]
	if last.query != fmt.Sprintf("limit=%d", turnsWindowStart) {
		t.Fatalf("the read asked %q, want the tail window", last.query)
	}
}
