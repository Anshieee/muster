package opencode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/grant"
)

// Delivering, renewing and removing the machine's provider sign-in on a running
// 2.x server (muster #702, docs/adr/575).
//
// On 1.x this driver writes the sign-in into the session's auth.json before the
// server starts, and rewrites it in place whenever the access token changes
// (grant.go): 1.x reads that file again before every provider request, so the
// newest token is in use on the next turn. A 2.x server reads the file ONCE and
// then keeps the value in its own database (docs/adr/575 §3), so neither the
// write-before-start nor the rewrite reaches it after the first read. The
// credential is moved over the 2.x credential routes instead:
//
//   - deliver: store the sign-in with `activate: true` (POST /api/credential);
//   - renew: storing a second credential deactivates the first, so after the new
//     one is active the old one is deleted — the server is left holding exactly
//     the current token, never a stale one it would fall back to;
//   - remove: a session not on the subscription must hold no sign-in, so every
//     credential for this provider is deleted (DELETE /api/credential/{id}).
//
// The start hook (launch.go's wire2StartHook) runs this for EVERY credential
// kind — a subscription delivers, anything else removes — because a 2.x server
// that has already read an earlier session's file keeps it until it is told
// otherwise. A sign-in or a removal that fails is a failure of the start: the
// caller stops the runtime and does not return the session (afterStart). The
// access token is read from the machine's sign-in here, after the server is up,
// the same way a 1.x start catches a renewal up (catchUpGrant).
//
// The credential list (GET /api/credential) returns every stored secret in clear
// to whoever holds the server password (docs/adr/575 §3). This file never logs it
// and never returns it in an error: it is decoded into ids only (wire2Credential,
// which carries no secret field), and only the ids are used.

// The client-side path the seam folds under `/api` (wire2_session.go). The
// driver's call sites keep a 1.x shape; `/credential` is this part's own name for
// the route, with no 1.x counterpart, and the seam moves it and unwraps the
// answer like every other 2.x route.
const wire2CredentialPath = "/credential"

// The identifiers the 2.x store body carries: which provider integration and
// which sign-in method the credential is for. Both are now MEASURED against a
// running 2.x (docs/adr/575 §3): the integration is `openai` — the runtime's own
// provider id (grant.ProviderOpenAI), which is what the credential list filters on
// too — and the method is `chatgpt-browser`. They are named once, so a change is a
// one-line fix rather than a scatter.
const (
	// wire2ProviderIntegration is the integration the machine's `openai` sign-in
	// belongs to.
	wire2ProviderIntegration = grant.ProviderOpenAI
	// wire2OAuthMethodID is the oauth method the ChatGPT sign-in was made with, as
	// the running server named it when it accepted the store.
	wire2OAuthMethodID = "chatgpt-browser"
	// wire2CredentialLabel is a human label for the stored credential. Cosmetic;
	// the runtime shows it and nothing here reads it back.
	wire2CredentialLabel = "muster"
)

// wire2CredentialTimeout bounds a renewal's credential requests to one live server
// (grant.go's renewSessionGrant), so a runtime that accepts a connection and never
// answers cannot hold the refresher goroutine. A start's own requests are bounded
// by the start's context instead, and may be as slow as the start may be.
const wire2CredentialTimeout = 15 * time.Second

// wire2Credential is one entry of the 2.x credential list, as this driver reads
// it: the id (to delete by) and the integration (to pick this provider's entry
// out). Deliberately no `value`/`access`/`refresh` field — the list carries the
// secrets in clear and decoding only the ids is what keeps them from ever
// reaching a log or an error.
type wire2Credential struct {
	ID            string `json:"id"`
	IntegrationID string `json:"integrationID"`
	Label         string `json:"label,omitempty"`
	Active        bool   `json:"active,omitempty"`
}

// init registers this part's routes and fills the start hook (launch.go). Doing
// it here, from this part's own file, is what the seam was built for: no other
// file names these routes or the hook's body.
func init() {
	registerWire2Route("GET", wire2CredentialPath, wire2Route{
		toRequest:    wire2NoBody,
		fromResponse: wire2CredentialListRoute,
	})
	// Store and delete decode nothing (the caller reads no id back — it made the
	// id it stored), so neither registers a fromResponse.
	registerWire2Route("POST", wire2CredentialPath, wire2Route{toRequest: wire2NoBody})
	registerWire2Route("DELETE", wire2CredentialPath+"/:id", wire2Route{toRequest: wire2NoBody})
	wire2StartHook = deliverWire2Credential
}

// wire2CredentialListRoute maps the 2.x `{data: [...]}` credential list to the
// bare array this driver decodes. It carries secrets; nothing here reads them and
// nothing here prints the body.
func wire2CredentialListRoute(_ string, raw []byte) ([]byte, error) {
	return wire2Unwrap(raw), nil
}

// deliverWire2Credential is the 2.x start hook: the machine's sign-in is put on
// the running server, for every credential kind. A subscription is delivered and
// renewed over the routes; any other kind has any sign-in an earlier launch left
// removed. A failure is the start's failure (afterStart stops the server).
func deliverWire2Credential(ctx context.Context, d *Driver, srv *server) error {
	if srv == nil || !d.credentialApplies() {
		return nil
	}
	if srv.credential == fleet.CredentialSubscription {
		return d.deliverWire2SignIn(ctx, srv)
	}
	return d.removeWire2SignIn(ctx, srv)
}

// deliverWire2SignIn stores the machine's current sign-in on the running server
// and drops the one it replaces, so the server holds exactly the current token.
func (d *Driver) deliverWire2SignIn(ctx context.Context, srv *server) error {
	if err := d.storeWire2SignIn(ctx, srv); err != nil {
		return fmt.Errorf("opencode: storing the openai sign-in on the running server: %w", err)
	}
	return nil
}

// removeWire2SignIn deletes every credential this provider has on the running
// server, so a session not on the subscription holds no sign-in there. The whole
// list-then-delete is under the server's credential lock, so a renewal racing a
// removal cannot interleave a store in the middle of it.
func (d *Driver) removeWire2SignIn(ctx context.Context, srv *server) error {
	srv.credMu.Lock()
	defer srv.credMu.Unlock()
	old, err := d.wire2Credentials(ctx, srv)
	if err != nil {
		return err
	}
	if err := d.deleteWire2Credentials(ctx, srv, old, ""); err != nil {
		return fmt.Errorf("opencode: removing a stored openai sign-in from the running server: %w", err)
	}
	return nil
}

// wire2Credentials reads the server's stored credentials. The answer is decoded
// into wire2Credential, which carries no secret, so the tokens the route returns
// in clear never reach a log or an error.
func (d *Driver) wire2Credentials(ctx context.Context, srv *server) ([]wire2Credential, error) {
	var list []wire2Credential
	if err := d.do(ctx, srv, "GET", wire2CredentialPath, nil, &list); err != nil {
		return nil, fmt.Errorf("opencode: reading the running server's stored credentials: %w", err)
	}
	return list, nil
}

// deleteWire2Credentials deletes every credential in list that is for this
// provider, except keep — the id just stored, when there is one. It is the renew
// step (drop the replaced credential) and the removal step (drop them all).
func (d *Driver) deleteWire2Credentials(ctx context.Context, srv *server, list []wire2Credential, keep string) error {
	for _, c := range list {
		if c.IntegrationID != wire2ProviderIntegration || c.ID == "" || c.ID == keep {
			continue
		}
		if err := d.do(ctx, srv, "DELETE", wire2CredentialPath+"/"+c.ID, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// storeWire2SignIn stores the machine's current sign-in as the server's active
// credential and drops the one it replaces: the renew step. It is the whole of
// the delivery for a start (deliverWire2SignIn) and the renewal of a live session
// (pushAccess, grant.go).
//
// The access token is read from the machine's sign-in HERE, and the whole
// read-list-store-delete runs under the server's credential lock (process.go's
// credMu). Reading inside the lock is what makes a renewal store the token that
// is current at the moment it stores, not one captured before it waited; and
// holding one lock across the sequence is what keeps a second store from listing
// between this one's store and its delete, so the server is never left holding a
// stale token the new one was meant to replace.
//
// The old credentials are listed first — their body carries the secrets in clear
// and is decoded into ids only — so the credential that is deactivated by the new
// store is deleted after it.
func (d *Driver) storeWire2SignIn(ctx context.Context, srv *server) error {
	if d.grants == nil {
		return nil // no sign-in configured here; planCredential refused a session that needed one
	}
	srv.credMu.Lock()
	defer srv.credMu.Unlock()
	a, err := d.grants.Access(ctx)
	if err != nil {
		return fmt.Errorf("opencode: the openai sign-in could not be read for the running server: %w", err)
	}
	old, err := d.wire2Credentials(ctx, srv)
	if err != nil {
		return err
	}
	id := wire2CredentialID()
	if err := d.do(ctx, srv, "POST", wire2CredentialPath, wire2StoreBody(id, a), nil); err != nil {
		return err
	}
	return d.deleteWire2Credentials(ctx, srv, old, id)
}

// wire2StoreBody is the 2.x store body for a sign-in (docs/adr/575 §3): the id
// this driver made, the integration and method it is for, and an oauth value
// holding only a current access token — a placeholder where the refresh token
// goes, exactly as the 1.x auth file holds it (grant.go), because the machine's
// refresher, not the session, is the party that keeps the sign-in alive. The
// account id, when the machine's sign-in has one, goes in value.metadata: it is
// what the running server turns into the `chatgpt-account-id` header on every
// provider request (docs/adr/575 §3).
func wire2StoreBody(id string, a grant.Access) map[string]any {
	value := map[string]any{
		"type":     "oauth",
		"methodID": wire2OAuthMethodID,
		"refresh":  grant.Placeholder,
		"access":   a.Token,
		"expires":  a.ExpiresAt.UnixMilli(),
	}
	if a.AccountID != "" {
		value["metadata"] = map[string]any{"accountID": a.AccountID}
	}
	return map[string]any{
		"id":            id,
		"integrationID": wire2ProviderIntegration,
		"label":         wire2CredentialLabel,
		"value":         value,
		"activate":      true,
	}
}

// wire2CredentialID is a fresh id for a stored credential. The runtime is given
// the id it stores under (docs/adr/575 §3); a 32-hex value is unique without a
// counter and is long enough that the seam folds it as an id segment however it
// is used in a path (idSegment, client.go).
func wire2CredentialID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
