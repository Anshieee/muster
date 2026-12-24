package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// muster #792: the accounts routes.

const accountAddress = "person@example.com"

type accountDriver struct {
	stub.Driver
	mu  sync.Mutex
	def string
	err error
}

func (d *accountDriver) Accounts(context.Context) ([]fleet.RuntimeAccount, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	two := 2
	return []fleet.RuntimeAccount{{ID: "a1", Provider: "p", State: fleet.AccountOK, Default: d.def != "a2", Sessions: &two,
		Account: &fleet.RuntimeCredentialAccount{Email: accountAddress}},
		{ID: "a2", Provider: "p", State: fleet.AccountSignInRequired, Default: d.def == "a2"}}, nil
}

func (d *accountDriver) SetDefaultAccount(_ context.Context, id string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if id != "a1" && id != "a2" {
		return "", &fleet.Error{Kind: fleet.ErrorNotFound, Message: "no such account"}
	}
	d.def = id
	return "c-0123456789ab", nil
}

// signInDriver has one sign-in and says so only through the credentials view.
type signInDriver struct {
	stub.Driver
	rows   []fleet.RuntimeCredential
	grants []fleet.RuntimeGrant
}

func (d *signInDriver) Credentials() []fleet.RuntimeCredential { return d.rows }
func (d *signInDriver) Grants() []fleet.RuntimeGrant           { return d.grants }

var _ driver.AccountManager = (*accountDriver)(nil)

func accountsServer(t *testing.T, cfg Config) (*httptest.Server, *accountDriver) {
	t.Helper()
	svc := New("testbox")
	ad := &accountDriver{Driver: stub.Driver{DeadlineMs: 1000}}
	one := &signInDriver{Driver: stub.Driver{DeadlineMs: 1000},
		rows: []fleet.RuntimeCredential{
			{Provider: "p", Kind: fleet.CredentialAPIKey, State: fleet.CredentialUsable},
			{Provider: "q", Kind: fleet.CredentialSubscription, State: fleet.CredentialUsable,
				Account:    &fleet.RuntimeCredentialAccount{Email: accountAddress},
				PlanLimits: &fleet.PlanLimits{Available: true, Windows: []fleet.PlanWindow{{Window: "weekly", UsedPercent: 54}}}},
		},
		grants: []fleet.RuntimeGrant{{Provider: "q", State: fleet.GrantOK,
			Quota: &fleet.GrantQuota{State: fleet.QuotaLimited}}},
	}
	for rt, d := range map[fleet.RuntimeId]driver.Driver{"rt": ad, "one": one,
		"keys": &signInDriver{Driver: stub.Driver{DeadlineMs: 1000},
			rows: []fleet.RuntimeCredential{{Provider: "p", Kind: fleet.CredentialAPIKey, State: fleet.CredentialUsable}}},
		"plain": &stub.Driver{DeadlineMs: 1000}} {
		if err := svc.RegisterLocalDriver(rt, d); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(NewMux(svc, cfg))
	t.Cleanup(srv.Close)
	return srv, ad
}

func TestAccounts_ListIsAReadAndTheDefaultNeedsTheCredentialsGrant(t *testing.T) {
	logged := captureCredLog(t)
	srv, ad := accountsServer(t, Config{Principals: []Principal{credHolder, credReadOnly, credEverythingElse}})

	code, body := credDo(t, srv, "tok-read", "GET", "/v1/runtimes/rt/accounts", "")
	var list fleet.RuntimeAccounts
	if code != http.StatusOK || json.Unmarshal(body, &list) != nil || list.Machine != "testbox" || list.Runtime != "rt" ||
		len(list.Accounts) != 2 || list.Accounts[0].Account.Email != accountAddress || *list.Accounts[0].Sessions != 2 {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, body := credDo(t, srv, "tok-cred", "GET", "/v1/runtimes/rt/accounts", ""); code != http.StatusUnauthorized {
		t.Errorf("a caller without read listed: %d %s", code, body)
	}
	for _, who := range []string{"tok-read", "tok-other"} {
		if code, body := credDo(t, srv, who, "PUT", "/v1/runtimes/rt/accounts/default", `{"id":"a2"}`); code != http.StatusUnauthorized {
			t.Errorf("%s set the default: %d %s", who, code, body)
		}
	}
	if ad.def != "" {
		t.Fatalf("the default moved to %q", ad.def)
	}
	code, body = credDo(t, srv, "tok-cred", "PUT", "/v1/runtimes/rt/accounts/default", `{"id":"a2"}`)
	if code != http.StatusOK || strings.TrimSpace(string(body)) != `{"id":"a2"}` || ad.def != "a2" {
		t.Fatalf("set default: %d %s (%q)", code, body, ad.def)
	}
	if code, _ := credDo(t, srv, "tok-cred", "PUT", "/v1/runtimes/rt/accounts/default", `{"id":"zz"}`); code != http.StatusNotFound {
		t.Errorf("unknown account: %d", code)
	}
	for _, bad := range []string{``, `{}`, `{"id":""}`, `{"id":"a1","machine":"peer"}`, `{"id":"a1"} {}`, `{"id":"a1"}]`, `{"id":"a1"}}`, `{"id":"a1"},`} {
		if code, body := credDo(t, srv, "tok-cred", "PUT", "/v1/runtimes/rt/accounts/default", bad); code != http.StatusBadRequest {
			t.Errorf("body %q: %d %s", bad, code, body)
		}
	}

	if ad.def != "a2" {
		t.Errorf("a refused body moved the default to %q", ad.def)
	}
	if code, body := credDo(t, srv, "tok-cred", "PUT", "/v1/runtimes/rt/accounts/default", "{\"id\":\"a2\"} \n"); code != http.StatusOK {
		t.Errorf("trailing space: %d %s", code, body)
	}

	out := logged()
	if strings.Contains(out, accountAddress) {
		t.Errorf("an address reached the log:\n%s", out)
	}
	for _, want := range []string{
		"verb=credentials route=PUT /v1/runtimes/{runtime}/accounts/default target=testbox/rt account=c-0123456789ab action=default-account outcome=performed",
		"account=- action=default-account outcome=DENIED",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no audit line %q in:\n%s", want, out)
		}
	}
}

func TestAccounts_AnotherMachinesAreRefused(t *testing.T) {
	srv, ad := accountsServer(t, Config{Principals: []Principal{credHolder, credReadOnly}})
	for _, rt := range []struct{ token, method, path, body string }{
		{"tok-read", "GET", "/v1/runtimes/rt/accounts?machine=peer", ""},
		{"tok-read", "GET", "/v1/runtimes/rt/accounts?machine=testbox&machine=peer", ""},
		{"tok-cred", "PUT", "/v1/runtimes/rt/accounts/default?machine=peer", `{"id":"a2"}`},
	} {
		code, body := credDo(t, srv, rt.token, rt.method, rt.path, rt.body)
		if code != http.StatusNotImplemented || strings.Contains(string(body), accountAddress) {
			t.Errorf("%s %s: %d %s", rt.method, rt.path, code, body)
		}
	}
	if ad.def != "" {
		t.Errorf("the default moved to %q", ad.def)
	}
	if code, body := credDo(t, srv, "tok-read", "GET", "/v1/runtimes/rt/accounts?machine=testbox", ""); code != http.StatusOK {
		t.Errorf("naming this machine: %d %s", code, body)
	}
}

func TestAccounts_NoPrincipalTableReadsButSetsNothing(t *testing.T) {
	srv, ad := accountsServer(t, Config{Token: "legacy", AllowLocalMutations: true})
	if code, body := credDo(t, srv, "legacy", "GET", "/v1/runtimes/rt/accounts", ""); code != http.StatusOK {
		t.Errorf("list: %d %s", code, body)
	}
	if code, body := credDo(t, srv, "wrong", "GET", "/v1/runtimes/rt/accounts", ""); code != http.StatusUnauthorized {
		t.Errorf("unauthenticated list: %d %s", code, body)
	}
	if code, body := credDo(t, srv, "legacy", "PUT", "/v1/runtimes/rt/accounts/default", `{"id":"a2"}`); code != http.StatusUnauthorized || ad.def != "" {
		t.Errorf("set default: %d %s (%q)", code, body, ad.def)
	}
}

func TestAccounts_ARuntimeWithOneSignInListsIt(t *testing.T) {
	srv, _ := accountsServer(t, Config{Principals: []Principal{credHolder, credReadOnly}})
	code, body := credDo(t, srv, "tok-read", "GET", "/v1/runtimes/one/accounts", "")
	var list fleet.RuntimeAccounts
	if code != http.StatusOK || json.Unmarshal(body, &list) != nil || len(list.Accounts) != 1 {
		t.Fatalf("one: %d %s", code, body)
	}
	if a := list.Accounts[0]; a.ID != "q" || !a.Default || a.State != fleet.AccountLimited || a.Sessions != nil ||
		a.Account.Email != accountAddress || strings.Contains(string(body), `"sessions"`) {
		t.Errorf("account = %+v: %s", a, body)
	}
	// The account carries the figures its credentials row does (muster #793).
	if l := list.Accounts[0].PlanLimits; l == nil || len(l.Windows) != 1 || l.Windows[0].UsedPercent != 54 {
		t.Errorf("planLimits = %+v: %s", l, body)
	}
	// Keys and no sign-in is none; saying nothing at all is not none.
	if code, body := credDo(t, srv, "tok-read", "GET", "/v1/runtimes/keys/accounts", ""); code != http.StatusOK ||
		!strings.Contains(string(body), `"accounts":[]`) {
		t.Errorf("keys only: %d %s", code, body)
	}
	if code, body := credDo(t, srv, "tok-read", "GET", "/v1/runtimes/plain/accounts", ""); code != http.StatusNotImplemented {
		t.Errorf("plain: %d %s", code, body)
	}
	if code, body := credDo(t, srv, "tok-cred", "PUT", "/v1/runtimes/one/accounts/default", `{"id":"q"}`); code != http.StatusNotImplemented {
		t.Errorf("set default on one sign-in: %d %s", code, body)
	}
}

// A failed list is an error, never an empty one.
func TestAccounts_AListThatCannotBeReadIsAnError(t *testing.T) {
	srv, ad := accountsServer(t, Config{Principals: []Principal{credReadOnly}})
	ad.mu.Lock()
	ad.err = &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Message: "the sessions could not be listed"}
	ad.mu.Unlock()
	code, body := credDo(t, srv, "tok-read", "GET", "/v1/runtimes/rt/accounts", "")
	if code == http.StatusOK || strings.Contains(string(body), `"accounts"`) {
		t.Errorf("%d %s", code, body)
	}
}

func TestAccounts_GrantForVerb(t *testing.T) {
	for _, c := range []struct {
		method, path string
		want         Grant
	}{
		{"GET", "/v1/runtimes/rt/accounts", GrantRead},
		{"PUT", "/v1/runtimes/rt/accounts/default", GrantCredentials},
		{"DELETE", "/v1/runtimes/rt/accounts/a1", GrantCredentials},
		{"POST", "/v1/runtimes/rt/accounts/login", GrantCredentials},
		// The read of an attempt carries the address that approves it.
		{"GET", "/v1/runtimes/rt/accounts/login/n1", GrantCredentials},
		{"PUT", "/v1/runtimes/rt/accounts/login/n1", GrantCredentials},
	} {
		if g := grantForVerb(httptest.NewRequest(c.method, c.path, nil)); g != c.want {
			t.Errorf("%s %s needs %q, want %q", c.method, c.path, g, c.want)
		}
	}
}

// adderDriver is an accountDriver that can add an account (muster #794). The
// account is listed when the code arrives, as the real one is listed after the
// request that started it has been answered.
type adderDriver struct {
	accountDriver
	added  func(string)
	starts int
}

const addAttempt, addCode = "attempt-0123", "ABCD#WXYZ"

func (d *adderDriver) StartAccountLogin(added func(string)) (fleet.CredentialLogin, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.starts++
	d.added = added
	return fleet.CredentialLogin{ID: addAttempt, State: fleet.LoginPending, NeedsCode: true,
		URL: "https://example.com/authorize?n=1", Account: &fleet.RuntimeCredentialAccount{Email: accountAddress}}, nil
}

func (d *adderDriver) AccountLoginStatus(id string) (fleet.CredentialLogin, error) {
	if id != addAttempt {
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorNotFound, Message: "no such attempt"}
	}
	return fleet.CredentialLogin{ID: id, State: fleet.LoginApproved, AccountID: "a-1"}, nil
}

func (d *adderDriver) SubmitAccountLoginCode(id string, code []byte) (fleet.CredentialLogin, error) {
	if string(code) != addCode {
		return fleet.CredentialLogin{}, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "bad code"}
	}
	d.added("c-0123456789ab")
	return fleet.CredentialLogin{ID: id, State: fleet.LoginPending}, nil
}

var _ driver.AccountAdder = (*adderDriver)(nil)

func addServer(t *testing.T, cfg Config) (*httptest.Server, *adderDriver) {
	t.Helper()
	svc := New("testbox")
	ad := &adderDriver{accountDriver: accountDriver{Driver: stub.Driver{DeadlineMs: 1000}}}
	for rt, d := range map[fleet.RuntimeId]driver.Driver{"rt": ad, "one": &signInDriver{Driver: stub.Driver{DeadlineMs: 1000}}} {
		if err := svc.RegisterLocalDriver(rt, d); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(NewMux(svc, cfg))
	t.Cleanup(srv.Close)
	return srv, ad
}

func TestAccounts_AddRoutesReachTheDriverAndAuditTheAddOnce(t *testing.T) {
	logged := captureCredLog(t)
	srv, ad := addServer(t, Config{Principals: []Principal{credHolder, credReadOnly, credEverythingElse}})
	routes := []struct{ method, path, body string }{
		{"POST", "/v1/runtimes/rt/accounts/login", ""},
		{"GET", "/v1/runtimes/rt/accounts/login/" + addAttempt, ""},
		{"PUT", "/v1/runtimes/rt/accounts/login/" + addAttempt, `{"code":"` + addCode + `"}`},
	}
	for _, c := range routes {
		for _, who := range []string{"tok-read", "tok-other"} {
			if code, body := credDo(t, srv, who, c.method, c.path, c.body); code != http.StatusUnauthorized {
				t.Errorf("%s %s %s: %d %s", who, c.method, c.path, code, body)
			}
		}
		if code, body := credDo(t, srv, "tok-cred", c.method, c.path+"?machine=peer", c.body); code != http.StatusNotImplemented {
			t.Errorf("another machine, %s %s: %d %s", c.method, c.path, code, body)
		}
	}
	if ad.starts != 0 {
		t.Fatalf("a refused request started %d add(s)", ad.starts)
	}

	for _, c := range routes {
		if code, body := credDo(t, srv, "tok-cred", c.method, c.path, c.body); code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", c.method, c.path, code, body)
		}
	}
	if code, body := credDo(t, srv, "tok-cred", "GET", "/v1/runtimes/rt/accounts/login/"+addAttempt, ""); code != http.StatusOK ||
		!strings.Contains(string(body), `"accountId":"a-1"`) {
		t.Errorf("approved: %d %s", code, body)
	}
	if code, _ := credDo(t, srv, "tok-cred", "GET", "/v1/runtimes/rt/accounts/login/zz", ""); code != http.StatusNotFound {
		t.Errorf("unknown attempt: %d", code)
	}
	for _, bad := range []string{``, `{}`, `{"code":1}`, `{"code":"a#b","x":1}`} {
		if code, body := credDo(t, srv, "tok-cred", "PUT", "/v1/runtimes/rt/accounts/login/"+addAttempt, bad); code != http.StatusBadRequest {
			t.Errorf("body %q: %d %s", bad, code, body)
		}
	}
	for _, c := range routes {
		path := strings.Replace(c.path, "/rt/", "/one/", 1)
		if code, body := credDo(t, srv, "tok-cred", c.method, path, c.body); code != http.StatusNotImplemented {
			t.Errorf("a runtime that adds none, %s: %d %s", c.method, code, body)
		}
	}

	out := logged()
	for _, secret := range []string{accountAddress, addCode, addAttempt, "example.com/authorize"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q reached the log:\n%s", secret, out)
		}
	}
	added := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "action=add-account") {
			added++
			for _, want := range []string{`actor="` + credHolder.Name, "verb=credentials", "route=POST /v1/runtimes/{runtime}/accounts/login ",
				"target=testbox/rt", "account=c-0123456789ab", "outcome=performed"} {
				if !strings.Contains(line, want) {
					t.Errorf("no %q in %s", want, line)
				}
			}
		}
	}
	if added != 1 {
		t.Errorf("%d add-account lines:\n%s", added, out)
	}
	for _, want := range []string{
		"account=- action=account-login-start outcome=performed",
		"account=- action=account-login-code outcome=performed",
		"account=- action=account-login-status outcome=performed",
		"account=- action=account-login-start outcome=DENIED",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no audit line %q in:\n%s", want, out)
		}
	}
}

func TestAccounts_NoPrincipalTableAddsNothing(t *testing.T) {
	srv, ad := addServer(t, Config{Token: "legacy", AllowLocalMutations: true})
	if code, body := credDo(t, srv, "legacy", "POST", "/v1/runtimes/rt/accounts/login", ""); code != http.StatusUnauthorized || ad.starts != 0 {
		t.Errorf("start: %d %s (%d)", code, body, ad.starts)
	}
}
