package kit

import (
	"fmt"
	"strings"
)

// SendOutcome is what a sender's own report of a session-to-session send says:
// whether it produced a reply carrying the send token at all, and the HTTP
// status and reason it printed if it did.
type SendOutcome struct {
	// NoReply is set when the sender produced no reply carrying the send
	// token — a runtime that could not run the command, or a turn that never
	// arrived.
	NoReply bool
	// Code is the HTTP status the sender read, as text ("" when it read none).
	Code string
	// Reason is the body or reason the sender printed, if any.
	Reason string
}

// JudgeSend turns a sender's outcome into an error: nil means the send is
// accepted. Once the sender is up and holds its credential, a missing reply, a
// send that produced no HTTP status, or a refusal with no reason is the case
// failing, not a precondition — the only skips are the ones the caller checks
// before it gets here. lenient accepts a refusal that names a reason (X6, while
// #636 is open); strict does not (X4/X5).
//
// A refused credential is not special-cased: with the credential present, a
// 401/403 is the send failing exactly as a 500 is, and the reason is reported
// either way.
func JudgeSend(o SendOutcome, lenient bool) error {
	if o.NoReply {
		return fmt.Errorf("the sender produced no reply carrying the send token")
	}
	code := strings.TrimSpace(o.Code)
	if code == "" || code == "000" {
		return fmt.Errorf("the sender produced no HTTP status; the send did not reach the service")
	}
	reason := strings.TrimSpace(o.Reason)
	if reason == "" {
		return fmt.Errorf("the sender reported HTTP %s with no reason", code)
	}
	if lenient {
		return nil
	}
	return fmt.Errorf("the send was refused (HTTP %s): %s", code, reason)
}
