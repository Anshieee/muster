package tmux

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/state"
)

// Every fixture here is SYNTHETIC, like record_test.go's: the entry shapes were
// read off the runtime's own writer, the words were made up for this file, and
// no test reads a real transcript.
//
// The index (recordindex.go) is a cache and never an authority: the property
// these tests hold it to is that a page read through it is the page the plain
// reader would have read, plus the two things it may do that the plain reader
// cannot — survive a truncated or replaced file by rebuilding, and be dropped
// with a session.

// newIndexStore is an index store backed by a fresh state directory, the shape
// a driver's New builds from its state store (muster #651).
func newIndexStore(t *testing.T) *recIndexStore {
	t.Helper()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ix := newRecIndexStore(st)
	if ix == nil {
		t.Fatal("a state store with a directory gave no index store")
	}
	return ix
}

// pageKey is what one page shows, in a form both readers produce identically:
// the entries, the hasOlder answer, and both cursors.
func pageKey(p fleet.RecordPage) string {
	older := "<nil>"
	if p.HasOlder != nil {
		older = fmt.Sprintf("%v", *p.HasOlder)
	}
	return recs(p) + "|older=" + older + "|prev=" + p.Prev + "|next=" + p.Next
}

// walkIndexBack walks a record from its newest page back to its first, through
// the index, as readBack does through the plain reader.
func walkIndexBack(t *testing.T, p, session string, ix *recIndexStore, limit int, now time.Time) []fleet.RecordPage {
	t.Helper()
	var pages []fleet.RecordPage
	pg, err := readRecordAtIdx(p, "", limit, now, session, ix)
	if err != nil {
		t.Fatalf("limit %d: newest page: %v", limit, err)
	}
	for n := 0; ; n++ {
		if n > 500 {
			t.Fatalf("limit %d: backward paging does not end", limit)
		}
		if len(pg.Messages) > limit {
			t.Fatalf("limit %d: page holds %d messages", limit, len(pg.Messages))
		}
		if pg.HasOlder == nil {
			t.Fatalf("limit %d: page %d states no hasOlder", limit, n)
		}
		pages = append(pages, pg)
		if !*pg.HasOlder {
			return pages
		}
		if pg.Prev == "" {
			t.Fatalf("limit %d: hasOlder without a prev cursor", limit)
		}
		if pg, err = readRecordBeforeIdx(p, pg.Prev, limit, session, ix); err != nil {
			t.Fatalf("limit %d: before page %d: %v", limit, n, err)
		}
	}
}

// A record read through the index is exactly the record read the plain way, at
// every page size and in both directions: same entries, same hasOlder, same
// cursors. The fixture carries every shape the index counts — a call paired on
// the same line run, a call paired across a gap, a running call, an orphan
// result, an image and an absorbed (queued) message — and a sub-task beside it.
func TestRecordIndex_MatchesPlainReader(t *testing.T) {
	img := pngData()
	p := writeTurnsRecord(t,
		user(t, 1, "start", nil),
		assistant(t, 2, textBlock("hello")),
		toolUse(t, 3, "t1", "Bash", map[string]any{"command": "make"}),
		toolResult(t, 4, "t1", "built", false),
		assistant(t, 5, textBlock("built it")),
		toolUse(t, 6, "t2", "Read", map[string]any{"path": "x"}),
		assistant(t, 7, textBlock("reading")),
		assistant(t, 8, textBlock("still reading")),
		toolResult(t, 9, "t2", "contents", false),
		userBlocks(t, 10, nil, textBlock("inline"), imageBlockOf("image/png", img)),
		toolUse(t, 11, "t3", "Grep", map[string]any{"q": "x"}),
		toolResult(t, 12, "nowhere", "orphan", false),
		jsonLine(t, map[string]any{"type": "attachment", "timestamp": tsAt(13),
			"attachment": map[string]any{"type": "queued_command", "content": "queued while busy"}}),
		user(t, 14, "after queue", nil),
		assistant(t, 15, textBlock("done")),
	)
	writeSub(t, p, "a1", "t2", false, mustUTC("2026-10-04T10:30:00.000Z"),
		subUser(t, "a1", 5, "go"),
		subAssistant(t, "a1", 6, map[string]any{"type": "tool_use", "id": "in-1", "name": "G", "input": map[string]any{}}),
		subToolResult(t, "a1", 7, "in-1", "sub result"),
		subAssistant(t, "a1", 8, textBlock("sub done")),
	)

	now := mustUTC("2026-10-04T10:59:00.000Z")
	ix := newIndexStore(t)
	for _, limit := range []int{1, 2, 3, 5, 50} {
		plain := readBack(t, p, limit, now)
		idx := walkIndexBack(t, p, "conv-1", ix, limit, now)
		if len(plain) != len(idx) {
			t.Fatalf("limit %d: plain read %d pages, index read %d", limit, len(plain), len(idx))
		}
		for i := range plain {
			if got, want := pageKey(idx[i]), pageKey(plain[i]); got != want {
				t.Fatalf("limit %d: page %d (newest first)\n plain: %s\n index: %s", limit, i, want, got)
			}
		}
	}
}

// A record cut back to fewer lines is not served from the index of the longer
// file: the index rebuilds and the page is what the cut file holds.
func TestRecordIndex_RebuildsOnTruncation(t *testing.T) {
	p := writeTurnsRecord(t,
		user(t, 1, "one", nil),
		assistant(t, 2, textBlock("two")),
		user(t, 3, "three", nil),
		assistant(t, 4, textBlock("four")),
		user(t, 5, "five", nil),
		assistant(t, 6, textBlock("six")),
	)
	now := mustUTC("2026-10-04T10:59:00.000Z")
	ix := newIndexStore(t)
	if _, err := readRecordAtIdx(p, "", 10, now, "conv-1", ix); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if err := os.WriteFile(p, []byte(strings.Join(lines[:3], "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	plain, err := readRecordAt(p, "", 10, now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := readRecordAtIdx(p, "", 10, now, "conv-1", ix)
	if err != nil {
		t.Fatal(err)
	}
	if pageKey(got) != pageKey(plain) {
		t.Fatalf("after truncation: index %s, plain %s", pageKey(got), pageKey(plain))
	}
	if recs(got) != "text:user:one|text:assistant:two|text:user:three" {
		t.Fatalf("after truncation the page is %s", recs(got))
	}
}

// A record replaced under the same path (a /clear or a relaunch) is not served
// from the index of the file it replaced: the head fingerprint differs and the
// index rebuilds.
func TestRecordIndex_RebuildsOnReplacement(t *testing.T) {
	p := writeTurnsRecord(t,
		user(t, 1, "alpha one", nil),
		assistant(t, 2, textBlock("alpha two")),
		user(t, 3, "alpha three", nil),
	)
	now := mustUTC("2026-10-04T10:59:00.000Z")
	ix := newIndexStore(t)
	if _, err := readRecordAtIdx(p, "", 10, now, "conv-1", ix); err != nil {
		t.Fatal(err)
	}

	replaced := []string{
		user(t, 1, "beta one", nil),
		assistant(t, 2, textBlock("beta two")),
		user(t, 3, "beta three", nil),
		assistant(t, 4, textBlock("beta four")),
	}
	if err := os.WriteFile(p, []byte(strings.Join(replaced, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	plain, err := readRecordAt(p, "", 10, now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := readRecordAtIdx(p, "", 10, now, "conv-1", ix)
	if err != nil {
		t.Fatal(err)
	}
	if pageKey(got) != pageKey(plain) {
		t.Fatalf("after replacement: index %s, plain %s", pageKey(got), pageKey(plain))
	}
	if strings.Contains(recs(got), "alpha") {
		t.Fatalf("stale entries after replacement: %s", recs(got))
	}
}

// A closed session's index is removed with the session's state, in memory and on
// disk (killCorroborated's drop, muster #651).
func TestRecordIndex_DropRemovesIt(t *testing.T) {
	p := writeTurnsRecord(t, user(t, 1, "one", nil), assistant(t, 2, textBlock("two")))
	now := mustUTC("2026-10-04T10:59:00.000Z")
	ix := newIndexStore(t)
	if _, err := readRecordAtIdx(p, "", 10, now, "conv-1", ix); err != nil {
		t.Fatal(err)
	}
	path := recordIndexPathFor(ix.dir, "conv-1")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the index was not written for the read: %v", err)
	}

	ix.drop("conv-1")

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("drop left the index on disk: %v", err)
	}
	ix.mu.Lock()
	_, inMem := ix.mem["conv-1"]
	ix.mu.Unlock()
	if inMem {
		t.Fatal("drop left the index in memory")
	}
}

// A sweep removes the on-disk index no live session owns, once it is past its
// grace, and keeps the one a live session does own.
func TestRecordIndex_SweepRemovesStaleKeepsLive(t *testing.T) {
	p := writeTurnsRecord(t, user(t, 1, "one", nil), assistant(t, 2, textBlock("two")))
	now := mustUTC("2026-10-04T10:59:00.000Z")
	ix := newIndexStore(t)

	for _, session := range []string{"conv-1", "conv-2"} {
		if _, err := readRecordAtIdx(p, "", 10, now, session, ix); err != nil {
			t.Fatal(err)
		}
	}
	stale := recordIndexPathFor(ix.dir, "conv-1")
	live := recordIndexPathFor(ix.dir, "conv-2")
	old := now.Add(-2 * recordIndexGrace)
	for _, path := range []string{stale, live} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	ix.sweep(map[string]bool{live: true}, now)

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("sweep left the stale index: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("sweep removed a live session's index: %v", err)
	}
	ix.mu.Lock()
	_, staleInMem := ix.mem["conv-1"]
	_, liveInMem := ix.mem["conv-2"]
	ix.mu.Unlock()
	if staleInMem {
		t.Error("sweep left the stale index in memory")
	}
	if !liveInMem {
		t.Error("sweep forgot a live session's index")
	}
}

// writeIndexBigRecord writes n synthetic text lines, each over a kilobyte, with
// properly spaced timestamps (tsAt's minute field overflows past an hour). It is
// distinct from recordsources_test.go's writeBigRecord, which sizes a file by
// bytes for the empty-`since` cost test.
func writeIndexBigRecord(t *testing.T, n int) string {
	t.Helper()
	base := time.Date(2026, 10, 4, 10, 0, 0, 0, time.UTC)
	text := strings.Repeat("lorem ipsum dolor sit amet ", 40)
	var b strings.Builder
	b.Grow(n * 1200)
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Second).Format("2006-01-02T15:04:05.000Z")
		b.WriteString(`{"type":"assistant","timestamp":"`)
		b.WriteString(ts)
		b.WriteString(`","isSidechain":false,"message":{"role":"assistant","model":"model-x","content":[{"type":"text","text":"`)
		b.WriteString(text)
		b.WriteString(`"}]}}`)
		b.WriteByte('\n')
	}
	p := filepath.Join(t.TempDir(), "conv-1.jsonl")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// On a record of tens of megabytes a newest page and a before= page cost the
// bytes they return, not a rescan of the file (muster #651). The index is built
// once and then warm, so the page reads are what is timed.
func TestRecordIndex_NewestAndBeforePagesAreFast(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 60 MB+ fixture")
	}
	p := writeIndexBigRecord(t, 55000) // ~66 MB
	now := time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)
	ix := newIndexStore(t)
	const limit = 100

	// Warm: the first read builds the index (and writes it back once).
	warm, err := readRecordAtIdx(p, "", limit, now, "conv-1", ix)
	if err != nil {
		t.Fatal(err)
	}
	if warm.Prev == "" {
		t.Fatal("a 55000-entry record offers no older page")
	}

	start := time.Now()
	newest, err := readRecordAtIdx(p, "", limit, now, "conv-1", ix)
	newestFor := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if newestFor > 50*time.Millisecond {
		t.Errorf("newest page took %v, want under 50ms", newestFor)
	}
	if len(newest.Messages) != limit {
		t.Errorf("newest page holds %d messages, want %d", len(newest.Messages), limit)
	}

	start = time.Now()
	before, err := readRecordBeforeIdx(p, newest.Prev, limit, "conv-1", ix)
	beforeFor := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if beforeFor > 50*time.Millisecond {
		t.Errorf("before page took %v, want under 50ms", beforeFor)
	}
	if len(before.Messages) != limit {
		t.Errorf("before page holds %d messages, want %d", len(before.Messages), limit)
	}
}
