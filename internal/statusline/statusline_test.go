package statusline

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

var now = time.Unix(1785760000, 0)

// engine is one session's status line, redrawn the way the CLI redraws it: the
// same session_id and API time counter until an answer arrives.
type engine struct {
	t       *testing.T
	dir     string
	id      string
	counter float64
	account Account
}

// startEngine is a session that has redrawn once and had no answer yet: counter 0
// and no windows, which is what the CLI's first document carries.
func startEngine(t *testing.T, account Account) *engine {
	t.Helper()
	e := &engine{t: t, dir: filepath.Join(t.TempDir(), "s"), id: "c-1", account: account}
	e.redraw(now.Add(-time.Hour))
	return e
}

// redraw is a redraw with no new answer: the document still carries windows.
func (e *engine) redraw(at time.Time, windows ...Window) {
	e.t.Helper()
	n := e.counter
	if err := Write(e.dir, "default", e.account, Redraw{SessionID: e.id, APIDurationMS: &n, Windows: windows}, at); err != nil {
		e.t.Fatal(err)
	}
}

// answer is the redraw after an answer: the counter has grown.
func (e *engine) answer(at time.Time, windows ...Window) {
	e.t.Helper()
	e.counter += 1000
	e.redraw(at, windows...)
}

func (e *engine) file() Figures {
	e.t.Helper()
	f, err := ReadFile(filepath.Join(e.dir, FileName))
	if err != nil {
		e.t.Fatal(err)
	}
	return f
}

// merged is what the service reports for account over these sessions.
func merged(t *testing.T, account Account, at time.Time, sessions ...*engine) (map[string]float64, time.Time) {
	t.Helper()
	var readings []AccountReading
	for _, e := range sessions {
		for _, r := range e.file().Accounts {
			if sameAccount(r.Account, account) {
				readings = append(readings, r)
			}
		}
	}
	windows, fetchedAt, _ := Merge(readings, at)
	got := map[string]float64{}
	for _, w := range windows {
		got[w.Window] = w.UsedPercent
	}
	return got, fetchedAt
}

func win(name string, used float64, resets time.Time) Window {
	return Window{Window: name, UsedPercent: used, ResetsAt: resets}
}

// needsSh skips a test whose subject is a status line command run through sh.
func needsSh(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("runs the person's status line command through sh (windows, #303)")
	}
}

func TestWindowName(t *testing.T) {
	for in, want := range map[string]string{
		"five_hour":       "5h",
		"seven_day":       "weekly",
		"seven_day_opus":  "opus-weekly",
		"seven_day_a_b":   "a-b-weekly",
		"something_novel": "something-novel",
	} {
		if got := WindowName(in); got != want {
			t.Errorf("WindowName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseFigures(t *testing.T) {
	doc := `{"cwd":"/x","transcript_path":"/secret/t.jsonl","rate_limits":{
	  "seven_day":{"used_percentage":94,"resets_at":1785800000},
	  "five_hour":{"used_percentage":3.5,"resets_at":"2026-08-04T12:00:00Z"},
	  "seven_day_opus":{"used_percentage":1,"resets_at":1785800000000},
	  "no_reset":{"used_percentage":50},
	  "no_percent":{"resets_at":1785800000},
	  "bad":{"used_percentage":1,"resets_at":"soon"}}}`
	got := ParseFigures([]byte(doc))
	if len(got) != 3 {
		t.Fatalf("figures = %+v, want the three complete windows", got)
	}
	by := map[string]Window{}
	for _, w := range got {
		by[w.Window] = w
	}
	if w := by["weekly"]; w.UsedPercent != 94 || w.ResetsAt.Unix() != 1785800000 {
		t.Errorf("weekly = %+v", w)
	}
	if w := by["5h"]; w.UsedPercent != 3.5 || w.ResetsAt.Format(time.RFC3339) != "2026-08-04T12:00:00Z" {
		t.Errorf("5h = %+v", w)
	}
	if w := by["opus-weekly"]; w.ResetsAt.Unix() != 1785800000 {
		t.Errorf("a reset time in milliseconds was read as %v", w.ResetsAt)
	}
	for _, bad := range []string{``, `not json`, `{}`, `{"rate_limits":null}`, `{"rate_limits":{"a":null}}`} {
		if got := ParseFigures([]byte(bad)); len(got) != 0 {
			t.Errorf("ParseFigures(%q) = %+v, want none", bad, got)
		}
	}
}

func TestWriteKeepsOnlyFiguresAndMergesAndIsOwnerOnly(t *testing.T) {
	e := startEngine(t, Account{})
	soon, later := now.Add(time.Hour), now.Add(48*time.Hour)
	e.answer(now, win("weekly", 10, later))
	// An answer that carries only 5h keeps the weekly reading; one with no window changes no reading.
	e.answer(now.Add(time.Minute), win("5h", 20, soon))
	e.answer(now.Add(2 * time.Minute))
	f := e.file()
	if len(f.Accounts) != 1 || f.Credential != "default" || !f.Accounts[0].FetchedAt.Equal(now.Add(time.Minute)) {
		t.Errorf("figures = %+v", f)
	}
	if ws := f.Accounts[0].Windows; len(ws) != 2 {
		t.Errorf("windows = %+v, want both merged into one reading", ws)
	}
	if f.Baseline == nil || f.Baseline.APIDurationMS != 3000 || f.Baseline.SessionID != "c-1" {
		t.Errorf("baseline = %+v, want the last redraw's", f.Baseline)
	}
	if info, _ := os.Stat(filepath.Join(e.dir, FileName)); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want owner-only", info.Mode())
	}
	if info, _ := os.Stat(e.dir); info.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v, want owner-only", info.Mode())
	}
	// A window past its reset is dropped by the next write rather than carried.
	e.answer(soon.Add(time.Minute), win("weekly", 11, later))
	f = e.file()
	if len(f.Accounts) != 1 || len(f.Accounts[0].Windows) != 1 || f.Accounts[0].Windows[0].Window != "weekly" {
		t.Errorf("figures = %+v, want the 5h window dropped after its reset", f)
	}
	if entries, _ := os.ReadDir(e.dir); len(entries) != 1 {
		t.Errorf("the directory holds %v, want only the figures file", entries)
	}
}

func TestParseRedraw(t *testing.T) {
	// The fields as the CLI (2.1.357) sends them.
	doc := `{"session_id":"c68145c1","cost":{"total_cost_usd":0.000128,"total_api_duration_ms":1035},` +
		`"rate_limits":{"seven_day":{"used_percentage":3,"resets_at":1798383600}}}`
	r := ParseRedraw([]byte(doc))
	if r.SessionID != "c68145c1" || r.APIDurationMS == nil || *r.APIDurationMS != 1035 || len(r.Windows) != 1 {
		t.Errorf("redraw = %+v", r)
	}
	if r := ParseRedraw([]byte(`{"session_id":"x","cost":{"total_api_duration_ms":0}}`)); r.APIDurationMS == nil || *r.APIDurationMS != 0 {
		t.Errorf("a counter of 0 is a counter, got %+v", r)
	}
	for _, none := range []string{``, `not json`, `{}`, `{"cost":{}}`, `{"cost":null}`, `{"cost":{"total_api_duration_ms":"9"}}`} {
		if r := ParseRedraw([]byte(none)); r.APIDurationMS != nil || r.SessionID != "" {
			t.Errorf("ParseRedraw(%q) = %+v, want neither field", none, r)
		}
	}
}

// muster #772: an idle session's redraw must not beat another session's newer value.
func TestAnIdleRedrawOfAnOldValueDoesNotBeatANewerReading(t *testing.T) {
	a := Account{Email: "a@example.com"}
	week := now.Add(48 * time.Hour)
	idle, busy := startEngine(t, a), startEngine(t, a)
	idle.answer(now, win("weekly", 77, week))
	busy.answer(now.Add(time.Minute), win("weekly", 100, week))
	idle.redraw(now.Add(2*time.Minute), win("weekly", 77, week))
	got, at := merged(t, a, now.Add(3*time.Minute), idle, busy)
	if got["weekly"] != 100 || !at.Equal(now.Add(time.Minute)) {
		t.Errorf("weekly = %v as of %v, want 100 as of the answer that read it", got["weekly"], at)
	}
}

// A real reset in the middle of a window (same reset time) must show: the higher
// percent does not win, the later answer does.
func TestARealResetToZeroWithTheSameResetTimeShows(t *testing.T) {
	a := Account{Email: "a@example.com"}
	week := now.Add(48 * time.Hour)
	one, two := startEngine(t, a), startEngine(t, a)
	one.answer(now, win("weekly", 97, week))
	two.answer(now.Add(time.Minute), win("weekly", 97, week))
	one.answer(now.Add(2*time.Minute), win("weekly", 0, week))
	if got, _ := merged(t, a, now.Add(3*time.Minute), one, two); got["weekly"] != 0 {
		t.Errorf("weekly = %v, want the reset to 0", got["weekly"])
	}
}

func TestARedrawAfterALoginSwitchDoesNotReachTheNewAccount(t *testing.T) {
	a, b := Account{Email: "a@example.com", Plan: "max"}, Account{Email: "b@example.com", Plan: "pro"}
	week := now.Add(48 * time.Hour)
	// One session that had saved figures under a, and one that had saved none.
	saved, unsaved := startEngine(t, a), startEngine(t, a)
	saved.answer(now, win("weekly", 77, week))
	for name, e := range map[string]*engine{"with saved figures": saved, "with none": unsaved} {
		forB := func() int {
			got, _ := merged(t, b, now.Add(time.Hour), e)
			return len(got)
		}
		e.account = b
		// An idle redraw under b, with a's figures, also a percent a never saved here.
		e.redraw(now.Add(time.Minute), win("weekly", 77, week))
		e.redraw(now.Add(2*time.Minute), win("weekly", 83, week))
		if forB() != 0 {
			t.Errorf("%s: a redraw reached the new account: %+v", name, e.file().Accounts)
		}
		// The next real answer does.
		e.answer(now.Add(3*time.Minute), win("weekly", 5, week))
		if got, _ := merged(t, b, now.Add(time.Hour), e); got["weekly"] != 5 {
			t.Errorf("%s: after an answer under b: %v, want 5", name, got)
		}
	}
	// The first account keeps its own reading.
	if got, _ := merged(t, a, now.Add(time.Hour), saved); got["weekly"] != 77 {
		t.Errorf("account a = %v, want its 77 kept", got)
	}
}

// The first answer seen together with the account change may have been asked
// under the old account, so it is not recorded; the one after it is.
func TestTheFirstAnswerSeenWithALoginSwitchIsNotRecorded(t *testing.T) {
	a, b := Account{Email: "a@example.com"}, Account{Email: "b@example.com"}
	week := now.Add(48 * time.Hour)
	e := startEngine(t, a)
	e.account = b
	e.answer(now, win("weekly", 77, week))
	if f := e.file(); len(f.Accounts) != 0 {
		t.Errorf("accounts = %+v, want nothing recorded", f.Accounts)
	}
	e.answer(now.Add(time.Minute), win("weekly", 5, week))
	if got, _ := merged(t, b, now.Add(time.Hour), e); got["weekly"] != 5 {
		t.Errorf("account b = %v, want 5", got)
	}
}

// /clear sends the counter back to 0 with the old figures still in the document.
func TestAClearSavesNothingUntilTheNextAnswer(t *testing.T) {
	for name, newID := range map[string]string{"the same session_id": "c-1", "a new session_id": "c-2"} {
		a := Account{Email: "a@example.com"}
		week := now.Add(48 * time.Hour)
		e, other := startEngine(t, a), startEngine(t, a)
		e.answer(now, win("weekly", 40, week))
		e.answer(now, win("weekly", 40, week))
		other.answer(now.Add(time.Minute), win("weekly", 90, week))

		e.id, e.counter = newID, 0
		e.redraw(now.Add(2*time.Minute), win("weekly", 40, week))
		e.redraw(now.Add(3*time.Minute), win("weekly", 40, week))
		if got, _ := merged(t, a, now.Add(time.Hour), e, other); got["weekly"] != 90 {
			t.Errorf("%s: weekly = %v, want the figures after /clear not saved", name, got["weekly"])
		}
		// The counter starts over, below where it was, and the next answer is saved.
		e.counter = 0
		e.counter += 493
		e.redraw(now.Add(4*time.Minute), win("weekly", 92, week))
		if got, _ := merged(t, a, now.Add(time.Hour), e, other); got["weekly"] != 92 {
			t.Errorf("%s: weekly = %v, want the answer after /clear", name, got["weekly"])
		}
	}
}

// A counter belongs to its conversation: one the CLI switched to may already hold
// more API time than the last one, and that is not a new answer.
func TestAnotherConversationIsNotComparedWithTheLastOne(t *testing.T) {
	a := Account{Email: "a@example.com"}
	week := now.Add(48 * time.Hour)
	e := startEngine(t, a)
	e.answer(now, win("weekly", 40, week))
	e.id, e.counter = "c-2", 9000
	e.redraw(now.Add(time.Minute), win("weekly", 12, week))
	if got, _ := merged(t, a, now.Add(time.Hour), e); got["weekly"] != 40 {
		t.Errorf("weekly = %v, want the other conversation's first redraw not saved", got["weekly"])
	}
	e.answer(now.Add(2*time.Minute), win("weekly", 41, week))
	if got, _ := merged(t, a, now.Add(time.Hour), e); got["weekly"] != 41 {
		t.Errorf("weekly = %v, want its next answer saved", got["weekly"])
	}
}

func TestAWindowMissingFromAProvenDocumentKeepsItsReadTime(t *testing.T) {
	a := Account{Email: "a@example.com"}
	soon, week := now.Add(3*time.Hour), now.Add(48*time.Hour)
	one, two := startEngine(t, a), startEngine(t, a)
	one.answer(now, win("5h", 10, soon), win("weekly", 20, week))
	two.answer(now.Add(time.Minute), win("5h", 15, soon))
	one.answer(now.Add(2*time.Minute), win("weekly", 21, week))
	got, at := merged(t, a, now.Add(time.Hour), one, two)
	if got["5h"] != 15 || got["weekly"] != 21 || !at.Equal(now.Add(2*time.Minute)) {
		t.Errorf("merged = %v as of %v, want two's 5h: one's was not read again", got, at)
	}
	for _, w := range one.file().Accounts[0].Windows {
		want := now
		if w.Window == "weekly" {
			want = now.Add(2 * time.Minute)
		}
		if !w.ReadAt.Equal(want) {
			t.Errorf("%s readAt = %v, want %v", w.Window, w.ReadAt, want)
		}
	}
}

// A file a build before muster #772 left holds no read time, and its fetchedAt was
// stamped by any redraw: it loses to a proven reading however late that stamp is,
// and still shows when there is nothing better.
func TestAnOlderBuildsReadingRanksBelowAProvenOne(t *testing.T) {
	week := now.Add(48 * time.Hour)
	stamp := now.Add(time.Hour).UTC().Format(time.RFC3339)
	windows := `"windows":[{"window":"weekly","usedPercent":77,"resetsAt":"2030-01-01T00:00:00Z"},` +
		`{"window":"5h","usedPercent":8,"resetsAt":"2030-01-01T00:00:00Z"}]`
	account := `"account":{"email":"a@example.com"}`
	for name, body := range map[string]string{
		"single account": `{"credential":"default",` + account + `,` + windows + `,"fetchedAt":"` + stamp + `"}`,
		"per account":    `{"credential":"default","accounts":[{` + account + `,` + windows + `,"fetchedAt":"` + stamp + `"}]}`,
	} {
		p := filepath.Join(t.TempDir(), FileName)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		old, err := ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		e := startEngine(t, Account{Email: "a@example.com"})
		e.answer(now, win("weekly", 100, week))
		readings := append(e.file().Accounts, old.Accounts...)
		got, at, ok := Merge(readings, now.Add(2*time.Hour-time.Minute))
		if !ok || len(got) != 2 || got[0].UsedPercent != 8 || got[1].UsedPercent != 100 {
			t.Errorf("%s: merged = %+v, want the proven weekly and the older build's 5h", name, got)
		}
		if !at.Equal(now) {
			t.Errorf("%s: fetchedAt = %v, want the proven read time, not the older build's stamp", name, at)
		}
		if _, at, ok := Merge(old.Accounts, now); !ok || at.UTC().Format(time.RFC3339) != stamp {
			t.Errorf("%s: alone: ok=%v at=%v, want it still shown with its own stamp", name, ok, at)
		}
	}
}

// TestReadFileReadsTheLegacySingleAccountShape: a file the build before the
// per-account change wrote (a single account, its windows and fetchedAt at the
// top level) still reads as one account's reading, and the next write merges with
// it (muster #632).
func TestReadFileReadsTheLegacySingleAccountShape(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"credential":"default","account":{"email":"a@example.com","plan":"max"},` +
		`"windows":[{"window":"weekly","usedPercent":94,"resetsAt":"2030-01-01T00:00:00Z"}],` +
		`"fetchedAt":"2026-08-04T00:00:00Z"}`
	p := filepath.Join(dir, FileName)
	if err := os.WriteFile(p, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if f.Credential != "default" || len(f.Accounts) != 1 {
		t.Fatalf("figures = %+v, want one reading", f)
	}
	r := f.Accounts[0]
	if r.Account.Email != "a@example.com" || r.Account.Plan != "max" {
		t.Errorf("account = %+v", r.Account)
	}
	if len(r.Windows) != 1 || r.Windows[0].Window != "weekly" || r.Windows[0].UsedPercent != 94 {
		t.Errorf("windows = %+v", r.Windows)
	}
	if r.FetchedAt.Format(time.RFC3339) != "2026-08-04T00:00:00Z" {
		t.Errorf("fetchedAt = %v", r.FetchedAt)
	}
	// The next write reads the legacy file and merges into its account.
	a := Account{Email: "a@example.com", Plan: "max"}
	e := &engine{t: t, dir: dir, id: "c-1", account: a}
	e.redraw(now)
	e.answer(now, win("5h", 20, now.Add(time.Hour)))
	f, _ = ReadFile(p)
	if len(f.Accounts) != 1 || len(f.Accounts[0].Windows) != 2 {
		t.Errorf("a write over a legacy file = %+v, want one reading with both windows", f.Accounts)
	}
}

func TestReadAccount(t *testing.T) {
	dir := t.TempDir()
	if got := ReadAccount(filepath.Join(dir, "absent.json")); got != (Account{}) {
		t.Errorf("absent = %+v, want the zero account", got)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadAccount(bad); got != (Account{}) {
		t.Errorf("non-JSON = %+v, want the zero account", got)
	}

	p := filepath.Join(dir, "store.json")
	// The email is oauthAccount.emailAddress; the plan is subscriptionType first.
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"oauthAccount":{"emailAddress":"a@example.com","subscriptionType":"max"},"other":"ignored"}`)
	if got := ReadAccount(p); got != (Account{Email: "a@example.com", Plan: "max"}) {
		t.Errorf("account = %+v", got)
	}
	// No subscriptionType: organizationType, without the engine's prefix.
	write(`{"oauthAccount":{"emailAddress":"b@example.com","organizationType":"claude_pro"}}`)
	if got := ReadAccount(p); got != (Account{Email: "b@example.com", Plan: "pro"}) {
		t.Errorf("account = %+v, want the organization type with the prefix stripped", got)
	}
	// No plan field anywhere reads as unknown, not an error.
	write(`{"oauthAccount":{"emailAddress":"c@example.com"}}`)
	if got := ReadAccount(p); got != (Account{Email: "c@example.com"}) {
		t.Errorf("account = %+v, want the email with no plan", got)
	}
	// A store naming no account email reads as the zero account, even with a
	// top-level plan: a plan with no account is attributed to no one.
	write(`{"subscriptionType":"max"}`)
	if got := ReadAccount(p); got != (Account{}) {
		t.Errorf("account = %+v, want the zero account", got)
	}
}

// TestReadAccountPlanWords is #732: the plan word is planDisplayName "Ultra"
// first, then today's base word, then a Max-shaped rate-limit tier only when the
// base word is "max". A team, enterprise or pro plan is never changed by a tier.
func TestReadAccountPlanWords(t *testing.T) {
	p := filepath.Join(t.TempDir(), "store.json")
	for _, tc := range []struct{ name, body, want string }{
		{
			"Ultra: planDisplayName wins over a max organization and its tier",
			`{"oauthAccount":{"emailAddress":"a@example.com","planDisplayName":"Ultra",` +
				`"organizationType":"claude_max","organizationRateLimitTier":"default_claude_max_20x","userRateLimitTier":null}}`,
			"ultra",
		},
		{
			"Ultra in any case, trimmed",
			`{"oauthAccount":{"emailAddress":"a@example.com","planDisplayName":"  uLtRa  "}}`,
			"ultra",
		},
		{
			"Max 5x from the organization tier",
			`{"oauthAccount":{"emailAddress":"a@example.com","organizationType":"claude_max","organizationRateLimitTier":"default_claude_max_5x"}}`,
			"max_5x",
		},
		{
			"Max 20x from the organization tier",
			`{"oauthAccount":{"emailAddress":"a@example.com","organizationType":"claude_max","organizationRateLimitTier":"default_claude_max_20x"}}`,
			"max_20x",
		},
		{
			"the user tier is read first when it is a non-empty string",
			`{"oauthAccount":{"emailAddress":"a@example.com","organizationType":"claude_max",` +
				`"userRateLimitTier":"default_claude_max_5x","organizationRateLimitTier":"default_claude_max_20x"}}`,
			"max_5x",
		},
		{
			"a null user tier falls through to the organization tier",
			`{"oauthAccount":{"emailAddress":"a@example.com","organizationType":"claude_max",` +
				`"userRateLimitTier":null,"organizationRateLimitTier":"default_claude_max_20x"}}`,
			"max_20x",
		},
		{
			"a base word of max with an unknown tier stays a bare max",
			`{"oauthAccount":{"emailAddress":"a@example.com","organizationType":"claude_max","organizationRateLimitTier":"default"}}`,
			"max",
		},
		{
			"a base word of max with no tier stays a bare max",
			`{"oauthAccount":{"emailAddress":"a@example.com","organizationType":"claude_max"}}`,
			"max",
		},
		{
			"pro",
			`{"oauthAccount":{"emailAddress":"a@example.com","subscriptionType":"pro"}}`,
			"pro",
		},
		{
			"team",
			`{"oauthAccount":{"emailAddress":"a@example.com","organizationType":"claude_team"}}`,
			"team",
		},
		{
			"a team organization with a Max-shaped tier is still a team",
			`{"oauthAccount":{"emailAddress":"a@example.com","organizationType":"claude_team","organizationRateLimitTier":"default_claude_max_20x"}}`,
			"team",
		},
		{
			"an enterprise organization with a Max-shaped tier is still enterprise",
			`{"oauthAccount":{"emailAddress":"a@example.com","organizationType":"claude_enterprise","organizationRateLimitTier":"default_claude_max_20x"}}`,
			"enterprise",
		},
		{
			"a store with none of the new fields is unchanged",
			`{"oauthAccount":{"emailAddress":"a@example.com","subscriptionType":"max"}}`,
			"max",
		},
	} {
		if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		got := ReadAccount(p)
		if got.Email != "a@example.com" || got.Plan != tc.want {
			t.Errorf("%s: account = %+v, want plan %q", tc.name, got, tc.want)
		}
	}
}

func TestPlanName(t *testing.T) {
	for _, tc := range []struct{ display, sub, org, want string }{
		{"", "max", "", "max"},
		{"", "", "claude_pro", "pro"},
		{"", "", "claude_max", "max"},
		{"", "", "enterprise", "enterprise"},
		{"", "", "", ""},
		{"", "  pro  ", "claude_max", "pro"},
		{"Ultra", "", "claude_max", "ultra"},
		{"  ultra  ", "", "", "ultra"},
		{"ULTRA", "max", "", "ultra"},
		{"Max", "", "claude_max", "max"},
		{"", "", "team", "team"},
	} {
		if got := planName(tc.display, tc.sub, tc.org); got != tc.want {
			t.Errorf("planName(%q, %q, %q) = %q, want %q", tc.display, tc.sub, tc.org, got, tc.want)
		}
	}
}

func TestMaxTier(t *testing.T) {
	for _, tc := range []struct{ base, user, org, want string }{
		{"max", "", "default_claude_max_20x", "max_20x"},
		{"max", "default_claude_max_5x", "default_claude_max_20x", "max_5x"},
		{"max", "", "default_claude_max_5x", "max_5x"},
		{"max", "  default_claude_max_20x  ", "", "max_20x"},
		{"max", "", "", "max"},
		{"max", "", "default", "max"},
		{"max", "", "default_claude_pro", "max"},
		{"pro", "", "default_claude_max_20x", "pro"},
		{"team", "", "default_claude_max_20x", "team"},
		{"enterprise", "", "default_claude_max_20x", "enterprise"},
		{"ultra", "", "default_claude_max_20x", "ultra"},
	} {
		if got := maxTier(tc.base, tc.user, tc.org); got != tc.want {
			t.Errorf("maxTier(%q, %q, %q) = %q, want %q", tc.base, tc.user, tc.org, got, tc.want)
		}
	}
}

func TestMerge(t *testing.T) {
	soon, later := now.Add(time.Hour), now.Add(48*time.Hour)
	old := AccountReading{FetchedAt: now.Add(-time.Hour), Windows: []Window{win("5h", 1, soon), win("weekly", 2, later), win("gone", 3, now.Add(-time.Second))}}
	newer := AccountReading{FetchedAt: now, Windows: []Window{win("5h", 9, soon)}}
	got, at, ok := Merge([]AccountReading{old, newer}, now)
	if !ok || len(got) != 2 || got[0].Window != "5h" || got[0].UsedPercent != 9 || got[1].Window != "weekly" {
		t.Errorf("merge = %+v %v %v", got, at, ok)
	}
	if !at.Equal(now) {
		t.Errorf("fetchedAt = %v, want the newest reading used", at)
	}
	if _, _, ok := Merge(nil, now); ok {
		t.Error("nothing merged to something")
	}
}

// at redraws the session at a counter of its own choosing, the way a relay that
// finishes late does.
func (e *engine) at(counter float64, when time.Time, windows ...Window) {
	e.t.Helper()
	e.counter = counter
	e.redraw(when, windows...)
}

// saved is the weekly figure the session holds and the time it was read.
func (e *engine) saved() (float64, time.Time) {
	e.t.Helper()
	for _, r := range e.file().Accounts {
		for _, w := range r.Windows {
			if w.Window == "weekly" {
				return w.UsedPercent, w.ReadAt
			}
		}
	}
	return -1, time.Time{}
}

// Two relays of one session can overlap, and the earlier one can finish last. It
// must not move the baseline back and make an idle redraw look like an answer.
func TestALateRelayDoesNotMakeAnIdleRedrawCountAsAnAnswer(t *testing.T) {
	week := now.Add(48 * time.Hour)
	e := startEngine(t, Account{})
	e.at(1000, now, win("weekly", 77, week))
	e.at(2000, now.Add(time.Minute), win("weekly", 77, week))
	e.at(1000, now.Add(2*time.Minute), win("weekly", 77, week))
	e.at(2000, now.Add(time.Hour), win("weekly", 77, week))
	if _, read := e.saved(); !read.Equal(now.Add(time.Minute)) {
		t.Errorf("read at %v, want %v: the idle redraw saved the old figure again", read, now.Add(time.Minute))
	}
}

// A /clear sends the counter to 0, under a new session_id on the engine measured
// for ADR 577 and, in case another keeps it, under the same one. A relay from
// before it that finishes after it must not hide the answers that follow.
func TestAClearIsNotUndoneByARelayThatFinishesAfterIt(t *testing.T) {
	week := now.Add(48 * time.Hour)
	for name, newID := range map[string]string{"the same session_id": "c-1", "a new session_id": "c-2"} {
		for order, late := range map[string]bool{"in order": false, "with a late relay": true} {
			t.Run(name+", "+order, func(t *testing.T) {
				e := startEngine(t, Account{})
				e.at(1000, now, win("weekly", 40, week))
				e.at(2000, now.Add(time.Minute), win("weekly", 40, week))
				e.id = newID
				e.at(0, now.Add(2*time.Minute), win("weekly", 40, week))
				if late {
					e.id = "c-1"
					e.at(2000, now.Add(3*time.Minute), win("weekly", 40, week))
					e.id = newID
				}
				if _, read := e.saved(); !read.Equal(now.Add(time.Minute)) {
					t.Errorf("read at %v before the next answer, want %v", read, now.Add(time.Minute))
				}
				e.at(493, now.Add(4*time.Minute), win("weekly", 41, week))
				if got, read := e.saved(); got != 41 || !read.Equal(now.Add(4*time.Minute)) {
					t.Errorf("weekly = %v read %v, want the 41 of the answer after /clear", got, read)
				}
			})
		}
	}
}

// Going back to a conversation that was left shows the counter it was left at.
// Only that one redraw is passed over; the answers after it count again.
func TestReturningToALeftConversationSkipsAtMostOneAnswer(t *testing.T) {
	week := now.Add(48 * time.Hour)
	e := startEngine(t, Account{})
	e.at(1000, now, win("weekly", 40, week))
	e.at(2000, now, win("weekly", 40, week))
	e.id = "c-2"
	e.at(500, now.Add(time.Minute), win("weekly", 40, week))
	e.id = "c-1"
	e.at(2000, now.Add(2*time.Minute), win("weekly", 40, week))
	e.at(3000, now.Add(3*time.Minute), win("weekly", 50, week))
	e.at(4000, now.Add(4*time.Minute), win("weekly", 51, week))
	if got, _ := e.saved(); got != 51 {
		t.Errorf("weekly = %v, want 51", got)
	}
}

// What the engine sends around a refused request, measured for ADR 577: the
// counter stays where it was and the refusing window's percentage goes up.
func TestAFigureCarriedOnlyByARefusedRequestIsSaved(t *testing.T) {
	five, week := now.Add(time.Hour), now.Add(48*time.Hour)
	doc := func(used float64) []Window { return []Window{win("5h", used, five), win("weekly", 20, week)} }
	fiveHour := func(e *engine) (float64, time.Time, time.Time) {
		var used float64 = -1
		var read, weekly time.Time
		for _, r := range e.file().Accounts {
			for _, w := range r.Windows {
				switch w.Window {
				case "5h":
					used, read = w.UsedPercent, w.ReadAt
				case "weekly":
					weekly = w.ReadAt
				}
			}
		}
		return used, read, weekly
	}

	t.Run("after an answer", func(t *testing.T) {
		e := startEngine(t, Account{})
		e.at(410, now, doc(40)...)
		e.redraw(now.Add(time.Minute), doc(40)...)
		e.redraw(now.Add(2*time.Minute), doc(100)...) // the refusal
		used, read, weekly := fiveHour(e)
		if used != 100 || !read.Equal(now.Add(2*time.Minute)) {
			t.Errorf("5h = %v read %v, want the refusal's 100", used, read)
		}
		if !weekly.Equal(now) {
			t.Errorf("weekly read at %v, want %v: a figure that did not move is not read again", weekly, now)
		}
		e.redraw(now.Add(3*time.Minute), doc(100)...) // idle, and a second refusal
		if _, read, _ := fiveHour(e); !read.Equal(now.Add(2 * time.Minute)) {
			t.Errorf("5h read at %v after an idle redraw, want %v", read, now.Add(2*time.Minute))
		}
	})

	t.Run("with no answer before it", func(t *testing.T) {
		e := startEngine(t, Account{})
		e.redraw(now, doc(100)...)
		if used, _, _ := fiveHour(e); used != 100 {
			t.Errorf("5h = %v, want the refusal's 100", used)
		}
	})

	t.Run("after a /clear", func(t *testing.T) {
		e := startEngine(t, Account{})
		e.at(408, now, doc(40)...)
		e.id = "c-2"
		e.at(0, now.Add(time.Minute), doc(40)...)
		if used, read, _ := fiveHour(e); used != 40 || !read.Equal(now) {
			t.Errorf("5h = %v read %v, want the /clear redraw not saved", used, read)
		}
		e.redraw(now.Add(2*time.Minute), doc(100)...)
		if used, _, _ := fiveHour(e); used != 100 {
			t.Errorf("5h = %v, want the refusal's 100", used)
		}
	})

	t.Run("a relay from before the refusal finishing after it", func(t *testing.T) {
		e := startEngine(t, Account{})
		e.at(410, now, doc(40)...)
		e.redraw(now.Add(time.Minute), doc(100)...)
		e.redraw(now.Add(2*time.Minute), doc(40)...)  // late
		e.redraw(now.Add(3*time.Minute), doc(100)...) // idle
		if used, read, _ := fiveHour(e); used != 100 || !read.Equal(now.Add(time.Minute)) {
			t.Errorf("5h = %v read %v, want 100 read at the refusal", used, read)
		}
	})

	t.Run("a later window at a lower percentage", func(t *testing.T) {
		e := startEngine(t, Account{})
		e.at(410, now, doc(100)...)
		next := five.Add(5 * time.Hour)
		e.redraw(five.Add(time.Minute), win("5h", 3, next), win("weekly", 100, week))
		if used, _, _ := fiveHour(e); used != 3 {
			t.Errorf("5h = %v, want the new window's 3", used)
		}
	})

	t.Run("an old window whose reset has passed", func(t *testing.T) {
		e := startEngine(t, Account{})
		e.at(410, now, win("5h", 3, five.Add(5*time.Hour)))
		e.redraw(five.Add(time.Minute), win("5h", 90, five))
		if used, _, _ := fiveHour(e); used != 3 {
			t.Errorf("5h = %v, want the live 3 kept", used)
		}
	})

	// The request refused right after a switch may still have been signed in as
	// the old account, so only an answer under the new one opens the rule again.
	t.Run("a login switch", func(t *testing.T) {
		e := startEngine(t, Account{Email: "a@example.com"})
		e.at(410, now, doc(40)...)
		e.account = Account{Email: "b@example.com"}
		e.redraw(now.Add(time.Minute), doc(40)...)
		e.redraw(now.Add(2*time.Minute), doc(100)...)
		e.id = "c-2"
		e.at(0, now.Add(2*time.Minute), doc(100)...)
		e.redraw(now.Add(2*time.Minute), win("5h", 101, five))
		if got, _ := merged(t, e.account, now.Add(3*time.Minute), e); len(got) != 0 {
			t.Errorf("account b = %v, want nothing saved before an answer under it", got)
		}
		e.at(800, now.Add(3*time.Minute), doc(30)...)
		e.redraw(now.Add(4*time.Minute), doc(100)...)
		if got, _ := merged(t, e.account, now.Add(5*time.Minute), e); got["5h"] != 100 {
			t.Errorf("account b = %v, want the refusal's 100", got)
		}
	})
}

// A file written before this rule does not say what the last redraw carried, so
// an idle redraw at its counter cannot be told from a refusal and saves nothing.
func TestAnIdleRedrawAfterAnUpgradeSavesNothing(t *testing.T) {
	week := now.Add(48 * time.Hour)
	e := startEngine(t, Account{})
	old := `{"credential":"default","baseline":{"sessionId":"c-1","apiDurationMs":410},"accounts":[]}`
	if err := os.WriteFile(filepath.Join(e.dir, FileName), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	e.at(410, now, win("weekly", 40, week))
	e.redraw(now.Add(time.Minute), win("weekly", 40, week))
	if f := e.file(); len(f.Accounts) != 0 {
		t.Fatalf("accounts = %+v, want nothing saved", f.Accounts)
	}
	// What that redraw carried is now on file, so a refusal after it shows.
	e.redraw(now.Add(2*time.Minute), win("weekly", 100, week))
	if got, _ := e.saved(); got != 100 {
		t.Errorf("weekly = %v, want the refusal's 100", got)
	}
}

// ownLine writes a settings file naming a status line command that prints tag and the
// cwd the CLI reported, so a test can tell which layer's command ran.
func ownLine(t *testing.T, path, tag string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"statusLine":{"type":"command","command":"cat >/dev/null; printf '` + tag + `'"}}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOwnCommandFollowsTheLayersTheSessionReads(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	doc := []byte(`{"cwd":` + strconv.Quote(project) + `}`)
	opts := Options{Home: home, ConfigDir: filepath.Join(home, ".claude")}

	if got := OwnCommand(doc, opts); got != "" {
		t.Fatalf("no status line anywhere, got %q", got)
	}
	ownLine(t, filepath.Join(home, ".claude", "settings.json"), "user")
	if got := OwnCommand(doc, opts); !strings.Contains(got, "user") {
		t.Errorf("user layer: %q", got)
	}
	ownLine(t, filepath.Join(project, ".claude", "settings.json"), "project")
	if got := OwnCommand(doc, opts); !strings.Contains(got, "project") {
		t.Errorf("project beats user: %q", got)
	}
	ownLine(t, filepath.Join(project, ".claude", "settings.local.json"), "local")
	if got := OwnCommand(doc, opts); !strings.Contains(got, "local") {
		t.Errorf("local beats project: %q", got)
	}
	// A session that reads only the project's settings never sees the user's or the local file.
	opts.Isolated = true
	if got := OwnCommand(doc, opts); !strings.Contains(got, "project") {
		t.Errorf("isolated: %q, want the project's", got)
	}
	if err := os.Remove(filepath.Join(project, ".claude", "settings.json")); err != nil {
		t.Fatal(err)
	}
	if got := OwnCommand(doc, opts); got != "" {
		t.Errorf("isolated with no project status line: %q, want none (the user's is not read)", got)
	}
	// A broken or non-command layer is passed over, not fatal.
	opts.Isolated = false
	os.Remove(filepath.Join(project, ".claude", "settings.local.json"))
	if err := os.WriteFile(filepath.Join(project, ".claude", "settings.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := OwnCommand(doc, opts); !strings.Contains(got, "user") {
		t.Errorf("a broken project file hid the user's status line: %q", got)
	}
}

func TestRelayRecordsTheFiguresAndThePersonsOwnStatusLineStillRenders(t *testing.T) {
	needsSh(t)
	home := t.TempDir()
	project := t.TempDir()
	own := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(own), 0o755); err != nil {
		t.Fatal(err)
	}
	// The person's command reads the document, as theirs does, and prints a line from it.
	cmd := `"input=$(cat); printf 'mine:%s' \"$(printf '%s' \"$input\" | tr -dc '0-9' | cut -c1-3)\""`
	if err := os.WriteFile(own, []byte(`{"statusLine":{"type":"command","command":`+cmd+`}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "s-1")
	week := `"rate_limits":{"seven_day":{"used_percentage":94,"resets_at":` + itoa(now.Add(time.Hour).Unix()) + `}}`
	o := Options{Dir: dir, Credential: "default", Home: home, ConfigDir: filepath.Join(home, ".claude"), Now: func() time.Time { return now }}
	relayBaseline(t, project, o)
	var out bytes.Buffer
	err := Relay(context.Background(), strings.NewReader(statusDoc(project, 1000, week)), &out, o)
	if err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, "mine:") || len(got) <= len("mine:") {
		t.Errorf("the person's own status line printed %q", got)
	}
	f, err := ReadFile(filepath.Join(dir, FileName))
	if err != nil || len(f.Accounts) != 1 || len(f.Accounts[0].Windows) != 1 ||
		f.Accounts[0].Windows[0].Window != "weekly" || f.Accounts[0].Windows[0].UsedPercent != 94 {
		t.Fatalf("figures = %+v (%v)", f, err)
	}
	// Nothing but the figures was kept: no path, no cwd, no transcript.
	raw, _ := os.ReadFile(filepath.Join(dir, FileName))
	if strings.Contains(string(raw), project) {
		t.Errorf("the figures file holds the document's other fields: %s", raw)
	}
}

func TestRelayWithNoStatusLineOfItsOwnPrintsNothingAndStillRecords(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(t.TempDir(), "s-1")
	cwd := t.TempDir()
	fiveHour := `"rate_limits":{"five_hour":{"used_percentage":1,"resets_at":` + itoa(now.Add(time.Hour).Unix()) + `}}`
	o := Options{Dir: dir, Credential: "c-1", Home: home, ConfigDir: filepath.Join(home, ".claude"), Now: func() time.Time { return now }}
	relayBaseline(t, cwd, o)
	var out bytes.Buffer
	if err := Relay(context.Background(), strings.NewReader(statusDoc(cwd, 1000, fiveHour)), &out, o); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("printed %q with no status line of its own", out.String())
	}
	if f, err := ReadFile(filepath.Join(dir, FileName)); err != nil || f.Credential != "c-1" || len(f.Accounts) != 1 || len(f.Accounts[0].Windows) != 1 {
		t.Errorf("figures = %+v (%v)", f, err)
	}
}

// TestRelayStampsTheAccountAndPrintsNone: the relay reads the engine's account
// metadata and stamps the figures with it, but the email never reaches the
// person's terminal — with no status line of its own the relay prints nothing
// (muster #632).
func TestRelayStampsTheAccountAndPrintsNone(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(t.TempDir(), "s-1")
	acct := filepath.Join(t.TempDir(), "store.json")
	if err := os.WriteFile(acct, []byte(`{"oauthAccount":{"emailAddress":"a@example.com","subscriptionType":"max"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	fiveHour := `"rate_limits":{"five_hour":{"used_percentage":1,"resets_at":` + itoa(now.Add(time.Hour).Unix()) + `}}`
	o := Options{Dir: dir, Credential: "default", AccountPath: acct, Home: home, ConfigDir: filepath.Join(home, ".claude"), Now: func() time.Time { return now }}
	relayBaseline(t, cwd, o)
	var out bytes.Buffer
	if err := Relay(context.Background(), strings.NewReader(statusDoc(cwd, 1000, fiveHour)), &out, o); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("the relay printed %q; the account's email must not reach the terminal", out.String())
	}
	f, err := ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Accounts) != 1 || f.Accounts[0].Account.Email != "a@example.com" || f.Accounts[0].Account.Plan != "max" {
		t.Errorf("account = %+v, want the store's account", f.Accounts)
	}
}

func TestRelayNeverFailsTheLineForItsOwnReasons(t *testing.T) {
	needsSh(t)
	home := t.TempDir()
	// Its directory cannot be created, the person's command fails and hangs: still no error and no output of its own.
	ownLineFail := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(ownLineFail), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ownLineFail, []byte(`{"statusLine":{"type":"command","command":"cat >/dev/null; echo partial; exit 3"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := Relay(context.Background(), strings.NewReader(`{"rate_limits":{"seven_day":{"used_percentage":1,"resets_at":1785800000}}}`), &out, Options{
		Dir: filepath.Join(blocker, "s-1"), Home: home, ConfigDir: filepath.Join(home, ".claude"),
	})
	if err != nil {
		t.Errorf("err = %v, want none", err)
	}
	if out.String() != "partial\n" {
		t.Errorf("out = %q, want only what the person's command printed", out.String())
	}
}

// A document with no counter proves nothing: no figures are saved, and the
// person's own status line still prints (muster #772).
func TestADocumentWithNoCounterSavesNoFiguresAndTheOwnLineStillPrints(t *testing.T) {
	needsSh(t)
	home, project := t.TempDir(), t.TempDir()
	ownLine(t, filepath.Join(home, ".claude", "settings.json"), "mine")
	dir := filepath.Join(t.TempDir(), "s-1")
	o := Options{Dir: dir, Credential: "default", Home: home, ConfigDir: filepath.Join(home, ".claude"), Now: func() time.Time { return now }}
	limits := `"rate_limits":{"seven_day":{"used_percentage":94,"resets_at":` + itoa(now.Add(time.Hour).Unix()) + `}}`
	cwd := `"cwd":` + strconv.Quote(project)
	for name, doc := range map[string]string{
		"no counter":    `{` + cwd + `,"session_id":"c-1",` + limits + `}`,
		"no session_id": `{` + cwd + `,"cost":{"total_api_duration_ms":1000},` + limits + `}`,
	} {
		relayBaseline(t, project, o)
		before, err := os.ReadFile(filepath.Join(dir, FileName))
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := Relay(context.Background(), strings.NewReader(doc), &out, o); err != nil {
			t.Fatal(err)
		}
		if out.String() != "mine" {
			t.Errorf("%s: the person's own status line printed %q", name, out.String())
		}
		after, err := os.ReadFile(filepath.Join(dir, FileName))
		if err != nil || !bytes.Equal(before, after) {
			t.Errorf("%s: the figures file changed: %s -> %s (%v)", name, before, after, err)
		}
	}
}

// statusDoc is a status line document for a conversation at a counter; extra is
// further members of it.
func statusDoc(cwd string, counter int, extra string) string {
	doc := `{"cwd":` + strconv.Quote(cwd) + `,"session_id":"c-1","cost":{"total_api_duration_ms":` + strconv.Itoa(counter) + `}`
	if extra != "" {
		doc += `,` + extra
	}
	return doc + `}`
}

// relayBaseline is the CLI's first redraw: counter 0, no windows.
func relayBaseline(t *testing.T, cwd string, o Options) {
	t.Helper()
	if err := Relay(context.Background(), strings.NewReader(statusDoc(cwd, 0, "")), io.Discard, o); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
