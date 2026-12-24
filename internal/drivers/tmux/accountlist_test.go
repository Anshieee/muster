package tmux

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #792: the account list and the default. The multiplexer is a fake; the
// folders, state files and state store are real.

const primaryAddress = "primary@example.com"

// accountListEnv is a driver with the machine's own sign-in and the two account
// folders "other" (signed in) and "work" (made, nobody signed in).
func accountListEnv(t *testing.T) (e *sandboxEnv, work, other string) {
	t.Helper()
	e, work = newAccountEnv(t)
	other = filepath.Join(filepath.Dir(work), "other")
	mkdirs(t, work, other)
	state := filepath.Join(e.home, ".claude.json")
	e.d.credentialPath = state
	e.d.signInInFile = false
	signIn(t, state, primaryAddress, "max")
	signIn(t, filepath.Join(other, ".claude.json"), "other@example.com", "pro")
	e.f.sessions = nil
	return e, work, other
}

func signIn(t *testing.T, stateFile, address, plan string) {
	t.Helper()
	body := `{"oauthAccount":{"emailAddress":"` + address + `","subscriptionType":"` + plan + `"}}`
	if err := os.WriteFile(stateFile, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func listAccounts(t *testing.T, e *sandboxEnv) map[string]fleet.RuntimeAccount {
	t.Helper()
	list, err := e.d.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]fleet.RuntimeAccount{}
	defaults := 0
	for _, a := range list {
		out[a.ID] = a
		if a.Default {
			defaults++
		}
	}
	if defaults != 1 || len(out) != len(list) || list[0].ID != primaryAccountID {
		t.Fatalf("want one default, unique ids and the machine's own sign-in first: %+v", list)
	}
	return out
}

// startOn creates a session through the driver and puts it in the fake listing
// with the session options Create set on it.
func startOn(t *testing.T, e *sandboxEnv, name string, env map[string]string) {
	t.Helper()
	before := len(e.f.calls)
	if _, err := e.d.Create(context.Background(), testCaller, "key-"+name, fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: name, Env: env,
	}); err != nil {
		t.Fatal(err)
	}
	s := fakeSession{name: name, paneID: "%" + name, cwd: e.cwd, pid: 4000, created: 1785760000}
	for _, c := range e.f.calls[before:] {
		if len(c) != 5 || c[0] != "set-option" {
			continue
		}
		switch c[3] {
		case managedSessionOption:
			s.managed = c[4] == "1"
		case credentialOption:
			s.credential = c[4]
		case accountOption:
			s.account = c[4]
		}
	}
	e.f.sessions = append(e.f.sessions, s)
}

func wantCounts(t *testing.T, got map[string]fleet.RuntimeAccount, want map[string]int) {
	t.Helper()
	for id, n := range want {
		if a := got[id]; a.Sessions == nil || *a.Sessions != n {
			t.Errorf("%s: sessions = %v, want %d", id, a.Sessions, n)
		}
	}
}

func TestAccountsListsEveryAccountWithItsStateAndSessions(t *testing.T) {
	e, work, other := accountListEnv(t)
	startOn(t, e, "on-primary", nil)
	startOn(t, e, "on-work-1", map[string]string{configDirVar: work})
	startOn(t, e, "on-work-2", map[string]string{configDirVar: work + "/"})
	startOn(t, e, "on-other", map[string]string{configDirVar: other})
	// A token and a folder: the session runs in the folder, so it counts there.
	startOn(t, e, "token-on-other", map[string]string{configDirVar: other, "CLAUDE_CODE_OAUTH_TOKEN": "t"})
	// A token alone is bound to the token.
	startOn(t, e, "token-only", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "t"})
	e.f.sessions = append(e.f.sessions,
		// Started before the account option existed: found by its credential.
		fakeSession{name: "older", paneID: "%older", managed: true,
			credential: credentialIdentity(map[string]string{configDirVar: other})},
		// Not this service's, and a pane whose process has exited.
		fakeSession{name: "foreign", paneID: "%foreign"},
		fakeSession{name: "gone", paneID: "%gone", managed: true, dead: true, account: "work"})

	got := listAccounts(t, e)
	if len(got) != 3 {
		t.Fatalf("accounts = %+v, want the machine's own and two folders", got)
	}
	wantCounts(t, got, map[string]int{primaryAccountID: 1, "work": 2, "other": 3})
	p, o, w := got[primaryAccountID], got["other"], got["work"]
	if !p.Default || p.State != fleet.AccountOK || p.Account == nil || p.Account.Email != primaryAddress {
		t.Errorf("primary = %+v", p)
	}
	if o.State != fleet.AccountOK || o.Account == nil || o.Account.Email != "other@example.com" ||
		o.Account.Plan == nil || *o.Account.Plan != "pro" || o.Provider != statusLineProvider || o.Reason != "" {
		t.Errorf("other = %+v", o)
	}
	if w.State != fleet.AccountSignInRequired || w.Account != nil || w.Reason == "" {
		t.Errorf("a folder nobody signed in to = %+v", w)
	}
}

func TestSetDefaultAccountChangesTheListAndTouchesNoSession(t *testing.T) {
	e, work, other := accountListEnv(t)
	startOn(t, e, "on-work", map[string]string{configDirVar: work})
	var logged bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(old) })

	before := len(e.f.calls)
	digest, err := e.d.SetDefaultAccount(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	if digest != credentialIdentity(map[string]string{configDirVar: other}) {
		t.Errorf("digest = %q", digest)
	}
	if n := len(e.f.calls); n != before {
		t.Errorf("setting the default called the multiplexer: %v", e.f.calls[before:])
	}
	got := listAccounts(t, e)
	if !got["other"].Default || got[primaryAccountID].Default {
		t.Errorf("default = %+v", got)
	}
	wantCounts(t, got, map[string]int{"work": 1, "other": 0})
	if strings.Contains(logged.String(), "@example.com") {
		t.Errorf("an address reached the log: %s", logged.String())
	}

	// The record outlives the driver, and an account that has gone is no default.
	restarted := New("testbox", WithState(e.d.store))
	held := []heldAccount{{id: primaryAccountID}, {id: "other"}}
	if id, err := restarted.defaultAccount(held); err != nil || id != "other" {
		t.Errorf("after a restart the default is %q, %v", id, err)
	}
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	if got := listAccounts(t, e); !got[primaryAccountID].Default {
		t.Errorf("with the default folder gone = %+v", got)
	}

	for _, id := range []string{"nobody", "", "../work", "other"} {
		var fe *fleet.Error
		if _, err := e.d.SetDefaultAccount(context.Background(), id); !errors.As(err, &fe) || fe.Kind != fleet.ErrorNotFound {
			t.Errorf("SetDefaultAccount(%q) = %v, want not_found", id, err)
		}
	}
}

func TestAccountStateFollowsTheSignInAndTheQuotaBlock(t *testing.T) {
	e, work, other := accountListEnv(t)
	signIn(t, filepath.Join(work, ".claude.json"), "work@example.com", "pro")
	reset := fleet.Timestamp(e.now.Add(3 * 3600e9))
	block := func(folder string, q fleet.QuotaBlock) {
		cred := credentialIdentity(map[string]string{configDirVar: folder})
		e.d.mu.Lock()
		defer e.d.mu.Unlock()
		e.d.accountLocked(cred).block = &q
	}
	block(other, fleet.QuotaBlock{Since: e.now, ResetsAt: &reset})
	block(work, fleet.QuotaBlock{Since: e.now, Cause: fleet.QuotaCauseCredentialRefused})

	got := listAccounts(t, e)
	if a := got["other"]; a.State != fleet.AccountLimited || a.ResetsAt == nil || !a.ResetsAt.Equal(reset) {
		t.Errorf("limited account = %+v", a)
	}
	if a := got["work"]; a.State != fleet.AccountSignInRequired || a.ResetsAt != nil {
		t.Errorf("refused account = %+v", a)
	}
	if a := got[primaryAccountID]; a.State != fleet.AccountOK {
		t.Errorf("another account's block marked the machine's own: %+v", a)
	}

	// Where the sign-in is a file, its absence is a sign-out.
	e.d.signInInFile = true
	e.d.mu.Lock()
	e.d.quotas = nil
	e.d.mu.Unlock()
	got = listAccounts(t, e)
	if a := got["other"]; a.State != fleet.AccountSignInRequired || a.Account == nil {
		t.Errorf("no sign-in file = %+v, want sign-in-required with the address", a)
	}
	if err := os.WriteFile(filepath.Join(other, ".credentials.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := listAccounts(t, e)["other"]; a.State != fleet.AccountOK {
		t.Errorf("with its sign-in file = %+v", a)
	}

	// A state file that cannot be read says so, rather than signed out; a linked
	// one is not followed.
	if err := os.WriteFile(filepath.Join(other, ".claude.json"), []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := listAccounts(t, e)["other"]; a.State != fleet.AccountUnknown || a.Reason == "" {
		t.Errorf("damaged state file = %+v", a)
	}
	linked := filepath.Join(work, ".claude.json")
	if err := os.Remove(linked); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.home, ".claude.json"), linked); err != nil {
		t.Fatal(err)
	}
	if a := listAccounts(t, e)["work"]; a.State != fleet.AccountUnknown || a.Account != nil {
		t.Errorf("linked state file = %+v", a)
	}
}

func TestAccountsIsNotAnEmptyListWhenTheSessionsCannotBeListed(t *testing.T) {
	e, _, _ := accountListEnv(t)
	// The fake's failure message is not the multiplexer's "no server" one, which
	// would be a complete answer: no sessions.
	e.f.failList = true
	list, err := e.d.Accounts(context.Background())
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || list != nil {
		t.Fatalf("Accounts = %v, %v; want unreachable", list, err)
	}
}
