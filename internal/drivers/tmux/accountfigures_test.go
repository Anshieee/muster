package tmux

import (
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/statusline"
)

// muster #793: plan figures and usage limits are filed under the account the
// session runs on. The multiplexer is a fake; the folders, state files, state
// store and relay directories are real.

const otherAddress = "other@example.com"

// accountFiguresEnv is accountListEnv with every create relaying its status line,
// with one session on the machine's own sign-in and one on the folder "other".
func accountFiguresEnv(t *testing.T) (e *sandboxEnv, work, other string) {
	t.Helper()
	e, work, other = accountListEnv(t)
	e.d.statusLine = statusLineConfig{exe: testRelayExe, defaultOn: true}
	startOn(t, e, "on-primary", nil)
	startOn(t, e, "on-other", map[string]string{configDirVar: other})
	return e, work, other
}

// restarted is a second driver over the same state directory, folders and
// sessions, as the service is after a restart.
func restarted(t *testing.T, e *sandboxEnv, work string) *Driver {
	t.Helper()
	d := New("testbox", withExec(e.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now }),
		WithState(e.d.store), WithRecordRoot(filepath.Join(e.cfg, agentProjectsDir)),
		WithAccountFolders(AccountFolderOptions{Root: filepath.Dir(work)}),
		WithStatusLineRelay(testRelayExe, true), WithCredentialPath(e.d.credentialPath))
	d.signInInFile = e.d.signInInFile
	return d
}

// relayFlags is what the command line the create gave this session's status line
// tells the relay, read back the way a shell reads it.
func relayFlags(t *testing.T, e *sandboxEnv, session string) map[string]string {
	t.Helper()
	root, why := e.d.statusLineRoot()
	if why != "" {
		t.Fatal(why)
	}
	raw := readRelaySettings(t, filepath.Join(statusLineDirFor(root, session), "settings.json"))["statusLine"]
	var line struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(raw, &line); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", "-c", `printf '%s\n' `+line.Command).Output()
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Split(strings.TrimSpace(string(out)), "\n")
	flags := map[string]string{}
	for i := 2; i+1 < len(words); i += 2 {
		flags[words[i]] = words[i+1]
	}
	return flags
}

// relayReports runs the session's own relay twice, a redraw before an answer
// and the redraw that carries it, with a weekly window used to used percent.
func relayReports(t *testing.T, e *sandboxEnv, session string, used float64, resets time.Time) {
	t.Helper()
	flags := relayFlags(t, e, session)
	project := t.TempDir()
	for _, counter := range []float64{100, 200} {
		doc, err := json.Marshal(map[string]any{
			"cwd": project, "session_id": session,
			"cost": map[string]any{"total_api_duration_ms": counter},
			"rate_limits": map[string]any{"seven_day": map[string]any{
				"used_percentage": used, "resets_at": resets.Unix()}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := statusline.Relay(context.Background(), strings.NewReader(string(doc)), io.Discard, statusline.Options{
			Dir: flags["--dir"], Credential: flags["--credential"], AccountPath: flags["--account"],
			Isolated: true, Now: func() time.Time { return e.now },
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// weeklyOf is a row's weekly window, or why there is none.
func weeklyOf(limits *fleet.PlanLimits) (float64, int64, string) {
	if limits == nil {
		return 0, 0, "no planLimits at all"
	}
	if !limits.Available {
		return 0, 0, limits.Reason
	}
	for _, w := range limits.Windows {
		if w.Window == "weekly" {
			return w.UsedPercent, w.ResetsAt.Unix(), ""
		}
	}
	return 0, 0, "no weekly window"
}

func wantWeekly(t *testing.T, what string, limits *fleet.PlanLimits, used float64, resets time.Time) {
	t.Helper()
	if u, r, why := weeklyOf(limits); why != "" || u != used || r != resets.Unix() {
		t.Errorf("%s: weekly = %v@%v (%q), want %v@%v", what, u, r, why, used, resets.Unix())
	}
}

func wantNoFigures(t *testing.T, what string, limits *fleet.PlanLimits) {
	t.Helper()
	if limits == nil || limits.Available || limits.Reason == "" || len(limits.Windows) != 0 {
		t.Errorf("%s: planLimits = %+v, want none, with a reason", what, limits)
	}
}

func credentialsByAddress(t *testing.T, d *Driver) map[string]fleet.RuntimeCredential {
	t.Helper()
	out := map[string]fleet.RuntimeCredential{}
	for _, r := range d.Credentials() {
		if _, twice := out[accountEmail(r)]; twice {
			t.Errorf("two rows name one address: %+v", d.Credentials())
		}
		out[accountEmail(r)] = r
	}
	return out
}

// The #719 measurement: two accounts report different figures, and each is
// listed under its own.
func TestTwoAccountsFiguresAreEachListedUnderTheirOwn(t *testing.T) {
	e, work, _ := accountFiguresEnv(t)
	mine, theirs := e.now.Add(48*time.Hour), e.now.Add(72*time.Hour)
	relayReports(t, e, "on-primary", 96, mine)
	relayReports(t, e, "on-other", 54, theirs)

	check := func(t *testing.T, d *Driver) {
		t.Helper()
		list, err := d.Accounts(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		accounts := map[string]fleet.RuntimeAccount{}
		for _, a := range list {
			accounts[a.ID] = a
		}
		wantWeekly(t, "the machine's own account", accounts[primaryAccountID].PlanLimits, 96, mine)
		wantWeekly(t, "the folder's account", accounts["other"].PlanLimits, 54, theirs)
		wantNoFigures(t, "a folder nobody has used", accounts["work"].PlanLimits)

		rows := credentialsByAddress(t, d)
		if len(rows) != 2 {
			t.Fatalf("credentials = %+v, want one row per account", rows)
		}
		wantWeekly(t, "the machine's own row", rows[primaryAddress].PlanLimits, 96, mine)
		wantWeekly(t, "the folder's row", rows[otherAddress].PlanLimits, 54, theirs)
		if a := rows[otherAddress].Account; a.Plan == nil || *a.Plan != "pro" {
			t.Errorf("the folder's row names plan %v, want the folder's own", a.Plan)
		}
	}
	t.Run("running", func(t *testing.T) { check(t, e.d) })
	t.Run("after a restart", func(t *testing.T) { check(t, restarted(t, e, work)) })
}

// A figure is filed under an account only when it was reported on it: not one
// from a token a session in the folder was handed, and not one stamped with an
// address the folder does not hold.
func TestAFoldersFiguresAreOnlyWhatWasReportedOnItsOwnSignIn(t *testing.T) {
	e, _, other := accountFiguresEnv(t)
	mine, theirs := e.now.Add(48*time.Hour), e.now.Add(72*time.Hour)
	folder := credentialIdentity(map[string]string{configDirVar: other})
	window := func(used float64, resets time.Time) statusline.Window {
		return statusline.Window{Window: "weekly", UsedPercent: used, ResetsAt: resets}
	}
	read := func() (primary, far fleet.RuntimeAccount) {
		got := listAccounts(t, e)
		return got[primaryAccountID], got["other"]
	}
	relayReports(t, e, "on-primary", 96, mine)

	// A token handed to a session in the folder is another account's.
	token := credentialIdentity(map[string]string{configDirVar: other, "CLAUDE_CODE_OAUTH_TOKEN": "t"})
	recordFiguresAs(t, e.d, "token-on-other", token, statusline.Account{Email: otherAddress}, e.now, window(11, theirs))
	// A session whose relay was told the machine's own state file, as before
	// this change, stamped the folder's figures with the wrong address.
	recordFiguresAs(t, e.d, "stale", folder, statusline.Account{Email: primaryAddress}, e.now, window(22, theirs))

	p, o := read()
	wantWeekly(t, "the machine's own account", p.PlanLimits, 96, mine)
	wantNoFigures(t, "the folder's account", o.PlanLimits)
	rows := credentialsByAddress(t, e.d)
	wantWeekly(t, "the machine's own row", rows[primaryAddress].PlanLimits, 96, mine)
	if _, ok := rows[otherAddress]; ok || len(rows) != 1 {
		t.Errorf("credentials = %+v, want the machine's own row alone", rows)
	}

	// A reading the relay could not stamp is the folder's sign-in's, never the
	// machine's.
	recordFigures(t, e.d, "unstamped", folder, e.now, window(33, theirs))
	p, o = read()
	wantWeekly(t, "the machine's own account", p.PlanLimits, 96, mine)
	wantWeekly(t, "the folder's account", o.PlanLimits, 33, theirs)
	wantWeekly(t, "the folder's row", credentialsByAddress(t, e.d)[otherAddress].PlanLimits, 33, theirs)
}

// accountsAndSessions reads the sessions, then the account list, from d.
func accountsAndSessions(t *testing.T, d *Driver) (map[string]fleet.RuntimeAccount, fleet.Collection[fleet.Session]) {
	t.Helper()
	col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	list, err := d.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]fleet.RuntimeAccount{}
	for _, a := range list {
		out[a.ID] = a
	}
	return out, col
}

// A usage limit refused on one account marks that account and its sessions and
// no other, survives a restart, and lifts for that account alone.
func TestABlockBelongsToTheAccountWhoseSessionWasRefused(t *testing.T) {
	for name, refused := range map[string]string{"the machine's own": "on-primary", "a folder's": "on-other"} {
		t.Run(name, func(t *testing.T) {
			e, work, _ := accountFiguresEnv(t)
			served, blocked, free := "on-other", primaryAccountID, "other"
			if refused == "on-other" {
				served, blocked, free = "on-primary", "other", primaryAccountID
			}
			records := filepath.Join(e.cfg, agentProjectsDir)
			start := time.Unix(1785760000, 0)
			for i := range e.f.sessions {
				// Each session its own directory, so its record is found.
				s := &e.f.sessions[i]
				s.cwd = "/work/" + s.name
				entry := cleanTurnEntry("conv-"+s.name, start.Add(5*time.Minute))
				e.f.captures[s.paneID] = idleFixtureFor(s.name)
				if s.name == refused {
					entry = rateLimitEntry("conv-"+s.name, start.Add(10*time.Minute), "9:50pm (Asia/Saigon)")
					e.f.captures[s.paneID] = refusalScreen
				}
				writeConversationWithAPIError(t, records, s.cwd, "conv-"+s.name, s.name, start, entry)
			}
			e.mu.Lock()
			e.now = start.Add(time.Hour)
			e.mu.Unlock()

			check := func(d *Driver) {
				t.Helper()
				accounts, col := accountsAndSessions(t, d)
				if a := accounts[blocked]; a.State != fleet.AccountLimited {
					t.Errorf("the refused account reads %s (%s)", a.State, a.Reason)
				}
				if a := accounts[free]; a.State != fleet.AccountOK {
					t.Errorf("the other account reads %s (%s)", a.State, a.Reason)
				}
				if s := sessionOf(t, col, refused); s.State.Status != fleet.StatusQuotaBlocked || s.State.Quota == nil {
					t.Errorf("the refused session reads %s %+v", s.State.Status, s.State.Quota)
				}
				if s := sessionOf(t, col, served); s.State.Status == fleet.StatusQuotaBlocked || s.State.Quota != nil {
					t.Errorf("the other session reads %s %+v", s.State.Status, s.State.Quota)
				}
			}
			check(e.d)
			after := restarted(t, e, work)
			// Before any session is read again, so it is the saved block and
			// not one worked out from the records afresh.
			list, err := after.Accounts(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range list {
				want := fleet.AccountOK
				switch a.ID {
				case blocked:
					want = fleet.AccountLimited
				case "work":
					want = fleet.AccountSignInRequired
				}
				if a.State != want {
					t.Errorf("after a restart %s reads %s (%s), want %s", a.ID, a.State, a.Reason, want)
				}
			}
			check(after)

			// A turn served on the other account lifts nothing.
			appendRecordLine(t, records, "/work/"+served, "conv-"+served,
				cleanTurnEntry("conv-"+served, start.Add(20*time.Minute)))
			check(after)
			// One served on the refused account lifts its own block.
			appendRecordLine(t, records, "/work/"+refused, "conv-"+refused,
				cleanTurnEntry("conv-"+refused, start.Add(30*time.Minute)))
			accounts, col := accountsAndSessions(t, after)
			if a := accounts[blocked]; a.State != fleet.AccountOK {
				t.Errorf("after its own served turn the account reads %s (%s)", a.State, a.Reason)
			}
			if got := quotaCredentials(col); len(got) != 0 {
				t.Errorf("blocks still listed: %v", got)
			}
		})
	}
}
