package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/statusline"
)

// muster #577: the per-machine opt-in and the status line relay subcommand.

func TestStatusLinePlanLimitsIsOffUnlessTheFileSaysTrue(t *testing.T) {
	for body, want := range map[string]bool{
		`{"principals": [{"name": "op", "token": "tok"}], "statusLinePlanLimits": true}`:  true,
		`{"principals": [{"name": "op", "token": "tok"}], "statusLinePlanLimits": false}`: false,
		`{"principals": [{"name": "op", "token": "tok"}]}`:                                false,
	} {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.statusLinePlanLimitsOn(); got != want {
			t.Errorf("%s: on = %v, want %v", body, got, want)
		}
	}
	var none *fileConfig
	if none.statusLinePlanLimitsOn() {
		t.Error("a machine with no config file opted in")
	}
}

func TestRestartOnlyNamesTheStatusLineOptIn(t *testing.T) {
	on := true
	names := restartOnly(&fileConfig{}, &fileConfig{StatusLinePlanLimits: &on})
	if len(names) != 1 || names[0] != "statusLinePlanLimits" {
		t.Errorf("restartOnly = %v, want statusLinePlanLimits", names)
	}
	off := false
	if names := restartOnly(&fileConfig{}, &fileConfig{StatusLinePlanLimits: &off}); len(names) != 0 {
		t.Errorf("an explicit false is the same as absent, restartOnly = %v", names)
	}
}

func TestRelaySubcommandRecordsFiguresAndAlwaysExitsZero(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s-1")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	acct := filepath.Join(home, "store.json")
	if err := os.WriteFile(acct, []byte(`{"oauthAccount":{"emailAddress":"a@example.com","subscriptionType":"max"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd := strconv.Quote(t.TempDir())
	// The CLI's first redraw has no answer behind it; the figures are saved from the
	// one after an answer, when the API time counter has grown (muster #772).
	first := `{"cwd":` + cwd + `,"session_id":"c-1","cost":{"total_api_duration_ms":0}}`
	doc := `{"cwd":` + cwd + `,"session_id":"c-1","cost":{"total_api_duration_ms":1035},` +
		`"rate_limits":{"seven_day":{"used_percentage":94,"resets_at":4102444800}}}`
	var out bytes.Buffer
	for _, d := range []string{first, doc} {
		if code := runStatusLineRelay([]string{"--dir", dir, "--credential", "default", "--account", acct, "--isolated"}, strings.NewReader(d), &out); code != 0 {
			t.Fatalf("exit %d", code)
		}
	}
	f, err := statusline.ReadFile(filepath.Join(dir, statusline.FileName))
	if err != nil || len(f.Accounts) != 1 || len(f.Accounts[0].Windows) != 1 ||
		f.Accounts[0].Windows[0].Window != "weekly" || f.Credential != "default" {
		t.Fatalf("figures = %+v (%v)", f, err)
	}
	if a := f.Accounts[0].Account; a.Email != "a@example.com" || a.Plan != "max" {
		t.Errorf("account = %+v, want the --account store's account", a)
	}
	// A command line it does not understand still exits 0 and records nothing.
	if code := runStatusLineRelay([]string{"--nope"}, strings.NewReader(doc), &out); code != 0 {
		t.Errorf("exit %d on a bad flag, want 0", code)
	}
}
