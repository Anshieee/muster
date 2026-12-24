package fleet

// Who opened a session, and from which session (muster #612). Both are what the
// service verified about the create's caller: nothing a create body says reaches
// them, and neither is ever an input to authorization.

// OpenerKind says what sort of caller opened a session. It is an open set: a
// reader treats a value it does not know as OpenerUnknown.
type OpenerKind string

const (
	// OpenerPerson: the caller named a person it acts for, and the operator
	// trusts it to (the acting-person grant). It is not a signed proof.
	OpenerPerson OpenerKind = "person"
	// OpenerSession: the caller named a session it acts for, under the same
	// grant.
	OpenerSession OpenerKind = "session"
	// OpenerService and OpenerChannel: the calling principal is configured with
	// that kind.
	OpenerService OpenerKind = "service"
	OpenerChannel OpenerKind = "channel"
	// OpenerUnknown: the create came through this service and nothing about the
	// caller says what it is.
	OpenerUnknown OpenerKind = "unknown"
)

// Opener is Session.openedBy.
type Opener struct {
	Kind OpenerKind `json:"kind"`
	// ID is the person's id, the session's id or the principal's name.
	ID string `json:"id,omitempty"`
	// Issuer minted a person's id, which means nothing without it.
	Issuer string `json:"issuer,omitempty"`
	// Machine is where a session or a principal named here is.
	Machine MachineId `json:"machine,omitempty"`
}

// ParentSession is Session.parent: the session a session was opened from.
type ParentSession struct {
	Machine MachineId `json:"machine"`
	ID      string    `json:"id"`
	// StartedAt tells the parent's run from a later session under its id, when
	// it is known.
	StartedAt *Timestamp `json:"startedAt,omitempty"`
}
