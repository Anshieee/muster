package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The accounts of a runtime (muster #792):
//
//	GET /v1/runtimes/{runtime}/accounts          (read)
//	PUT /v1/runtimes/{runtime}/accounts/default  (credentials)
//
// The list is the one place an account is named: it carries the address the
// runtime reports, so it is an authenticated read, and no log line or event of
// this service repeats the address. Naming the default changes which account new
// sessions bill, so it needs the grant the credentials routes need.
//
// Local only, like the credentials routes: the path names no machine, a request
// that names another one is refused, and nothing is relayed to a peer.

// isAccountsPath reports whether path is under the accounts routes.
func isAccountsPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/v1/runtimes/")
	if !ok {
		return false
	}
	_, after, ok := strings.Cut(rest, "/")
	return ok && (after == "accounts" || strings.HasPrefix(after, "accounts/"))
}

// refusedOtherMachine writes the refusal for a request that names another
// machine. Answering it with this machine's accounts would be worse than
// refusing: the caller would read them, or change them, as the other's.
func refusedOtherMachine(svc *Service, w http.ResponseWriter, r *http.Request) bool {
	for _, m := range r.URL.Query()["machine"] {
		if m != "" && fleet.MachineId(m) != svc.Self() {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: svc.Self(),
				Message: "a machine's accounts are listed and changed only on that machine; " +
					"this service relays no request about them"})
			return true
		}
	}
	return false
}

// handleAccounts answers GET …/accounts.
func handleAccounts(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if refusedOtherMachine(svc, w, r) {
			return
		}
		rt := fleet.RuntimeId(r.PathValue("runtime"))
		d, derr := svc.localDriverFor(rt)
		if derr != nil {
			writeError(w, derr)
			return
		}
		accounts, err := accountsOf(r.Context(), svc.Self(), d)
		if err != nil {
			writeCredentialError(svc, w, err)
			return
		}
		writeJSON(w, http.StatusOK, fleet.RuntimeAccounts{Machine: svc.Self(), Runtime: rt, Accounts: accounts})
	}
}

// accountsOf is what a driver holds: its own list where it keeps accounts, and
// otherwise its sign-in as the credentials view reports it.
func accountsOf(ctx context.Context, self fleet.MachineId, d driver.Driver) ([]fleet.RuntimeAccount, error) {
	if m, ok := d.(driver.AccountManager); ok {
		list, err := m.Accounts(ctx)
		if list == nil && err == nil {
			list = []fleet.RuntimeAccount{}
		}
		return list, err
	}
	rows := credentialsOf(d)
	if rows == nil {
		// No rows is "nobody said", never "none held" (§3.1).
		return nil, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: self,
			Message: "this runtime says nothing of which sign-in it holds"}
	}
	return signInAccounts(rows, grantsOf(d)), nil
}

// signInAccounts turns the subscription rows of a driver with one sign-in per
// provider into accounts. It counts no sessions: such a driver does not say
// which of them run on it.
func signInAccounts(rows []fleet.RuntimeCredential, grants []fleet.RuntimeGrant) []fleet.RuntimeAccount {
	out := []fleet.RuntimeAccount{}
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Kind != fleet.CredentialSubscription || seen[row.Provider] {
			continue
		}
		seen[row.Provider] = true
		a := fleet.RuntimeAccount{ID: row.Provider, Provider: row.Provider, Account: row.Account, PlanLimits: row.PlanLimits}
		switch row.State {
		case fleet.CredentialUsable:
			a.State = fleet.AccountOK
		case fleet.CredentialSignedOut, fleet.CredentialRevoked:
			a.State, a.Reason = fleet.AccountSignInRequired, row.Reason
		default:
			a.State, a.Reason = fleet.AccountUnknown, row.Reason
		}
		for _, g := range grants {
			if a.State == fleet.AccountOK && g.Provider == row.Provider &&
				g.Quota != nil && g.Quota.State == fleet.QuotaLimited {
				a.State, a.Reason = fleet.AccountLimited, "the account is at a usage limit"
			}
		}
		out = append(out, a)
	}
	// With one sign-in, that one is the default. With several providers there is
	// no one account to name.
	if len(out) == 1 {
		out[0].Default = true
	}
	return out
}

// handleDefaultAccount answers PUT …/accounts/default.
func handleDefaultAccount(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if refusedOtherMachine(svc, w, r) {
			return
		}
		d, derr := svc.localDriverFor(fleet.RuntimeId(r.PathValue("runtime")))
		if derr != nil {
			writeError(w, derr)
			return
		}
		m, ok := d.(driver.AccountManager)
		if !ok {
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: svc.Self(),
				Message: "the \"" + clipID(r.PathValue("runtime")) + "\" runtime holds one sign-in, so there is no other to make the default"})
			return
		}
		id, ok := readAccountBody(svc, w, r)
		if !ok {
			return
		}
		digest, err := m.SetDefaultAccount(r.Context(), id)
		if err != nil {
			writeCredentialError(svc, w, err)
			return
		}
		if aw, ok := w.(*auditWriter); ok {
			aw.account = digest
		}
		writeJSON(w, http.StatusOK, fleet.AccountDefault{ID: id})
	}
}

// readAccountBody reads {"id": "..."} from the body, bounded.
func readAccountBody(svc *Service, w http.ResponseWriter, r *http.Request) (string, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxCredentialBody+1))
	var body struct {
		ID *string `json:"id"`
	}
	if err == nil && len(raw) <= maxCredentialBody {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if dec.Decode(&body) == nil && body.ID != nil && *body.ID != "" {
			// Nothing but space may follow the object. More() says no to a
			// stray "]" or "}", so ask for the next token instead.
			if _, err := dec.Token(); err == io.EOF {
				return *body.ID, true
			}
		}
	}
	writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: svc.Self(),
		Message: `the body must be a JSON object {"id": "<an id the account list gave>"} and nothing else, at most ` +
			strconv.Itoa(maxCredentialBody) + " bytes"})
	return "", false
}
