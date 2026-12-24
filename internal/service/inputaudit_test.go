package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/state"
)

// muster #330. The store, then the HTTP surface.

func newAuditSvc(t *testing.T, st *state.Store) *Service {
	t.Helper()
	var svc *Service
	if st != nil {
		var err error
		svc, err = NewWithState("owner", st)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		svc = New("owner")
	}
	return svc
}

func getAudit(t *testing.T, srv *httptest.Server, machine, token, query string) (*http.Response, InputAuditPage) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/machines/"+machine+"/input-audit?"+query, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page InputAuditPage
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			t.Fatal(err)
		}
	}
	return resp, page
}

// failingDriver fails every send at the driver level.
type failingDriver struct{ stub.Driver }

func (failingDriver) Send(context.Context, fleet.Request, fleet.SessionRef, string, driver.SendOptions) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{}, errors.New("driver exploded")
}

func auditServer(t *testing.T, svc *Service, d driver.Driver, principals []Principal) *httptest.Server {
	t.Helper()
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: principals}))
	t.Cleanup(srv.Close)
	return srv
}

var auditPrincipals = []Principal{
	{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantSend}},
	{Name: "agent", Token: "agent-token", Grants: []Grant{GrantSend}},
	{Name: "person", Token: "person-token", Grants: []Grant{GrantSend, GrantHumanRelay}},
	{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	{Name: "nobody", Token: "nobody-token"},
}

// The issue's use: a person's message and an agent's message are told apart,
// by the grant-derived fact, and each is findable by the hash of its text.
func TestInputAudit_TypedIsToldFromRelayed(t *testing.T) {
	svc := newAuditSvc(t, nil)
	srv := auditServer(t, svc, &sendCapturingDriver{Driver: stub.Driver{DeadlineMs: 500}}, auditPrincipals)

	postInput(t, srv, "person-token", nil, map[string]any{"text": "approve 123"})
	postInput(t, srv, "agent-token", nil, map[string]any{"text": "approve 456", "from": map[string]any{"agent": "worker"}})

	hash := textSHA256("approve 123")
	if len(hash) != 64 {
		t.Fatalf("hash = %q", hash)
	}
	resp, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+hash)
	if resp.StatusCode != http.StatusOK || len(page.Records) != 1 {
		t.Fatalf("status %d, records %+v", resp.StatusCode, page.Records)
	}
	got := page.Records[0]
	if got.Principal != "person" || !got.HumanRelay || got.Direction != "local" ||
		got.Session != "s1" || got.Machine != "owner" || got.Outcome != "queued" || got.Bytes != len("approve 123") {
		t.Errorf("record = %+v", got)
	}
	if page.Durable {
		t.Error("a service with no state directory must report durable=false")
	}

	_, page = getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256("approve 456"))
	if len(page.Records) != 1 || page.Records[0].Principal != "agent" || page.Records[0].HumanRelay {
		t.Errorf("the agent's send must read as not human: %+v", page.Records)
	}
	// The text itself is never stored.
	raw, _ := json.Marshal(page)
	if strings.Contains(string(raw), "approve") {
		t.Errorf("the record carries the text: %s", raw)
	}
}

// A relayed-in call names the asserted principal and the relaying peer; the
// human-relay fact is the peer's assertion, honoured only from a configured peer.
func TestInputAudit_RelayedInNamesBothEnds(t *testing.T) {
	svc := newAuditSvc(t, nil)
	srv := auditServer(t, svc, &sendCapturingDriver{Driver: stub.Driver{DeadlineMs: 500}}, auditPrincipals)

	postInput(t, srv, "peer-token", map[string]string{onBehalfOfHeader: "person", humanRelayHeader: "1"}, map[string]any{"text": "go"})
	postInput(t, srv, "agent-token", map[string]string{onBehalfOfHeader: "person", humanRelayHeader: "1"}, map[string]any{"text": "forged"})

	_, page := getAudit(t, srv, "owner", "auditor-token", "session=s1")
	if len(page.Records) != 2 {
		t.Fatalf("records = %+v", page.Records)
	}
	byHash := map[string]InputRecord{}
	for _, r := range page.Records {
		byHash[r.SHA256] = r
	}
	if r := byHash[textSHA256("go")]; r.Principal != "person via entrybox" || !r.HumanRelay || r.Direction != "relayed-in" {
		t.Errorf("trusted relay = %+v", r)
	}
	// A non-peer setting the headers is ignored: it is a direct call and its
	// own claim of human-ness is not believed.
	if r := byHash[textSHA256("forged")]; r.HumanRelay || r.Direction != "local" || r.Principal != "agent" {
		t.Errorf("a forged relay assertion was believed: %+v", r)
	}
}

// A call that addressed a peer is recorded on this machine too, as relayed-out.
func TestInputAudit_RelayedOutIsRecordedWhereItEntered(t *testing.T) {
	svc := newAuditSvc(t, nil)
	srv := auditServer(t, svc, &stub.Driver{DeadlineMs: 500}, []Principal{
		{Name: "agent", Token: "agent-token", Grants: []Grant{GrantSend, GrantRelay}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	})
	postInputTo(t, srv, "entrybox", "agent-token", nil, map[string]any{"text": "over there"})
	_, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256("over there"))
	if len(page.Records) != 1 || page.Records[0].Direction != "relayed-out" || page.Records[0].Machine != "entrybox" ||
		page.Records[0].Principal != "agent" {
		t.Errorf("records = %+v", page.Records)
	}
}

func TestInputAudit_DriverFailureIsRecordedAsError(t *testing.T) {
	svc := newAuditSvc(t, nil)
	srv := auditServer(t, svc, &failingDriver{Driver: stub.Driver{DeadlineMs: 500}}, auditPrincipals)
	postInput(t, srv, "agent-token", nil, map[string]any{"text": "maybe delivered"})
	_, page := getAudit(t, srv, "owner", "auditor-token", "session=s1")
	if len(page.Records) != 1 || page.Records[0].Outcome != inputOutcomeError {
		t.Errorf("a failed send must still leave a record: %+v", page.Records)
	}
}

// A request refused for its own shape never reached a driver: nothing delivered,
// nothing to prove.
func TestInputAudit_ShapeRefusalsLeaveNoRecord(t *testing.T) {
	svc := newAuditSvc(t, nil)
	srv := auditServer(t, svc, &sendCapturingDriver{Driver: stub.Driver{DeadlineMs: 500}}, auditPrincipals)
	postInput(t, srv, "agent-token", nil, map[string]any{"text": ""})
	postInput(t, srv, "agent-token", nil, map[string]any{"text": "x", "route": "nonsense"})
	_, page := getAudit(t, srv, "owner", "auditor-token", "since="+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	if len(page.Records) != 0 {
		t.Errorf("records = %+v", page.Records)
	}
}

func TestInputAudit_ReadNeedsTheReadGrantAndAQuestion(t *testing.T) {
	svc := newAuditSvc(t, nil)
	srv := auditServer(t, svc, &sendCapturingDriver{Driver: stub.Driver{DeadlineMs: 500}}, auditPrincipals)

	if resp, _ := getAudit(t, srv, "owner", "nobody-token", "session=s1"); resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a principal with no read grant got %d", resp.StatusCode)
	}
	if resp, _ := getAudit(t, srv, "owner", "auditor-token", ""); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("an unbounded read got %d, want 400", resp.StatusCode)
	}
	if resp, _ := getAudit(t, srv, "owner", "auditor-token", "sha256=zz"); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a malformed hash got %d, want 400", resp.StatusCode)
	}
	if resp, _ := getAudit(t, srv, "entrybox", "auditor-token", "session=s1"); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("another machine's audit got %d, want 400 (machine-local)", resp.StatusCode)
	}
}

func TestInputAudit_QueryWindowAndLimit(t *testing.T) {
	a := newInputAuditStore()
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	a.coveredFrom = base.Add(-time.Hour)
	for i := 0; i < 5; i++ {
		a.now = func() time.Time { return base.Add(time.Duration(i) * time.Minute) }
		id := a.begin(InputRecord{Session: "s", SHA256: textSHA256("t"), Principal: "p"})
		a.finish(id, "submitted")
	}
	a.now = func() time.Time { return base.Add(10 * time.Minute) }
	page := a.query(inputAuditQuery{Session: "s", Since: base.Add(time.Minute), Until: base.Add(4 * time.Minute)})
	if len(page.Records) != 3 { // minutes 1,2,3 — until is exclusive
		t.Errorf("window gave %d records", len(page.Records))
	}
	page = a.query(inputAuditQuery{Session: "s", Limit: 2})
	if len(page.Records) != 2 || !page.Truncated || !page.Records[1].At.After(page.Records[0].At) {
		t.Errorf("limit: %+v truncated=%v (the newest two, oldest first)", page.Records, page.Truncated)
	}
	if !page.Records[1].At.Equal(base.Add(4 * time.Minute)) {
		t.Errorf("a cut must keep the newest, got %v", page.Records[1].At)
	}
}

func TestInputAudit_DurableAcrossARestartAndCrashReadsUnknown(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := newInputAuditStore()
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	done := a.begin(InputRecord{Session: "s", SHA256: textSHA256("one"), Principal: "p", Machine: "owner", Direction: "local"})
	a.finish(done, "submitted")
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("two"), Principal: "p", Machine: "owner", Direction: "local"}) // crash: never finished
	a.f.Close()

	b := newInputAuditStore()
	if err := b.load(st); err != nil {
		t.Fatal(err)
	}
	page := b.query(inputAuditQuery{Session: "s"})
	if !page.Durable || len(page.Records) != 2 {
		t.Fatalf("after a restart: %+v", page)
	}
	if page.Records[0].Outcome != "submitted" || page.Records[1].Outcome != inputOutcomeUnknown {
		t.Errorf("outcomes = %q, %q — an unfinished call must read unknown, never a delivery verdict",
			page.Records[0].Outcome, page.Records[1].Outcome)
	}
	if page.Records[0].ID == "" || page.Records[0].ID == page.Records[1].ID {
		t.Errorf("ids = %q, %q", page.Records[0].ID, page.Records[1].ID)
	}
	if fi, err := os.Stat(filepath.Join(dir, inputAuditFile)); err != nil || fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("the log must be owner-only: %v %v", fi, err)
	}
}

func TestInputAudit_CorruptLogIsRefusedNotReplaced(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, inputAuditFile), []byte("{not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := state.Open(dir)
	if err := newInputAuditStore().load(st); err == nil {
		t.Fatal("a corrupt log was accepted")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, inputAuditFile))
	if string(raw) != "{not json\n" {
		t.Errorf("the corrupt log was overwritten: %q", raw)
	}
}

// Retention drops expired records at once and moves coveredFrom up to the cut,
// so a reader is told the window it can no longer vouch for.
func TestInputAudit_RetentionMovesCoveredFrom(t *testing.T) {
	dir := t.TempDir()
	st, _ := state.Open(dir)
	a := newInputAuditStore()
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	a.setRetention(time.Hour)
	t0 := time.Now()
	a.now = func() time.Time { return t0 }
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("old")})
	a.now = func() time.Time { return t0.Add(2 * time.Hour) }
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("new")})
	page := a.query(inputAuditQuery{Session: "s"})
	if len(page.Records) != 1 || page.Records[0].SHA256 != textSHA256("new") {
		t.Fatalf("records = %+v", page.Records)
	}
	if want := t0.Add(time.Hour); page.CoveredFrom.Before(want.Add(-time.Second)) {
		t.Errorf("coveredFrom = %v, want at or after the cut %v", page.CoveredFrom, want)
	}
	// the file was compacted and a restart agrees
	a.f.Close()
	b := newInputAuditStore()
	if err := b.load(st); err != nil {
		t.Fatal(err)
	}
	if got := b.query(inputAuditQuery{Session: "s"}); len(got.Records) != 1 {
		t.Errorf("after restart %+v", got.Records)
	}
}

// A write that fails never fails the input, and the gap is reported.
func TestInputAudit_AFailedWriteMovesCoveredFrom(t *testing.T) {
	dir := t.TempDir()
	st, _ := state.Open(dir)
	a := newInputAuditStore()
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	before := a.coveredFrom
	a.f.Close() // every later write now fails
	time.Sleep(2 * time.Millisecond)
	id := a.begin(InputRecord{Session: "s", SHA256: textSHA256("x")})
	a.finish(id, "submitted")
	page := a.query(inputAuditQuery{Session: "s"})
	if len(page.Records) != 1 {
		t.Errorf("the in-memory record must still answer: %+v", page.Records)
	}
	if !page.CoveredFrom.After(before) {
		t.Errorf("coveredFrom did not move past the lost write: %v vs %v", page.CoveredFrom, before)
	}
}

func TestInputAudit_CapDropsTheOldestAndSaysSo(t *testing.T) {
	a := newInputAuditStore()
	first := a.coveredFrom
	for i := 0; i < maxInputAuditRecords+3; i++ {
		a.begin(InputRecord{Session: "s"})
	}
	page := a.query(inputAuditQuery{Session: "s", Limit: maxInputAuditLimit})
	a.mu.Lock()
	n := len(a.recs)
	a.mu.Unlock()
	if n != maxInputAuditRecords {
		t.Errorf("kept %d, want the cap %d", n, maxInputAuditRecords)
	}
	if !page.CoveredFrom.After(first) && !page.CoveredFrom.Equal(first) {
		t.Errorf("coveredFrom moved backwards")
	}
}

// muster #331. A write that did not finish leaves a partial line; the service
// must start over it and say what it lost, and must not leave one mid-file.

func writeAuditLog(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, inputAuditFile), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A crash mid-append leaves a partial final line. It is trimmed, the whole
// records before it are kept (a pending one reads unknown), and coveredFrom
// moves past the lost write.
func TestInputAudit_TornTailIsTrimmedAndCoveredFromMoves(t *testing.T) {
	dir := t.TempDir()
	st, _ := state.Open(dir)
	a := newInputAuditStore()
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("one")}) // pending, whole
	a.f.Close()
	path := filepath.Join(dir, inputAuditFile)
	whole, _ := os.ReadFile(path)
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"rec":{"id":"x-2","at":"2026-01-01T00:0`) // cut mid-line, no newline
	f.Close()

	b := newInputAuditStore()
	loadedAt := time.Now().Add(time.Hour)
	b.now = func() time.Time { return loadedAt }
	if err := b.load(st); err != nil {
		t.Fatalf("a torn tail stopped the service from starting: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(whole) {
		t.Errorf("the partial line was not trimmed away:\n%q\nwant\n%q", got, whole)
	}
	page := b.query(inputAuditQuery{Session: "s"})
	if len(page.Records) != 1 || page.Records[0].Outcome != inputOutcomeUnknown {
		t.Fatalf("records = %+v, want the one whole record, read as unknown", page.Records)
	}
	if !page.CoveredFrom.Equal(loadedAt.UTC()) {
		t.Errorf("coveredFrom = %v, want %v — a reader must be told of the gap", page.CoveredFrom, loadedAt.UTC())
	}
	// and appending after it produces a log that loads clean
	id := b.begin(InputRecord{Session: "s", SHA256: textSHA256("two")})
	b.finish(id, "submitted")
	b.f.Close()
	c := newInputAuditStore()
	if err := c.load(st); err != nil {
		t.Fatalf("log after recovery does not load: %v", err)
	}
	if got := c.query(inputAuditQuery{Session: "s"}); len(got.Records) != 2 {
		t.Errorf("after recovery %+v", got.Records)
	}
}

// A final record that is whole but lost only its newline is kept, and the next
// append starts a new line rather than running into it.
func TestInputAudit_WholeRecordWithoutNewlineIsKept(t *testing.T) {
	dir := t.TempDir()
	st, _ := state.Open(dir)
	a := newInputAuditStore()
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("one")})
	a.f.Close()
	path := filepath.Join(dir, inputAuditFile)
	raw, _ := os.ReadFile(path)
	if err := os.WriteFile(path, []byte(strings.TrimSuffix(string(raw), "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	b := newInputAuditStore()
	if err := b.load(st); err != nil {
		t.Fatal(err)
	}
	b.begin(InputRecord{Session: "s", SHA256: textSHA256("two")})
	b.f.Close()
	c := newInputAuditStore()
	if err := c.load(st); err != nil {
		t.Fatalf("the appended record ran into the unterminated one: %v", err)
	}
	if got := c.query(inputAuditQuery{Session: "s"}); len(got.Records) != 2 {
		t.Errorf("records = %+v, want both", got.Records)
	}
}

// shortWriter writes half of a line and fails, as a full disk does.
type shortWriter struct {
	*os.File
	failNext bool
	noTrunc  bool
}

func (w *shortWriter) Write(p []byte) (int, error) {
	if w.failNext {
		w.failNext = false
		n, _ := w.File.Write(p[:len(p)/2])
		return n, errors.New("no space left on device")
	}
	return w.File.Write(p)
}

func (w *shortWriter) Truncate(n int64) error {
	if w.noTrunc {
		return errors.New("truncate refused")
	}
	return w.File.Truncate(n)
}

// A short write is taken back out of the file, so a later good append does not
// bury a fragment mid-file, and the log still loads.
func TestInputAudit_ShortWriteIsNotLeftInTheFile(t *testing.T) {
	dir := t.TempDir()
	st, _ := state.Open(dir)
	a := newInputAuditStore()
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	before := a.coveredFrom
	sw := &shortWriter{File: a.f.(*os.File)}
	a.f = sw
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("one")})
	sw.failNext = true
	time.Sleep(2 * time.Millisecond)
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("lost")})
	if !a.coveredFrom.After(before) {
		t.Errorf("coveredFrom did not move past the lost write")
	}
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("three")})
	sw.Close()

	b := newInputAuditStore()
	if err := b.load(st); err != nil {
		t.Fatalf("a short write followed by a good append broke the log: %v", err)
	}
	got := b.query(inputAuditQuery{Session: "s"})
	if len(got.Records) != 2 || got.Records[0].SHA256 != textSHA256("one") || got.Records[1].SHA256 != textSHA256("three") {
		t.Errorf("records = %+v, want the first and third", got.Records)
	}
}

// If the fragment cannot be taken out, nothing is appended after it: the file is
// replaced by a rewrite, and the next start loads.
func TestInputAudit_ShortWriteThatCannotBeTrimmedIsNotBuried(t *testing.T) {
	dir := t.TempDir()
	st, _ := state.Open(dir)
	a := newInputAuditStore()
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	sw := &shortWriter{File: a.f.(*os.File), failNext: true, noTrunc: true}
	a.f = sw
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("lost")})
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("after")})
	b := newInputAuditStore()
	if err := b.load(st); err != nil {
		t.Fatalf("a fragment was left mid-file: %v", err)
	}
	if got := b.query(inputAuditQuery{Session: "s"}); len(got.Records) != 2 {
		t.Errorf("records = %+v, want both", got.Records)
	}
}

// A newline-terminated bad line is still damage nobody here caused, mid-file or
// last.
func TestInputAudit_TerminatedCorruptLinesStillRefuse(t *testing.T) {
	dir := t.TempDir()
	st, _ := state.Open(dir)
	a := newInputAuditStore()
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("one")})
	a.f.Close()
	path := filepath.Join(dir, inputAuditFile)
	raw, _ := os.ReadFile(path)
	writeAuditLog(t, dir, string(raw)+"{torn\n"+string(raw))
	if err := newInputAuditStore().load(st); err == nil {
		t.Fatal("a corrupt mid-file line was accepted")
	}
	writeAuditLog(t, dir, string(raw)+"{torn\n")
	if err := newInputAuditStore().load(st); err == nil {
		t.Fatal("a newline-terminated corrupt final line was accepted")
	}
	if got, _ := os.ReadFile(path); string(got) != string(raw)+"{torn\n" {
		t.Errorf("the log was modified: %q", got)
	}
}

// muster #604: a service that owns a state directory holds the audit log open
// for its whole life, so Close must release it — a caller that then removes the
// state directory (t.TempDir, a reinstall) is otherwise left with a handle it
// cannot remove, which Windows refuses. A second Close must be harmless, since
// some callers close a service twice.
func TestService_CloseReleasesTheInputAuditLog(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("owner", st)
	if err != nil {
		t.Fatal(err)
	}
	if svc.inputAudit.f == nil {
		t.Fatal("the store is not holding its log open, so the test proves nothing")
	}
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if svc.inputAudit.f != nil {
		t.Error("Close left the input-audit log open")
	}
	if err := svc.Close(); err != nil {
		t.Errorf("a second Close must be safe: %v", err)
	}
}

// muster #752. One record costs the same whatever the size of the log: it is one
// line appended, and the file is rewritten in batches.

func logInfo(t *testing.T, dir string) os.FileInfo {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dir, inputAuditFile))
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

func logLines(t *testing.T, dir string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, inputAuditFile))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "\n")
}

// reloaded is what a restart of the service would read from dir.
func reloaded(t *testing.T, dir string, maxRecords int) *inputAuditStore {
	t.Helper()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := newInputAuditStore()
	a.maxRecords = maxRecords
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.close() })
	return a
}

func replayedCreate(a *inputAuditStore, key string) {
	c := a.claimCreate("owner", key, textSHA256(key), "", time.Time{}, InputRecord{Session: "s", SHA256: textSHA256(key)},
		func() proofDecision { return proofDecision{} })
	a.settleCreate(c, "s", inputOutcomePending, true)
}

func TestInputAudit_DroppingARecordDoesNotRewriteTheLog(t *testing.T) {
	a, dir := durableAuditStore(t)
	a.finish(a.begin(InputRecord{Session: "s", SHA256: textSHA256("kept")}), "submitted")
	before := logInfo(t, dir)
	replayedCreate(a, "k")
	if !os.SameFile(before, logInfo(t, dir)) {
		t.Error("dropping one record rewrote the whole log")
	}
	got := reloaded(t, dir, maxInputAuditRecords).query(inputAuditQuery{Session: "s"})
	if len(got.Records) != 1 || got.Records[0].SHA256 != textSHA256("kept") {
		t.Errorf("after a restart %+v, want only the input", got.Records)
	}
}

func TestInputAudit_PruningDoesNotRewritePerRecord(t *testing.T) {
	a, dir := durableAuditStore(t)
	a.setRetention(time.Hour)
	t0 := time.Now()
	a.now = func() time.Time { return t0.Add(-2 * time.Hour) }
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("old")})
	a.now = func() time.Time { return t0 }
	before := logInfo(t, dir)
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("new")})
	if got := a.query(inputAuditQuery{Session: "s"}); len(got.Records) != 1 {
		t.Fatalf("records = %+v, want the expired one gone from reads", got.Records)
	}
	if !os.SameFile(before, logInfo(t, dir)) {
		t.Error("one expired record rewrote the whole log")
	}
	// An hour on, the file is compacted and the expired line leaves it.
	a.now = func() time.Time { return t0.Add(inputAuditCompactEvery + time.Second) }
	a.setRetention(2 * time.Hour)
	a.query(inputAuditQuery{Session: "s"})
	if n := logLines(t, dir); n != 2 {
		t.Errorf("log has %d lines after the hourly compaction, want the marker and the live record", n)
	}
}

func TestInputAudit_CompactsOnceABatchOfLinesIsDead(t *testing.T) {
	a, dir := durableAuditStore(t)
	id := a.begin(InputRecord{Session: "s"})
	// finish does not sync, so this is a cheap way to leave replaced lines.
	for i := 0; i < inputAuditCompactBatch-1; i++ {
		a.finish(id, "submitted")
	}
	a.query(inputAuditQuery{Session: "s"})
	if n := logLines(t, dir); n != 1+inputAuditCompactBatch {
		t.Fatalf("log has %d lines one short of a batch, want it left alone", n)
	}
	a.finish(id, "submitted")
	a.query(inputAuditQuery{Session: "s"})
	if n := logLines(t, dir); n != 2 {
		t.Errorf("log has %d lines after a full batch, want the marker and the record", n)
	}
}

// A restart reads what was read before it: here the cap drops a record for a
// create that turns out to be a replay, and the file still holds both.
func TestInputAudit_ARestartReadsWhatWasReadBeforeIt(t *testing.T) {
	a, dir := durableAuditStore(t)
	a.maxRecords = 3
	for _, text := range []string{"one", "two", "three"} {
		a.finish(a.begin(InputRecord{Session: "s", SHA256: textSHA256(text)}), "submitted")
	}
	replayedCreate(a, "k")
	before := a.query(inputAuditQuery{Session: "s"})
	if len(before.Records) != 2 {
		t.Fatalf("records = %+v, want the two the cap and the drop left", before.Records)
	}
	a.close()
	after := reloaded(t, dir, 3).query(inputAuditQuery{Session: "s"})
	if !slices.Equal(after.Records, before.Records) || !after.CoveredFrom.Equal(before.CoveredFrom) {
		t.Errorf("after a restart %+v from %v\nwant %+v from %v", after.Records, after.CoveredFrom, before.Records, before.CoveredFrom)
	}
}

// A removal that cannot be written must not leave the record to come back.
func TestInputAudit_AFailedDropLineRewritesTheLog(t *testing.T) {
	a, dir := durableAuditStore(t)
	c := a.claimCreate("owner", "k", textSHA256("t"), "", time.Now(), InputRecord{Session: "s", SHA256: textSHA256("t")},
		func() proofDecision { return proofDecision{} })
	a.f = &shortWriter{File: a.f.(*os.File), failNext: true}
	a.settleCreate(c, "s", inputOutcomePending, true)
	if recs := loggedRecords(t, dir); len(recs) != 0 {
		t.Errorf("on-disk records = %+v, want none", recs)
	}
}

func TestInputAudit_ATornDropLineDoesNotStopTheService(t *testing.T) {
	a, dir := durableAuditStore(t)
	id := a.begin(InputRecord{Session: "s", SHA256: textSHA256("one")})
	a.close()
	raw, _ := os.ReadFile(filepath.Join(dir, inputAuditFile))
	writeAuditLog(t, dir, string(raw)+`{"drop":"`+id[:3])
	if got := reloaded(t, dir, maxInputAuditRecords).query(inputAuditQuery{Session: "s"}); len(got.Records) != 1 {
		t.Errorf("records = %+v, want the record whose removal was lost", got.Records)
	}
}

// The lines the previous version wrote, spelled out: the begin marker, a pending
// line replaced by its final one, and a create's record never completed.
func TestInputAudit_ALogFromThePreviousVersionLoads(t *testing.T) {
	dir := t.TempDir()
	writeAuditLog(t, dir, `{"begin":"2026-10-01T10:00:00Z"}
{"rec":{"id":"abc-1","at":"2026-10-01T11:00:00Z","principal":"p","machine":"owner","session":"s","sha256":"11","bytes":3,"humanRelay":true,"direction":"local","outcome":"pending","via":"grant"}}
{"rec":{"id":"abc-1","at":"2026-10-01T11:00:00Z","principal":"p","machine":"owner","session":"s","sha256":"11","bytes":3,"humanRelay":true,"direction":"local","outcome":"submitted","via":"grant"}}
{"rec":{"id":"create-22","at":"2026-10-01T11:01:00Z","principal":"p","machine":"owner","session":"s","sha256":"22","bytes":4,"humanRelay":false,"direction":"local","outcome":"pending"}}
`)
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := newInputAuditStore()
	a.now = func() time.Time { return time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC) }
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.close() })
	got := a.query(inputAuditQuery{Session: "s"})
	if len(got.Records) != 2 || got.Records[0].Outcome != "submitted" || got.Records[0].Via != "grant" ||
		got.Records[1].ID != "create-22" || got.Records[1].Outcome != inputOutcomeUnknown {
		t.Errorf("records = %+v", got.Records)
	}
	if want := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC); !got.CoveredFrom.Equal(want) {
		t.Errorf("coveredFrom = %v, want the log's own %v", got.CoveredFrom, want)
	}
}

// A create's id comes from its key, so a key used again after its record left
// memory puts two records with one id in the file.
func TestInputAudit_AReusedCreateIDLoadsInItsNewPlace(t *testing.T) {
	for name, maxRecords := range map[string]int{"below the cap": maxInputAuditRecords, "at the cap": 3} {
		t.Run(name, func(t *testing.T) {
			a, dir := durableAuditStore(t)
			a.maxRecords = maxRecords
			a.setRetention(10 * time.Minute)
			t0 := time.Now()
			a.now = func() time.Time { return t0 }
			create := func(text string) {
				c := a.claimCreate("owner", "k", textSHA256(text), "", time.Time{}, InputRecord{Session: "s", SHA256: textSHA256(text)},
					func() proofDecision { return proofDecision{} })
				a.settleCreate(c, "s", "submitted", false)
			}
			input := func(text string) {
				a.finish(a.begin(InputRecord{Session: "s", SHA256: textSHA256(text)}), "submitted")
			}
			create("first create")
			input("old-1")
			input("old-2")
			// Past retention but inside the hour, so the lines stay in the file.
			later := t0.Add(20 * time.Minute)
			a.now = func() time.Time { return later }
			a.query(inputAuditQuery{Session: "s"})
			create("new create")
			input("new-1")
			before := a.query(inputAuditQuery{Session: "s"})
			if len(before.Records) != 2 {
				t.Fatalf("records = %+v, want the new create and new-1", before.Records)
			}
			if n := logLines(t, dir); n != 11 {
				t.Fatalf("log has %d lines, want both records under the one id still in it", n)
			}
			a.close()
			b := reloaded(t, dir, maxRecords)
			b.setRetention(10 * time.Minute)
			b.now = a.now
			after := b.query(inputAuditQuery{Session: "s"})
			if !slices.Equal(after.Records, before.Records) || !after.CoveredFrom.Equal(before.CoveredFrom) {
				t.Errorf("after a restart %+v from %v\nwant %+v from %v", after.Records, after.CoveredFrom, before.Records, before.CoveredFrom)
			}
		})
	}
}

// A compaction whose reopen fails leaves nothing to write to: the next call has
// to compact again, not wait for a batch or the hour.
func TestInputAudit_AFailedReopenIsRetriedOnTheNextCall(t *testing.T) {
	for name, fail := range map[string]func(a *inputAuditStore){
		"after a batch": func(a *inputAuditStore) {
			id := a.begin(InputRecord{Session: "s", SHA256: textSHA256("first")})
			for i := 0; i < inputAuditCompactBatch; i++ {
				a.finish(id, "submitted")
			}
			a.query(inputAuditQuery{Session: "s"})
		},
		// The other rewrite: a create's drop line that could not be written.
		"after a failed drop line": func(a *inputAuditStore) {
			a.finish(a.begin(InputRecord{Session: "s", SHA256: textSHA256("first")}), "submitted")
			c := a.claimCreate("owner", "k", textSHA256("t"), "", time.Time{}, InputRecord{Session: "s", SHA256: textSHA256("t")},
				func() proofDecision { return proofDecision{} })
			a.f = &shortWriter{File: a.f.(*os.File), failNext: true}
			a.settleCreate(c, "s", inputOutcomePending, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, dir := durableAuditStore(t)
			failures := 1
			a.openFile = func(path string) (auditLogFile, error) {
				if failures > 0 {
					failures--
					return nil, errors.New("too many open files")
				}
				return openAuditLog(path)
			}
			fail(a)
			if a.f != nil || failures != 0 {
				t.Fatal("the reopen did not fail, so the test proves nothing")
			}
			a.begin(InputRecord{Session: "s", SHA256: textSHA256("next")})
			if a.f == nil {
				t.Fatal("the log is still closed after the next call")
			}
			got := reloaded(t, dir, maxInputAuditRecords).query(inputAuditQuery{Session: "s"})
			if len(got.Records) != 2 {
				t.Errorf("after a restart %+v, want the first input and the next one", got.Records)
			}
		})
	}
}

// cutShort makes the next write stop halfway and leaves the half in the file.
func cutShort(a *inputAuditStore) {
	a.f = &shortWriter{File: a.f.(*os.File), failNext: true, noTrunc: true}
}

// Whatever closed the log, the next prune opens it again: in the same call when
// the bad write was a begin's, on the next one when it was a finish's.
func TestInputAudit_ALogClosedByABadWriteIsOpenedAgain(t *testing.T) {
	for name, arrange := range map[string]func(a *inputAuditStore){
		"nothing to drop": func(*inputAuditStore) {},
		"a record expiring": func(a *inputAuditStore) {
			a.setRetention(10 * time.Minute)
			later := time.Now().Add(20 * time.Minute)
			a.now = func() time.Time { return later }
		},
		"at the cap": func(a *inputAuditStore) { a.maxRecords = 1 },
	} {
		t.Run(name+"/begin", func(t *testing.T) {
			a, dir := durableAuditStore(t)
			a.finish(a.begin(InputRecord{Session: "s", SHA256: textSHA256("first")}), "submitted")
			arrange(a)
			cutShort(a)
			a.begin(InputRecord{Session: "s", SHA256: textSHA256("bad")})
			if a.f == nil {
				t.Fatal("the log is still closed after the call that closed it")
			}
			got := reloaded(t, dir, maxInputAuditRecords).query(inputAuditQuery{Session: "s", SHA256: textSHA256("bad")})
			if len(got.Records) != 1 {
				t.Errorf("after a restart %+v, want the record whose write was cut", got.Records)
			}
		})
		t.Run(name+"/finish", func(t *testing.T) {
			a, dir := durableAuditStore(t)
			id := a.begin(InputRecord{Session: "s", SHA256: textSHA256("first")})
			cutShort(a)
			a.finish(id, "submitted")
			arrange(a)
			a.begin(InputRecord{Session: "s", SHA256: textSHA256("next")})
			if a.f == nil {
				t.Fatal("the log is still closed after the next call")
			}
			got := reloaded(t, dir, maxInputAuditRecords).query(inputAuditQuery{Session: "s", SHA256: textSHA256("next")})
			if len(got.Records) != 1 {
				t.Errorf("after a restart %+v, want the next input", got.Records)
			}
		})
	}
}

// A rewrite that cannot rename leaves the old file, and that one ends in the
// fragment: it must stay closed, or the next append buries it.
func TestInputAudit_AFailedRenameDoesNotReopenOverAFragment(t *testing.T) {
	a, dir := durableAuditStore(t)
	a.finish(a.begin(InputRecord{Session: "s", SHA256: textSHA256("first")}), "submitted")
	a.renameFile = func(string, string) error { return errors.New("rename refused") }
	cutShort(a)
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("cut")})
	a.begin(InputRecord{Session: "s", SHA256: textSHA256("after")})
	if a.f != nil {
		t.Error("the log was opened again over a fragment")
	}
	got := reloaded(t, dir, maxInputAuditRecords).query(inputAuditQuery{Session: "s"}) // load fails on a buried one
	if len(got.Records) != 1 {
		t.Errorf("after a restart %+v, want the one whole record", got.Records)
	}
}

// While the open keeps failing, the rewrite that tries it is not paid per call.
func TestInputAudit_AClosedLogIsRetriedAtOnceThenByTheMinute(t *testing.T) {
	a, _ := durableAuditStore(t)
	now := time.Now()
	a.now = func() time.Time { return now }
	opens, failing := 0, true
	a.openFile = func(path string) (auditLogFile, error) {
		opens++
		if failing {
			return nil, errors.New("too many open files")
		}
		return openAuditLog(path)
	}
	call := func() { a.query(inputAuditQuery{Session: "s"}) }
	want := func(n int, when string) {
		t.Helper()
		call()
		if opens != n {
			t.Errorf("%s: %d rewrites tried to open the log, want %d", when, opens, n)
		}
	}
	a.f.Close()
	a.f = nil
	want(1, "the first call")
	want(1, "the next call")
	now = now.Add(inputAuditReopenWait - time.Second)
	want(1, "within the wait")
	now = now.Add(time.Second)
	want(2, "after the wait")
	want(2, "the call after that")

	// An open that succeeds ends the wait, even one the schedule did not make:
	// the next closing is retried at once.
	failing = false
	if err := a.rewriteLocked(); err != nil {
		t.Fatal(err)
	}
	a.f.Close()
	a.f = nil
	want(4, "closed again")
	if a.f == nil {
		t.Error("the log is still closed")
	}
}

func TestInputAudit_NothingOpensTheLogAfterClose(t *testing.T) {
	a, _ := durableAuditStore(t)
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	renames := 0
	a.renameFile = func(oldpath, newpath string) error {
		renames++
		return os.Rename(oldpath, newpath)
	}
	a.query(inputAuditQuery{Session: "s"})
	a.begin(InputRecord{Session: "s"})
	if renames != 0 {
		t.Errorf("%d compactions after close, want none", renames)
	}
	replayedCreate(a, "k") // its drop line cannot be written; no rewrite stands in
	if renames != 0 {
		t.Errorf("%d rewrites after close, want none", renames)
	}
	if a.f != nil {
		t.Error("the log was opened again after close")
	}
}

// A replayed create cannot write its drop line while the log cannot be opened.
// The rewrite that stands in for it waits like any other (#782).
func TestInputAudit_AReplayedCreateDoesNotRewritePerCallWhileTheLogCannotBeOpened(t *testing.T) {
	// The log closes before the create is claimed, so a compaction makes the
	// first rewrite; or while the driver has it, so the dropped record does.
	for name, closedBeforeTheClaim := range map[string]bool{"closed before the claim": true, "closed under the driver": false} {
		t.Run(name, func(t *testing.T) {
			a, _ := durableAuditStore(t)
			now := time.Now()
			a.now = func() time.Time { return now }
			rewrites := 0
			a.renameFile = func(oldpath, newpath string) error {
				rewrites++
				return os.Rename(oldpath, newpath)
			}
			a.openFile = func(string) (auditLogFile, error) { return nil, errors.New("too many open files") }
			shut := func() {
				a.f.Close()
				a.f = nil
			}
			if closedBeforeTheClaim {
				shut()
			}
			c := a.claimCreate("owner", "k0", textSHA256("t"), "", time.Time{}, InputRecord{SHA256: textSHA256("t")},
				func() proofDecision { return proofDecision{} })
			if !closedBeforeTheClaim {
				shut()
			}
			a.settleCreate(c, "s", inputOutcomePending, true)
			for _, key := range []string{"k1", "k2", "k3", "k4"} {
				replayedCreate(a, key)
			}
			if rewrites != 1 {
				t.Errorf("%d rewrites for five replayed creates, want 1", rewrites)
			}
			now = now.Add(inputAuditReopenWait - time.Second)
			replayedCreate(a, "k5")
			if rewrites != 1 {
				t.Errorf("%d rewrites within the wait, want 1", rewrites)
			}
			now = now.Add(time.Second)
			replayedCreate(a, "k6")
			replayedCreate(a, "k7")
			if rewrites != 2 {
				t.Errorf("%d rewrites after the wait, want 2", rewrites)
			}
		})
	}
}

// A create that settles after close leaves the file as it is: the next process
// may have it open, and a replaced file would take its records with it (#782).
func TestInputAudit_ACreateSettledAfterCloseLeavesTheFileAlone(t *testing.T) {
	a, dir := durableAuditStore(t)
	c := a.claimCreate("owner", "k", textSHA256("t"), "", time.Time{}, InputRecord{SHA256: textSHA256("t")},
		func() proofDecision { return proofDecision{} })
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	next := reloaded(t, dir, maxInputAuditRecords)
	path := filepath.Join(dir, inputAuditFile)
	info := logInfo(t, dir)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	a.settleCreate(c, "s", inputOutcomePending, true)

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(info, logInfo(t, dir)) || !bytes.Equal(before, after) {
		t.Error("the closed store changed the log")
	}
	next.begin(InputRecord{SHA256: textSHA256("later")})
	got := reloaded(t, dir, maxInputAuditRecords).query(inputAuditQuery{})
	if len(got.Records) != 2 {
		t.Fatalf("after a restart %+v, want the create and the next process's input", got.Records)
	}
	for _, r := range got.Records {
		if r.SHA256 == textSHA256("t") && (r.Outcome != inputOutcomeUnknown || r.Session != "") {
			t.Errorf("the create reads %q with session %q, want unknown with none", r.Outcome, r.Session)
		}
	}
}

func TestInputAudit_ALogWithDeadLinesIsCompactedSoonAfterLoad(t *testing.T) {
	a, dir := durableAuditStore(t)
	a.finish(a.begin(InputRecord{Session: "s"}), "submitted")
	a.close()
	if n := logLines(t, dir); n != 3 {
		t.Fatalf("log has %d lines, want the marker, the pending line and the final one", n)
	}
	reloaded(t, dir, maxInputAuditRecords).query(inputAuditQuery{Session: "s"})
	if n := logLines(t, dir); n != 2 {
		t.Errorf("log has %d lines after the first query, want it compacted", n)
	}
}

func TestInputAudit_AFailedCompactionWaitsForTheNextBatch(t *testing.T) {
	a, dir := durableAuditStore(t)
	id := a.begin(InputRecord{Session: "s"})
	batch := func() {
		for i := 0; i < inputAuditCompactBatch; i++ {
			a.finish(id, "submitted")
		}
	}
	batch()
	// No temporary file can be made there; the open log still takes appends.
	a.dir = filepath.Join(dir, "gone")
	a.query(inputAuditQuery{Session: "s"})
	a.dir = dir
	full := logLines(t, dir)
	a.query(inputAuditQuery{Session: "s"})
	if n := logLines(t, dir); n != full {
		t.Errorf("log has %d lines, want %d: the next call must not retry", n, full)
	}
	batch()
	a.query(inputAuditQuery{Session: "s"})
	if n := logLines(t, dir); n != 2 {
		t.Errorf("log has %d lines after another batch, want it compacted", n)
	}
	// The same for a compaction the hour called for.
	later := time.Now().Add(inputAuditCompactEvery + time.Second)
	a.now = func() time.Time { return later }
	a.finish(id, "submitted")
	a.dir = filepath.Join(dir, "gone")
	a.query(inputAuditQuery{Session: "s"})
	a.dir = dir
	a.query(inputAuditQuery{Session: "s"})
	if n := logLines(t, dir); n != 3 {
		t.Errorf("log has %d lines, want 3: the next call must not retry", n)
	}
}

func TestInputAudit_ABatchIsAtLeastAsManyLinesAsTheLiveRecords(t *testing.T) {
	a, dir := durableAuditStore(t)
	live := inputAuditCompactBatch + inputAuditCompactBatch/2
	for i := 0; i < live; i++ {
		a.adoptLocked(InputRecord{ID: strconv.Itoa(i), At: time.Now().UTC(), Session: "s"})
	}
	if err := a.rewriteLocked(); err != nil {
		t.Fatal(err)
	}
	dead := func(n int) {
		for i := 0; i < n; i++ {
			a.finish("0", "submitted")
		}
		a.query(inputAuditQuery{Session: "s"})
	}
	dead(inputAuditCompactBatch)
	if n := logLines(t, dir); n != 1+live+inputAuditCompactBatch {
		t.Fatalf("log has %d lines, want a floor's worth of dead lines left while the live records number more", n)
	}
	dead(live - inputAuditCompactBatch)
	if n := logLines(t, dir); n != 1+live {
		t.Errorf("log has %d lines once the dead number the live, want it compacted", n)
	}
}

// The benchmarks for #752: audit time under the lock at a log of n records.
// TMPDIR picks the disk. On a memory filesystem the syncs cost nothing, so the
// figures there are the store's own work, not what an input waits.
func benchAuditStore(b *testing.B, n int) *inputAuditStore {
	b.Helper()
	st, err := state.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	a := newInputAuditStore()
	if err := a.load(st); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = a.close() })
	at := time.Now().UTC()
	for i := 0; i < n; i++ {
		id := "seed-" + strconv.Itoa(i)
		a.adoptLocked(InputRecord{ID: id, At: at, Principal: "person via peer", Machine: "owner",
			Session: "0f8c2b1e-0000-4000-8000-000000000000", SHA256: textSHA256(id), Bytes: 120,
			HumanRelay: true, Via: inputViaPeer, Direction: "relayed-in", Outcome: "submitted"})
	}
	if err := a.rewriteLocked(); err != nil {
		b.Fatal(err)
	}
	return a
}

func BenchmarkInputAudit(b *testing.B) {
	for _, n := range []int{100, 99000, maxInputAuditRecords} {
		b.Run("input/"+strconv.Itoa(n), func(b *testing.B) {
			a := benchAuditStore(b, n)
			for b.Loop() {
				a.finish(a.begin(InputRecord{Session: "s", SHA256: textSHA256("t")}), "submitted")
			}
		})
		b.Run("replayedCreate/"+strconv.Itoa(n), func(b *testing.B) {
			a := benchAuditStore(b, n)
			// The key's first create, so every one measured is a replay of it.
			a.claimCreate("owner", "k", textSHA256("k"), "", time.Time{}, InputRecord{Session: "s", SHA256: textSHA256("k")},
				func() proofDecision { return proofDecision{} })
			for b.Loop() {
				replayedCreate(a, "k")
			}
		})
		// What a batch or the hour still costs once.
		b.Run("compaction/"+strconv.Itoa(n), func(b *testing.B) {
			a := benchAuditStore(b, n)
			for b.Loop() {
				if err := a.rewriteLocked(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
