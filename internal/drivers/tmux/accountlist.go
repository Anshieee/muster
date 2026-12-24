package tmux

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/statusline"
)

// The accounts of the terminal runtime (muster #792): the machine's own sign-in,
// in the default configuration folder, and one per account folder (#790). The
// list is read from files and from what this driver already holds: it runs no
// runtime program and asks no provider.
//
// The default account is recorded here and listed. A create does not read it
// yet: starting a session on an account, and keeping it there, is muster #795.

const (
	// accountOption is the tmux user option Create sets, on a session started on
	// an account folder, to that folder's account id. It is a session option for
	// the reasons credentialOption is one.
	accountOption = "@colab-account"
	// primaryAccountID is the machine's own sign-in. A folder's name is its id
	// and starts with a letter or a digit, so the two cannot collide.
	primaryAccountID = "_primary"
	// accountsDocument is the state document holding the default account.
	accountsDocument = "accounts"
)

// accountsState is what the driver keeps about accounts.
type accountsState struct {
	Default string `json:"default,omitempty"`
}

// heldAccount is one account this machine holds.
type heldAccount struct {
	id string
	// folder is the account folder, "" for the machine's own sign-in.
	folder string
	// digest is the name a session on this account, handed nothing else, has its
	// usage limits kept under (credentialIdentity).
	digest string
}

// heldAccounts lists the machine's own sign-in first, then the folders by name.
func (d *Driver) heldAccounts() ([]heldAccount, error) {
	folders, err := d.accounts.Existing()
	if err != nil {
		return nil, &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: d.machine,
			Message: "the account folders could not be read"}
	}
	out := []heldAccount{{id: primaryAccountID, digest: credentialDefault}}
	for _, f := range folders {
		out = append(out, heldAccount{id: filepath.Base(f), folder: f,
			digest: credentialIdentity(map[string]string{configDirVar: f})})
	}
	return out, nil
}

// defaultAccount is the recorded default, or the machine's own sign-in when none
// is recorded or the recorded one is no longer held.
func (d *Driver) defaultAccount(held []heldAccount) (string, error) {
	var st accountsState
	if _, err := d.store.Load(accountsDocument, &st); err != nil {
		return "", &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: d.machine,
			Message: "the record of the default account could not be read"}
	}
	for _, a := range held {
		if a.id == st.Default {
			return a.id, nil
		}
	}
	return primaryAccountID, nil
}

// Accounts implements driver.AccountManager.
func (d *Driver) Accounts(ctx context.Context) ([]fleet.RuntimeAccount, error) {
	if !d.buildsClaudeArgv {
		return nil, d.errAccountsUnsupported()
	}
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	held, err := d.heldAccounts()
	if err != nil {
		return nil, err
	}
	def, err := d.defaultAccount(held)
	if err != nil {
		return nil, err
	}
	counts, err := d.sessionsPerAccount(ctx, held)
	if err != nil {
		return nil, err
	}
	figures := d.readSessionFigures()
	out := make([]fleet.RuntimeAccount, 0, len(held))
	for _, a := range held {
		row := d.describeAccount(a, figures)
		row.Default = a.id == def
		n := counts[a.id]
		row.Sessions = &n
		out = append(out, row)
	}
	return out, nil
}

// SetDefaultAccount implements driver.AccountManager. It writes one record and
// asks the multiplexer nothing, so no running session is touched.
func (d *Driver) SetDefaultAccount(_ context.Context, id string) (string, error) {
	if !d.buildsClaudeArgv {
		return "", d.errAccountsUnsupported()
	}
	if d.store == nil {
		return "", &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
			Message: "this machine keeps no state, so it has nowhere to record a default account"}
	}
	held, err := d.heldAccounts()
	if err != nil {
		return "", err
	}
	for _, a := range held {
		if a.id != id {
			continue
		}
		if err := d.store.Save(accountsDocument, accountsState{Default: id}); err != nil {
			return "", &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: d.machine,
				Message: "the default account could not be recorded"}
		}
		return a.digest, nil
	}
	return "", &fleet.Error{Kind: fleet.ErrorNotFound, Machine: d.machine,
		Message: "this machine holds no account with that id"}
}

func (d *Driver) errAccountsUnsupported() error {
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
		Message: "this runtime does not run the agent CLI, so it cannot say which accounts it holds"}
}

// sessionsPerAccount counts the live sessions this driver started on each
// account. A session handed a token and no account folder is bound to the token,
// so it counts on none; a session this driver did not start is never guessed at.
func (d *Driver) sessionsPerAccount(ctx context.Context, held []heldAccount) (map[string]int, error) {
	rows, err := d.enumerateRows(ctx, driver.PassOther)
	if err != nil {
		return nil, &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: d.machine,
			Message: "the sessions could not be listed, so the sessions on each account cannot be counted"}
	}
	byDigest := make(map[string]string, len(held))
	for _, a := range held {
		byDigest[a.digest] = a.id
	}
	counts := map[string]int{}
	for _, r := range rows {
		if r.dead || !r.managed {
			continue
		}
		id := r.account
		if id == "" {
			id = byDigest[rowCredential(r)]
		}
		counts[id]++
	}
	return counts, nil
}

// describeAccount is one account without its default mark or session count.
func (d *Driver) describeAccount(a heldAccount, figures sessionFigures) fleet.RuntimeAccount {
	stateFile, follow, configDir := d.credentialPath, true, d.accounts.ConfigDir()
	if a.folder != "" {
		stateFile, follow, configDir = accountfolder.StateFileIn(a.folder), false, a.folder
	}
	account, state, reason := d.storedSignIn(stateFile, follow, configDir)
	// The machine's own sign-in with no account named is not known to be signed
	// out: a session may be signed in by a token in its environment, and the
	// credentials view reads usable.
	if a.folder == "" && state == fleet.AccountSignInRequired && account.Email == "" {
		state, reason = fleet.AccountUnknown, "no account is named here; a session may be signed in another way"
	}
	out := fleet.RuntimeAccount{ID: a.id, Provider: statusLineProvider,
		Account: credentialAccount(account), State: state, Reason: reason,
		PlanLimits: d.accountPlanLimits(a, account.Email, figures)}
	if state == fleet.AccountSignInRequired {
		return out
	}
	// A block is something the service saw the provider do, so it outranks a
	// stored sign-in, and a state file that could not be read.
	q, _ := d.quotaBlockFor(a.digest)
	switch {
	case q == nil:
	case q.Cause == fleet.QuotaCauseCredentialRefused:
		out.State, out.Reason = fleet.AccountSignInRequired, "the sign-in was refused"
	default:
		out.State, out.Reason = fleet.AccountLimited, "the account is at a usage limit"
		out.ResetsAt = q.ResetsAt
	}
	return out
}

// storedSignIn is what the files say about one configuration folder's sign-in.
// No sentence here names a path or an address.
func (d *Driver) storedSignIn(stateFile string, follow bool, configDir string) (statusline.Account, fleet.AccountState, string) {
	const nobody = "nobody is signed in to this account"
	const unread = "the account's sign-in could not be read"
	var none statusline.Account
	if stateFile == "" {
		return none, fleet.AccountUnknown, "this service is not told where the sign-in is kept"
	}
	raw, err := accountfolder.ReadStateFile(stateFile, follow)
	if errors.Is(err, fs.ErrNotExist) {
		return none, fleet.AccountSignInRequired, nobody
	}
	if err != nil {
		return none, fleet.AccountUnknown, unread
	}
	account, err := statusline.ParseAccount(raw)
	if err != nil {
		return none, fleet.AccountUnknown, unread
	}
	if account.Email == "" {
		return none, fleet.AccountSignInRequired, nobody
	}
	if d.signInInFile && configDir != "" {
		switch _, err := os.Stat(accountfolder.SignInFileIn(configDir)); {
		case errors.Is(err, fs.ErrNotExist):
			return account, fleet.AccountSignInRequired, "the account's sign-in is no longer stored"
		case err != nil:
			return account, fleet.AccountUnknown, unread
		}
	}
	return account, fleet.AccountOK, ""
}

// signedOut is the generation of an account folder whose sign-in file is not
// there. It is a time before any file's, so that signing in is later than it,
// and it is never later than what was recorded: an account just signed out has
// not signed in again.
var signedOut = time.Unix(0, 0)

// refusalGeneration is what a refused block on credential measures a new sign-in
// against: the modification time of the files that credential signs in from. For
// an account folder that is its sign-in file where the runtime keeps one, else
// its state file; for any other credential, the machine's own store
// (credentialGeneration). nil when it cannot be told.
func (d *Driver) refusalGeneration(credential string) *fleet.Timestamp {
	if credential == credentialDefault {
		return d.credentialGeneration()
	}
	held, err := d.heldAccounts()
	if err != nil {
		return nil
	}
	for _, a := range held {
		if a.folder == "" || a.digest != credential {
			continue
		}
		file := accountfolder.StateFileIn(a.folder)
		if d.signInInFile {
			file = accountfolder.SignInFileIn(a.folder)
		}
		info, err := os.Lstat(file)
		switch {
		case d.signInInFile && errors.Is(err, fs.ErrNotExist):
			t := signedOut
			return &t
		case err != nil:
			return nil
		}
		t := info.ModTime()
		// Elsewhere the sign-in file counts too: an add that renews an account
		// replaces only that file (muster #794).
		if !d.signInInFile {
			if renewed, err := os.Lstat(accountfolder.SignInFileIn(a.folder)); err == nil && renewed.ModTime().After(t) {
				t = renewed.ModTime()
			}
		}
		return &t
	}
	return d.credentialGeneration()
}

var _ driver.AccountManager = (*Driver)(nil)
