package kit

// MachineID and RuntimeID are the service's opaque identifiers. They are
// strings on the wire; naming them makes a signature that swaps the two a
// compile error rather than a silently wrong request.
type MachineID string

// RuntimeID names a runtime driver, for example the terminal one or the agent
// runtime. It is a string on the wire.
type RuntimeID string

// String makes the ids read naturally in messages on any Go version.
func (m MachineID) String() string { return string(m) }

// String makes the ids read naturally in messages on any Go version.
func (r RuntimeID) String() string { return string(r) }
