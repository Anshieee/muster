package tmux

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// recordLines renders record lines the way the runtime writes them: one JSON
// object per line.
func recordLines(t *testing.T, lines []any) string {
	t.Helper()
	var b strings.Builder
	for _, l := range lines {
		raw, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteString("\n")
	}
	return b.String()
}

// writeRecord lays down one record file the way the runtime does: a title
// record first, carrying the session name and the identifier the file is
// filed under, then a timestamped line that dates it.
func writeRecord(t *testing.T, root, cwd, id, title string, began time.Time) {
	t.Helper()
	dir := filepath.Join(root, recordDirFor(cwd))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []any{
		map[string]any{"type": "custom-title", "customTitle": title, "sessionId": id},
		map[string]any{"type": "mode", "mode": "normal", "sessionId": id},
		map[string]any{"type": "user", "sessionId": id, "timestamp": began.UTC().Format(time.RFC3339Nano)},
	}
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(recordLines(t, lines)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeRecordHead lays down only the top of a record file the runtime writes
// FIRST — the title lines — with no dated line yet. It is the state a read can
// arrive in before the first dated line is written (#671).
func writeRecordHead(t *testing.T, root, cwd, id, title string) string {
	t.Helper()
	dir := filepath.Join(root, recordDirFor(cwd))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".jsonl")
	lines := []any{
		map[string]any{"type": "custom-title", "customTitle": title, "sessionId": id},
		map[string]any{"type": "mode", "mode": "normal", "sessionId": id},
	}
	if err := os.WriteFile(path, []byte(recordLines(t, lines)), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// appendRecordJSONLine appends one line to a record file, the way the runtime
// appends as the conversation proceeds. (runtimerecord_integration_test.go
// already has an appendRecordLine with a different signature.)
func appendRecordJSONLine(t *testing.T, path string, line any) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(recordLines(t, []any{line})); err != nil {
		t.Fatal(err)
	}
}

// sessionStart is the fake multiplexer's creation time for twoSessions'
// first session, as a real time — every record in these tests is dated
// relative to it.
var sessionStart = time.Unix(1785600000, 0)

func conversationOf(t *testing.T, d *Driver, id string) *fleet.ConversationRef {
	t.Helper()
	got, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range got.Items() {
		if s.ID == id {
			return s.Conversation
		}
	}
	t.Fatalf("session %q not in listing", id)
	return nil
}

// The distinction the whole field exists for. A driver that was never pointed
// at a record store has not discovered that a session has no record — it has
// not looked, and saying otherwise turns a missing configuration into a
// finding about somebody's session (§5.7).
func TestConversationLookupUnconfiguredIsNotAFailedLookup(t *testing.T) {
	d := newTestDriver(twoSessions())
	if got := conversationOf(t, d, "alpha💬"); got != nil {
		t.Fatalf("a driver with no record root must report nothing at all, got %+v", got)
	}

	d = New("testbox", withExec(twoSessions().exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(t.TempDir()))
	got := conversationOf(t, d, "alpha💬")
	if got == nil {
		t.Fatal("a driver that DID look must say so, even when it found nothing")
	}
	if got.Known {
		t.Fatalf("nothing was recorded, so nothing can be known: %+v", got)
	}
	if got.Evidence == "" {
		t.Error("a failed lookup must carry the reason it failed")
	}
}

func TestConversationResolvesByTheNameThisServicePassed(t *testing.T) {
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", "rec-alpha", "alpha💬", sessionStart.Add(4*time.Second))
	// A record for another session in the same directory: same store, wrong
	// name, and it must not be picked up.
	writeRecord(t, root, "/work/alpha", "rec-other", "somebody-else", sessionStart.Add(time.Minute))

	d := New("testbox", withExec(twoSessions().exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(root))

	got := conversationOf(t, d, "alpha💬")
	if got == nil || !got.Known {
		t.Fatalf("the one record carrying this session's name should resolve, got %+v", got)
	}
	if got.ID != "rec-alpha" {
		t.Errorf("resolved to %q, want the record filed under rec-alpha", got.ID)
	}
	if got.Source != fleet.ConversationDerived {
		t.Errorf("a matched value must be labelled derived, got %q", got.Source)
	}
}

// The refusal that matters. A session name is reused by convention here — one
// name was measured on 27 records in a single directory — so several records
// carrying it is the normal case, not the exotic one.
func TestConversationRefusesWhenSeveralRecordsCouldBeThisConversation(t *testing.T) {
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", "rec-one", "alpha💬", sessionStart.Add(time.Minute))
	writeRecord(t, root, "/work/alpha", "rec-two", "alpha💬", sessionStart.Add(2*time.Hour))

	d := New("testbox", withExec(twoSessions().exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(root))

	got := conversationOf(t, d, "alpha💬")
	if got == nil {
		t.Fatal("a lookup happened; it must be reported")
	}
	if got.Known {
		t.Fatalf("two records could be this conversation; naming one is a guess, got %q", got.ID)
	}
	if !strings.Contains(got.Evidence, "2") {
		t.Errorf("the refusal must say how many candidates it would not choose between: %q", got.Evidence)
	}
}

// Not a heuristic: a conversation runs inside the session, so a record created
// before the session existed cannot be that session's. Eliminating the
// impossible is what turns the common ambiguous case into a single answer
// without ever picking between two possible ones.
func TestConversationRulesOutRecordsOlderThanTheSession(t *testing.T) {
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", "rec-old", "alpha💬", sessionStart.Add(-72*time.Hour))
	writeRecord(t, root, "/work/alpha", "rec-older", "alpha💬", sessionStart.Add(-10*time.Minute))
	writeRecord(t, root, "/work/alpha", "rec-live", "alpha💬", sessionStart.Add(3*time.Second))

	d := New("testbox", withExec(twoSessions().exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(root))

	got := conversationOf(t, d, "alpha💬")
	if got == nil || !got.Known {
		t.Fatalf("two of three candidates are impossible, leaving one: %+v", got)
	}
	if got.ID != "rec-live" {
		t.Errorf("resolved to %q, want rec-live", got.ID)
	}
	if !strings.Contains(got.Evidence, "2") {
		t.Errorf("evidence should say the answer survived an elimination, not that it was unique: %q", got.Evidence)
	}
}

func TestConversationSaysSoWhenEveryCandidatePredatesTheSession(t *testing.T) {
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", "rec-old", "alpha💬", sessionStart.Add(-72*time.Hour))

	d := New("testbox", withExec(twoSessions().exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(root))

	got := conversationOf(t, d, "alpha💬")
	if got == nil || got.Known {
		t.Fatalf("the only candidate cannot be this session's record: %+v", got)
	}
	if !strings.Contains(got.Evidence, "before") {
		t.Errorf("this failure must be distinguishable from finding nothing at all: %q", got.Evidence)
	}
}

// A rename changes the multiplexer's session name; the title already written
// into the record is immutable history. So the name key stops matching, and a
// driver that re-derived on every read would LOSE an identifier it had already
// established.
func TestConversationSurvivesARename(t *testing.T) {
	root := t.TempDir()
	f := twoSessions()
	writeRecord(t, root, "/work/alpha", "rec-alpha", "alpha💬", sessionStart.Add(4*time.Second))

	d := New("testbox", withExec(f.exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithRecordRoot(root))

	if got := conversationOf(t, d, "alpha💬"); got == nil || !got.Known {
		t.Fatalf("precondition: it must resolve before the rename, got %+v", got)
	}

	f.mu.Lock()
	f.sessions[0].name = "alpha-renamed💬"
	f.mu.Unlock()

	got := conversationOf(t, d, "alpha-renamed💬")
	if got == nil || !got.Known || got.ID != "rec-alpha" {
		t.Fatalf("the identifier must survive the rename that broke its key, got %+v", got)
	}
}

// #671, the first Done-when. The runtime writes the title lines first and the
// first dated line later, so a read that lands between them must not be kept:
// caching it would leave the record undatable, a candidate for every later
// session of that name, and — being the only record carrying the name — the
// answer for all of them.
func TestConversationUndatedRecordIsReadAgainAndNotResolved(t *testing.T) {
	root := t.TempDir()
	path := writeRecordHead(t, root, "/work/alpha", "rec-alpha", "alpha💬")
	store := newConversationStore(root)

	// The title lines exist but no dated line does: undated is unknown, not an
	// answer.
	if ref := store.derive("/work/alpha", "alpha💬", sessionStart); ref.Known {
		t.Fatalf("an undated record must not resolve, got %+v", ref)
	}

	// The first dated line arrives, dating the record to an EARLIER session of
	// the same name (before the session asking about it existed). A store that
	// had cached the undated read would still see no date and refuse only as
	// "undated"; a store that re-reads dates the record and rules it out. The
	// two refusals are told apart by their evidence, which is why this asserts
	// the elimination, not just that it is unknown.
	appendRecordJSONLine(t, path, map[string]any{"type": "user", "sessionId": "rec-alpha",
		"timestamp": sessionStart.Add(-time.Hour).UTC().Format(time.RFC3339Nano)})
	ref := store.derive("/work/alpha", "alpha💬", sessionStart)
	if ref.Known {
		t.Fatalf("a record dated before the session cannot be its own, got %+v", ref)
	}
	if !strings.Contains(ref.Evidence, "before") {
		t.Errorf("the re-read record must be ruled out as older than the session, not left undated: %q", ref.Evidence)
	}
}

// #671, the second Done-when. A session whose only candidate is undated reads
// known: false with a reason — undated means it cannot be told apart from any
// other record, so the honest answer is unknown.
func TestConversationUndatedSoleCandidateIsUnknownWithAReason(t *testing.T) {
	root := t.TempDir()
	writeRecordHead(t, root, "/work/alpha", "rec-alpha", "alpha💬")
	store := newConversationStore(root)

	ref := store.derive("/work/alpha", "alpha💬", sessionStart)
	if ref.Known {
		t.Fatalf("an undated record is unknown, got %+v", ref)
	}
	if !strings.Contains(ref.Evidence, "no date") {
		t.Errorf("the refusal must say the record carries no date: %q", ref.Evidence)
	}
}

// #671, the cached-miss half the accept comment named: a file read before its
// title line must not be remembered as untitled forever. A file with no
// identifier or title yet is re-read, and once the title lines arrive it is a
// candidate.
func TestConversationRecordReadBeforeItsTitleIsReadAgain(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, recordDirFor("/work/alpha"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rec-alpha.jsonl")
	// Only a mode line so far: no identifier, no title.
	if err := os.WriteFile(path, []byte(`{"type":"mode","mode":"normal"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newConversationStore(root)
	if ref := store.derive("/work/alpha", "alpha💬", sessionStart); ref.Known {
		t.Fatalf("a file with no title yet must not resolve, got %+v", ref)
	}

	// The title lines arrive: the same store must find them, not a remembered
	// miss.
	appendRecordJSONLine(t, path, map[string]any{"type": "custom-title", "customTitle": "alpha💬", "sessionId": "rec-alpha"})
	appendRecordJSONLine(t, path, map[string]any{"type": "user", "sessionId": "rec-alpha",
		"timestamp": sessionStart.Add(4 * time.Second).UTC().Format(time.RFC3339Nano)})
	ref := store.derive("/work/alpha", "alpha💬", sessionStart)
	if !ref.Known || ref.ID != "rec-alpha" {
		t.Fatalf("after the title lines the record must resolve, got %+v", ref)
	}
}

// countConversationOpens counts opens of record files for the rest of the test,
// the way countOpens counts usage-record opens (#339). It is how #691's Done-when
// is checked: a listing that remembers its miss opens nothing.
func countConversationOpens(t *testing.T) *int {
	t.Helper()
	n := 0
	prev := openConversationRecord
	openConversationRecord = func(name string) (*os.File, error) {
		n++
		return prev(name)
	}
	t.Cleanup(func() { openConversationRecord = prev })
	return &n
}

// writeUntitledRecord lays down a record with the given number of lines that
// carries no identifier, no title and no date — the shape #691 measured 3,605
// of on one machine, and the reason its reconcile ran for 554 s. It is never
// resolvable; the only question is how often it is read.
func writeUntitledRecord(t *testing.T, dir, name string, lines int) {
	t.Helper()
	var b strings.Builder
	for i := 0; i < lines; i++ {
		b.WriteString(`{"type":"user","message":{"role":"user","content":"x"}}`)
		b.WriteString("\n")
	}
	if err := os.WriteFile(filepath.Join(dir, name+".jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// #691, the first Done-when. A directory of untitled records that did not
// change must be read once: a second listing opens none of them. On v0.29.0
// every listing parsed every one of these again, which is the 9-minute
// reconcile the issue names.
func TestConversationUnchangedUntitledRecordsAreNotReadAgain(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, recordDirFor("/work/alpha"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const records = 6
	for i := 0; i < records; i++ {
		// Longer than the scan window: such a record can never gain a title,
		// so its miss is final.
		writeUntitledRecord(t, dir, fmt.Sprintf("rec-%d", i), recordScanLines+1)
	}
	store := newConversationStore(root)

	opens := countConversationOpens(t)
	if ref := store.derive("/work/alpha", "alpha💬", sessionStart); ref.Known {
		t.Fatalf("untitled records cannot resolve, got %+v", ref)
	}
	first := *opens
	if first != records {
		t.Fatalf("the first listing opened %d records, want %d — one read each", first, records)
	}

	// Same records, unchanged: nothing to read, so nothing is opened.
	if ref := store.derive("/work/alpha", "alpha💬", sessionStart); ref.Known {
		t.Fatalf("untitled records still cannot resolve, got %+v", ref)
	}
	if *opens != first {
		t.Fatalf("the second listing opened %d more records, want none", *opens-first)
	}
}

// #691, the second Done-when, and #671's behaviour kept. A record whose title
// is written but whose first dated line is not yet must be read again once that
// line arrives — the fix for #691 must not remember the undated read as final
// and keep the record undatable forever.
func TestConversationTitleWithoutDateIsPickedUpOnceDated(t *testing.T) {
	root := t.TempDir()
	path := writeRecordHead(t, root, "/work/alpha", "rec-alpha", "alpha💬")
	store := newConversationStore(root)

	if ref := store.derive("/work/alpha", "alpha💬", sessionStart); ref.Known {
		t.Fatalf("a record with no dated line yet is undated and cannot resolve, got %+v", ref)
	}

	// The dated line arrives, dating the record to THIS session. The store must
	// read the file again and pick the record up (#671).
	appendRecordJSONLine(t, path, map[string]any{"type": "user", "sessionId": "rec-alpha",
		"timestamp": sessionStart.Add(4 * time.Second).UTC().Format(time.RFC3339Nano)})
	ref := store.derive("/work/alpha", "alpha💬", sessionStart)
	if !ref.Known || ref.ID != "rec-alpha" {
		t.Fatalf("once the dated line is written the record must resolve, got %+v", ref)
	}
}

// #691, the third Done-when made checkable: 2,000 untitled records in one
// working directory and 50 sessions there. Before #691 each of the 50 listings
// parsed all 2,000; after it the first list reads them once and the other 49
// open none — the difference between the seconds the other installs took and
// the minutes this machine took.
func TestConversationManyUntitledRecordsAreReadOnceForAllSessions(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, recordDirFor("/work/alpha"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const records = 2000
	for i := 0; i < records; i++ {
		writeUntitledRecord(t, dir, fmt.Sprintf("rec-%04d", i), recordScanLines+2)
	}
	store := newConversationStore(root)

	opens := countConversationOpens(t)
	start := time.Now()
	for s := 0; s < 50; s++ {
		if ref := store.derive("/work/alpha", fmt.Sprintf("alpha-%d💬", s), sessionStart); ref.Known {
			t.Fatalf("untitled records cannot resolve, got %+v", ref)
		}
	}
	if *opens != records {
		t.Fatalf("50 listings over %d unchanged untitled records opened %d files, want %d — each read once", records, *opens, records)
	}
	// Loose ceiling for the shape of the regression, not a benchmark: even a
	// slow machine finishes 50 passes over a settled directory well inside it,
	// where re-reading 2,000 records per pass would not.
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("50 listings over %d untitled records took %s, want seconds, not the minutes #691 measured", records, elapsed)
	}
}
