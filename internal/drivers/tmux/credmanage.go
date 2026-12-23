package tmux

import (
	fleet "github.com/futurelastic/muster"
)

// The write side of the credentials routes on the terminal runtime (muster
// #617). StartLogin and LoginStatus are in credlogin.go: the CLI's own
// subscription sign-in is something this driver can run. The rest is not.
//
// # Why these three are unsupported
//
// A key is not how this runtime signs in: it runs Claude Code on a
// subscription, and the CLI stores that login itself (in the Keychain on
// macOS). Linking a provider key here would report a credential the sessions
// never actually use, which is worse than saying no.
//
// Signing out is deliberately not this file's job. The CLI's own sign-out can
// remove the previous stored login while signing a new one in, and this
// service must never be the thing that drops a working subscription as a side
// effect. An explicit route to sign out is a separate change (#628); until it
// lands, this answers unsupported and runs nothing at all.

// LinkKey implements driver.CredentialManager. The terminal runtime takes no
// provider API key through this service.
func (d *Driver) LinkKey(provider string, value []byte) (fleet.RuntimeCredential, error) {
	defer zeroBytes(value)
	return fleet.RuntimeCredential{}, d.errKeysUnsupported()
}

// UnlinkKey implements driver.CredentialManager.
func (d *Driver) UnlinkKey(provider string) (fleet.CredentialRemoval, error) {
	return fleet.CredentialRemoval{}, d.errKeysUnsupported()
}

// SignOut implements driver.CredentialManager. It deliberately does nothing:
// signing out is a separate change (#628), and running the CLI's own sign-out
// here could drop a working subscription.
func (d *Driver) SignOut(provider string) (fleet.CredentialRemoval, error) {
	return fleet.CredentialRemoval{}, &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
		Message: "signing out the terminal runtime is not offered here yet; see #628"}
}

// errKeysUnsupported is the refusal for the key routes on this runtime.
func (d *Driver) errKeysUnsupported() error {
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
		Message: "the terminal runtime runs Claude Code on a subscription and takes no provider API key through this service"}
}
