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
	if len(f.Windows) != 2 || f.Credential != "default" || !f.FetchedAt.Equal(now.Add(time.Minute)) {
		t.Errorf("figures = %+v", f)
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
	if len(f.Windows) != 1 || f.Windows[0].Window != "weekly" {
		t.Errorf("figures = %+v, want the 5h window dropped after its reset", f)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("the directory holds %v, want only the figures file", entries)
	}
}

// TestWriteDropsTheOldAccountOnALoginSwitch: a redraw stamped with a different
// account than the file's is a login switch, so the old account's windows are
// dropped rather than merged into the new account's reading (muster #632). An
// account either side cannot name is not a switch.
func TestWriteDropsTheOldAccountOnALoginSwitch(t *testing.T) {
	later := now.Add(48 * time.Hour)
	a := Account{Email: "a@example.com", Plan: "max"}
	b := Account{Email: "b@example.com", Plan: "pro"}

	dir := filepath.Join(t.TempDir(), "s-1")
	if err := Write(dir, "default", a, []Window{{"weekly", 10, later}}, now); err != nil {
		t.Fatal(err)
	}
	if f, _ := ReadFile(filepath.Join(dir, FileName)); f.Account == nil || f.Account.Email != "a@example.com" || f.Account.Plan != "max" {
		t.Fatalf("account = %+v, want the stamped account", f.Account)
	}
	// The same account merges: a redraw with only 5h keeps the weekly reading.
	if err := Write(dir, "default", a, []Window{{"5h", 20, later}}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if f, _ := ReadFile(filepath.Join(dir, FileName)); len(f.Windows) != 2 {
		t.Errorf("same account merged to %+v, want both windows", f.Windows)
	}
	// A different account drops the old windows: they belong to the account gone.
	if err := Write(dir, "default", b, []Window{{"5h", 20, later}}, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	f, _ := ReadFile(filepath.Join(dir, FileName))
	if len(f.Windows) != 1 || f.Windows[0].Window != "5h" {
		t.Errorf("windows = %+v, want only the new account's", f.Windows)
	}
	if f.Account == nil || f.Account.Email != "b@example.com" {
		t.Errorf("account = %+v, want the new account", f.Account)
	}

	// An unnamed account on either side is not a switch: the reading is kept.
	dir2 := filepath.Join(t.TempDir(), "s-2")
	if err := Write(dir2, "default", a, []Window{{"weekly", 10, later}}, now); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir2, "default", Account{}, []Window{{"5h", 20, later}}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if f, _ := ReadFile(filepath.Join(dir2, FileName)); len(f.Windows) != 2 {
		t.Errorf("an unnamed account dropped windows: %+v", f.Windows)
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

func TestPlanName(t *testing.T) {
	for _, tc := range []struct{ sub, org, want string }{
		{"max", "", "max"},
		{"", "claude_pro", "pro"},
		{"", "claude_max", "max"},
		{"", "enterprise", "enterprise"},
		{"", "", ""},
		{"  pro  ", "claude_max", "pro"},
	} {
		if got := planName(tc.sub, tc.org); got != tc.want {
			t.Errorf("planName(%q, %q) = %q, want %q", tc.sub, tc.org, got, tc.want)
		}
	}
}

func TestMerge(t *testing.T) {
	soon, later := now.Add(time.Hour), now.Add(48*time.Hour)
	old := Figures{FetchedAt: now.Add(-time.Hour), Windows: []Window{{"5h", 1, soon}, {"weekly", 2, later}, {"gone", 3, now.Add(-time.Second)}}}
	newer := Figures{FetchedAt: now, Windows: []Window{{"5h", 9, soon}}}
	got, at, ok := Merge([]Figures{old, newer}, now)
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
	if err != nil || len(f.Windows) != 1 || f.Windows[0].Window != "weekly" || f.Windows[0].UsedPercent != 94 {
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
	if f, err := ReadFile(filepath.Join(dir, FileName)); err != nil || f.Credential != "c-1" || len(f.Windows) != 1 {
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
	if f.Account == nil || f.Account.Email != "a@example.com" || f.Account.Plan != "max" {
		t.Errorf("account = %+v, want the store's account", f.Account)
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
