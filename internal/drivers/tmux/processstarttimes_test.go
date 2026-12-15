package tmux

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/driver"
)

// #593: a cold listing asked the OS for one process start time per session. On
// a machine where a process spawn is the dear part, that was 94 % of a startup
// reconcile. These tests pin the shape of the fix: one batched read per listing,
// the same answers per pid, and nothing carried to the next listing.

// batchRig is n sessions, each with its own working directory and a per-process
// record the fake `ps` corroborates.
type batchRig struct {
	*conversationRig
	n int
}

func newBatchRig(t *testing.T, n int) *batchRig {
	t.Helper()
	r := &batchRig{conversationRig: newConversationRig(t), n: n}
	r.mux = &fakeMux{captures: map[string]string{}}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("s%d", i)
		cwd := fmt.Sprintf("/work/%d", i)
		pid := 1000 + i
		r.mux.sessions = append(r.mux.sessions, fakeSession{
			name: name, paneID: fmt.Sprintf("%%%d", 10+i), cwd: cwd, pid: pid, created: 1785600000 + int64(i), title: "2_1_220",
		})
		r.mux.captures[fmt.Sprintf("%%%d", 10+i)] = idleFixtureFor(name)
		r.ps.inner.set(pid, processStart)
		r.processRecord(pid, batchConv(i), cwd, processStart)
	}
	return r
}

func batchConv(i int) string { return fmt.Sprintf("0a0b0c0d-0000-4000-8000-%012d", i) }

func (r *batchRig) list(t *testing.T, d *Driver) map[string]string {
	t.Helper()
	got, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, s := range got.Items() {
		if s.Conversation != nil && s.Conversation.Known {
			ids[s.ID] = s.Conversation.ID
		}
	}
	return ids
}

func TestColdListingReadsEveryStartTimeInOneBatch(t *testing.T) {
	r := newBatchRig(t, 12)
	d := r.driver()
	ids := r.list(t, d)
	for i := 0; i < r.n; i++ {
		if got := ids[fmt.Sprintf("s%d", i)]; got != batchConv(i) {
			t.Errorf("session s%d resolved to %q, want %q", i, got, batchConv(i))
		}
	}
	if got := r.ps.calls(); got != 1 {
		t.Fatalf("a cold listing of %d sessions made %d `ps` calls, want 1 batched read", r.n, got)
	}
}

// The batch is this listing's alone. A listing whose lookups all hit the memo
// asks nothing, and a fresh driver's cold listing asks again: the start times are
// never held from one listing to the next (#116).
func TestBatchedStartTimesAreNotCarriedToTheNextListing(t *testing.T) {
	r := newBatchRig(t, 5)
	d := r.driver()
	r.list(t, d)
	if got := r.ps.calls(); got != 1 {
		t.Fatalf("first listing made %d calls, want 1", got)
	}
	r.list(t, d) // every lookup hits the memo
	if got := r.ps.calls(); got != 1 {
		t.Errorf("a listing served from the memo made %d further calls, want 0", got-1)
	}
	r.list(t, r.driver()) // a cold one: reads again
	if got := r.ps.calls(); got != 2 {
		t.Errorf("a second cold listing must read the OS again; total calls = %d, want 2", got)
	}
}

// A pid the OS has no process for is that session's answer alone: the others in
// the same batch still resolve, and it still costs one read.
func TestBatchedStartTimesAMissingPIDDoesNotSpoilTheOthers(t *testing.T) {
	r := newBatchRig(t, 4)
	r.ps.inner.remove(1001)
	ids := r.list(t, r.driver())
	if _, ok := ids["s1"]; ok {
		t.Errorf("s1's process is gone, its record must not corroborate: %v", ids)
	}
	for _, i := range []int{0, 2, 3} {
		if ids[fmt.Sprintf("s%d", i)] != batchConv(i) {
			t.Errorf("s%d must still resolve, got %v", i, ids)
		}
	}
	if got := r.ps.calls(); got != 1 {
		t.Errorf("made %d calls, want 1", got)
	}
}

// If the batched read cannot be made at all, each session is asked about on its
// own, as before: slower, with the same answers.
func TestBatchedStartTimesFallBackToOnePerPIDWhenTheBatchFails(t *testing.T) {
	r := newBatchRig(t, 4)
	failBatch := func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), ",") {
			r.ps.mu.Lock()
			r.ps.n++
			r.ps.mu.Unlock()
			return nil, fmt.Errorf("ps: argument list refused")
		}
		return r.ps.exec(ctx, bin, args...)
	}
	d := New("testbox",
		withExec(r.mux.exec),
		withPSExec(failBatch),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(r.records),
		WithProcessSessionsRoot(r.sessions),
	)
	ids := r.list(t, d)
	for i := 0; i < r.n; i++ {
		if ids[fmt.Sprintf("s%d", i)] != batchConv(i) {
			t.Errorf("s%d must resolve through the per-pid fallback, got %v", i, ids)
		}
	}
	if got := r.ps.calls(); got != 1+r.n {
		t.Errorf("made %d calls, want the failed batch plus one per session (%d)", got, 1+r.n)
	}
}

func TestListingStartTimesReadsOnceAndOnlyWhenAsked(t *testing.T) {
	ps := &countingPS{inner: &fakePS{}}
	ps.inner.set(7, processStart)
	ps.inner.set(8, processStart.Add(time.Minute))
	d := New("testbox", withPSExec(ps.exec))

	idle := d.newListingStartTimes([]int{7, 8})
	if ps.calls() != 0 {
		t.Fatal("building the batch must not read anything")
	}
	idle.note(context.Background())

	l := d.newListingStartTimes([]int{7, 8})
	for pid, want := range map[int]time.Time{7: processStart, 8: processStart.Add(time.Minute)} {
		got, err := l.startedAt(context.Background(), pid)
		if err != nil || !got.Equal(want) {
			t.Errorf("pid %d: got %v, %v; want %v", pid, got, err, want)
		}
	}
	if ps.calls() != 1 {
		t.Errorf("two pids made %d reads, want 1", ps.calls())
	}
	if _, err := l.startedAt(context.Background(), 9); err == nil {
		t.Error("a pid outside the batch is asked for on its own, and 9 does not exist")
	}
	if ps.calls() != 2 {
		t.Errorf("an unbatched pid should cost its own read, calls = %d", ps.calls())
	}
	// A second listing's batch reads afresh.
	d.newListingStartTimes([]int{7}).startedAt(context.Background(), 7) //nolint:errcheck
	if ps.calls() != 3 {
		t.Errorf("a new listing's batch must read the OS again, calls = %d", ps.calls())
	}
}

func TestParsePIDStartTimes(t *testing.T) {
	out := "  412 Fri Aug 28 09:01:02 2026\n" +
		"90210 Mon Jan  2 15:04:05 2006\n" +
		"\n" +
		"  77 not a time at all\n" +
		"garbage\n"
	rows := parsePIDStartTimes(out)
	if got := rows[412]; got.err != nil || got.at.Day() != 28 {
		t.Errorf("412: %+v", got)
	}
	if got := rows[90210]; got.err != nil || got.at.Day() != 2 || got.at.Hour() != 15 {
		t.Errorf("a single-digit padded day must parse: %+v", got)
	}
	if got, ok := rows[77]; !ok || got.err == nil {
		t.Errorf("an unparseable row is that pid's own error: %+v", got)
	}
	if len(rows) != 3 {
		t.Errorf("rows = %v", rows)
	}
}

func TestProcessStartTimesChunksALargeFleet(t *testing.T) {
	ps := &countingPS{inner: &fakePS{}}
	pids := make([]int, 0, processStartTimesChunk*2+1)
	for i := 0; i < processStartTimesChunk*2+1; i++ {
		pids = append(pids, 5000+i)
		ps.inner.set(5000+i, processStart)
	}
	d := New("testbox", withPSExec(ps.exec))
	rows, err := d.processStartTimes(context.Background(), pids)
	if err != nil || len(rows) != len(pids) {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	if ps.calls() != 3 {
		t.Errorf("%d pids made %d reads, want 3 chunks", len(pids), ps.calls())
	}
}
