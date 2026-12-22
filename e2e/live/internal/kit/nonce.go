// Package kit is the non-live half of the live end-to-end suite: the config,
// the HTTP client, the session helper, the result kinds, the expected-failure
// ledger, the JSON and Markdown reports, the process probe and the shape-only
// record normaliser. It carries no build tag and no dependency outside the
// standard library, so its tests run in the ordinary gate; only the thin
// `//go:build live` files under e2e/live contact a real service.
package kit

import (
	"crypto/rand"
	"time"
)

// nonceAlphabet is what a nonce's body is drawn from. A nonce is deliberately
// never a word or phrase: a fixed phrase once made a live model refuse to
// repeat it, so the suite's tokens are random and meaningless.
const nonceAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// nonceLen is the length of a nonce: 12 characters, first one a letter.
const nonceLen = 12

// Nonce returns a fresh 12-character token over [a-z0-9] whose first character
// is a lower-case letter. It panics only if the system's random source fails,
// which is unrecoverable and must never be papered over with a weaker source.
func Nonce() string {
	raw := make([]byte, nonceLen)
	if _, err := rand.Read(raw); err != nil {
		panic("kit: crypto/rand: " + err.Error())
	}
	out := make([]byte, nonceLen)
	// First character: 26 letters.
	out[0] = byte('a') + raw[0]%26
	for i := 1; i < nonceLen; i++ {
		out[i] = nonceAlphabet[int(raw[i])%len(nonceAlphabet)]
	}
	return string(out)
}

// RunID stamps a run: the UTC time and six nonce characters, for example
// `20261222T051234Z-a1b2c3`. It is the value that goes into the `e2e-run`
// session label and into the report directory name.
func RunID(now time.Time) string {
	n := Nonce()
	return now.UTC().Format("20060102T150405Z") + "-" + n[:6]
}
