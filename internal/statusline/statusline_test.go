package statusline

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

var now = time.Unix(1785760000, 0)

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
	dir := filepath.Join(t.TempDir(), "s-1")
	soon, later := now.Add(time.Hour), now.Add(48*time.Hour)
	if err := Write(dir, "default", Account{}, []Window{{"weekly", 10, later}}, now); err != nil {
		t.Fatal(err)
	}
	// A redraw that carries only 5h keeps the weekly reading; one with nothing changes nothing.
	if err := Write(dir, "default", Account{}, []Window{{"5h", 20, soon}}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, "default", Account{}, nil, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Accounts) != 1 || f.Credential != "default" || !f.Accounts[0].FetchedAt.Equal(now.Add(time.Minute)) {
		t.Errorf("figures = %+v", f)
	}
	if ws := f.Accounts[0].Windows; len(ws) != 2 {
		t.Errorf("windows = %+v, want both merged into one reading", ws)
	}
	if info, _ := os.Stat(filepath.Join(dir, FileName)); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want owner-only", info.Mode())
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v, want owner-only", info.Mode())
	}
	// A window past its reset is dropped by the next write rather than carried.
	if err := Write(dir, "default", Account{}, []Window{{"weekly", 11, later}}, soon.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f, _ = ReadFile(filepath.Join(dir, FileName))
	if len(f.Accounts) != 1 || len(f.Accounts[0].Windows) != 1 || f.Accounts[0].Windows[0].Window != "weekly" {
		t.Errorf("figures = %+v, want the 5h window dropped after its reset", f)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("the directory holds %v, want only the figures file", entries)
	}
}

// TestWriteKeepsOneReadingPerAccount: a redraw stamped with a different account
// than the file's is a login switch, and the two accounts keep separate readings
// rather than one erasing the other (muster #632).
func TestWriteKeepsOneReadingPerAccount(t *testing.T) {
	later := now.Add(48 * time.Hour)
	a := Account{Email: "a@example.com", Plan: "max"}
	b := Account{Email: "b@example.com", Plan: "pro"}

	dir := filepath.Join(t.TempDir(), "s-1")
	if err := Write(dir, "default", a, []Window{{"weekly", 10, later}}, now); err != nil {
		t.Fatal(err)
	}
	// The same account merges: a redraw with only 5h keeps the weekly reading.
	if err := Write(dir, "default", a, []Window{{"5h", 20, later}}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f, _ := ReadFile(filepath.Join(dir, FileName))
	if len(f.Accounts) != 1 || len(f.Accounts[0].Windows) != 2 {
		t.Fatalf("same account merged to %+v, want one reading with both windows", f.Accounts)
	}
	// A different account is a second reading: the first account's windows stay
	// with it, and the new account gets its own.
	if err := Write(dir, "default", b, []Window{{"5h", 40, later}}, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	f, _ = ReadFile(filepath.Join(dir, FileName))
	if len(f.Accounts) != 2 {
		t.Fatalf("accounts = %+v, want one reading per account", f.Accounts)
	}
	if f.Accounts[0].Account.Email != "a@example.com" || len(f.Accounts[0].Windows) != 2 {
		t.Errorf("account a = %+v, want its two windows kept", f.Accounts[0])
	}
	if f.Accounts[1].Account.Email != "b@example.com" || f.Accounts[1].Account.Plan != "pro" {
		t.Errorf("account b = %+v", f.Accounts[1])
	}
	if ws := f.Accounts[1].Windows; len(ws) != 1 || ws[0].Window != "5h" || ws[0].UsedPercent != 40 {
		t.Errorf("account b windows = %+v, want its own 5h", ws)
	}
	// Each reading keeps its own fetchedAt.
	if !f.Accounts[0].FetchedAt.Equal(now.Add(time.Minute)) || !f.Accounts[1].FetchedAt.Equal(now.Add(2*time.Minute)) {
		t.Errorf("fetchedAt = %v, %v, want each account's own", f.Accounts[0].FetchedAt, f.Accounts[1].FetchedAt)
	}

	// A window identical to one another account holds is an echo, not a reading:
	// a redraw under b that carries a's exact window is not recorded for b.
	dir2 := filepath.Join(t.TempDir(), "s-2")
	if err := Write(dir2, "default", a, []Window{{"weekly", 10, later}}, now); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir2, "default", b, []Window{{"weekly", 10, later}}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f2, _ := ReadFile(filepath.Join(dir2, FileName))
	if len(f2.Accounts) != 1 || f2.Accounts[0].Account.Email != "a@example.com" {
		t.Errorf("an echoed window was recorded for the new account: %+v", f2.Accounts)
	}
	// A genuinely new window under b is recorded, with the echo left out.
	if err := Write(dir2, "default", b, []Window{{"weekly", 10, later}, {"5h", 40, later}}, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	f2, _ = ReadFile(filepath.Join(dir2, FileName))
	if len(f2.Accounts) != 2 || f2.Accounts[1].Account.Email != "b@example.com" ||
		len(f2.Accounts[1].Windows) != 1 || f2.Accounts[1].Windows[0].Window != "5h" {
		t.Errorf("accounts = %+v, want b's own new window only", f2.Accounts)
	}

	// Two unnamed redraws are one account, as a build whose metadata could not be
	// read still keeps one reading.
	dir3 := filepath.Join(t.TempDir(), "s-3")
	if err := Write(dir3, "default", Account{}, []Window{{"weekly", 10, later}}, now); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir3, "default", Account{}, []Window{{"5h", 20, later}}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if f, _ := ReadFile(filepath.Join(dir3, FileName)); len(f.Accounts) != 1 || len(f.Accounts[0].Windows) != 2 {
		t.Errorf("an unnamed account did not merge into one reading: %+v", f.Accounts)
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
	if err := Write(dir, "default", a, []Window{{"5h", 20, now.Add(time.Hour)}}, now); err != nil {
		t.Fatal(err)
	}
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
	old := AccountReading{FetchedAt: now.Add(-time.Hour), Windows: []Window{{"5h", 1, soon}, {"weekly", 2, later}, {"gone", 3, now.Add(-time.Second)}}}
	newer := AccountReading{FetchedAt: now, Windows: []Window{{"5h", 9, soon}}}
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
	doc := `{"cwd":` + strconv.Quote(project) + `,"rate_limits":{"seven_day":{"used_percentage":94,"resets_at":` + itoa(now.Add(time.Hour).Unix()) + `}}}`
	var out bytes.Buffer
	err := Relay(context.Background(), strings.NewReader(doc), &out, Options{
		Dir: dir, Credential: "default", Home: home, ConfigDir: filepath.Join(home, ".claude"), Now: func() time.Time { return now },
	})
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
	doc := `{"cwd":` + strconv.Quote(t.TempDir()) + `,"rate_limits":{"five_hour":{"used_percentage":1,"resets_at":` + itoa(now.Add(time.Hour).Unix()) + `}}}`
	var out bytes.Buffer
	if err := Relay(context.Background(), strings.NewReader(doc), &out, Options{
		Dir: dir, Credential: "c-1", Home: home, ConfigDir: filepath.Join(home, ".claude"), Now: func() time.Time { return now },
	}); err != nil {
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
	doc := `{"cwd":` + strconv.Quote(t.TempDir()) + `,"rate_limits":{"five_hour":{"used_percentage":1,"resets_at":` + itoa(now.Add(time.Hour).Unix()) + `}}}`
	var out bytes.Buffer
	if err := Relay(context.Background(), strings.NewReader(doc), &out, Options{
		Dir: dir, Credential: "default", AccountPath: acct, Home: home, ConfigDir: filepath.Join(home, ".claude"), Now: func() time.Time { return now },
	}); err != nil {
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

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
