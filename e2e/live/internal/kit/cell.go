package kit

import "strings"

// Mode is how much of a runtime's prompt surface the cell exercises, and
// whether the session may run without a person watching it. It is one of the
// five segments of a case key, so it is part of what a ledger pattern names.
type Mode string

const (
	// ModeNone is a cell that does not vary by prompt posture: the lifecycle
	// cases (L1-L10) are none.
	ModeNone Mode = "none"
	// ModeOpen is a confined session whose network is open: the control that
	// tells a closed network's effect apart from the sandbox's own. (The name
	// is the network posture, not a prompt posture.)
	ModeOpen Mode = "open"
	// ModeClosed is a confined session whose network is closed: the column
	// where a reach out must fail.
	ModeClosed Mode = "closed"
	// ModeUnattended is a session allowed to run with nobody watching; it is
	// the only posture #642 can enforce today, and #643 extends the set.
	ModeUnattended Mode = "unattended"
	// ModeFederation is the federation cases (#644): calls reach a session
	// through a peer. It is a mode of its own so a ledger pattern can excuse
	// one direction of a pair without touching the other.
	ModeFederation Mode = "federation"
	// ModeCross is the cross-runtime cases (#645): the same agentSpec,
	// posture and input are asked of every runtime, and sessions send to one
	// another on one machine and across the peer. It is a mode of its own so
	// a ledger pattern can name one of its cases without touching the
	// lifecycle or federation passes.
	ModeCross Mode = "cross"
	// ModeDisruptive is the cases that restart a service (D0-D3). Only the
	// disruptive tier runs them.
	ModeDisruptive Mode = "disruptive"
)

// Cell names one unit of work: a runtime on a machine, reached through an
// entry machine. Entry is the service the calls go to; Target is the machine
// that owns the session. When they are equal the cell is local, otherwise it
// is through the peer — the pair is the direction.
type Cell struct {
	Entry   MachineID
	Target  MachineID
	Runtime RuntimeID
	Mode    Mode
}

// Local reports whether the cell's calls and its session live on one machine.
func (c Cell) Local() bool { return c.Entry == c.Target }

// CaseKey is the five-segment identity a result and a ledger pattern are
// matched by: `<case>/<target>/<runtime>/<mode>/<entry>`. The case id is never
// empty; a ledger pattern uses `*` where it does not care.
func (c Cell) CaseKey(caseID string) string {
	return strings.Join([]string{caseID, string(c.Target), string(c.Runtime), string(c.Mode), string(c.Entry)}, "/")
}

// Cell builds a cell from bare strings, for callers that hold ids as strings.
func NewCell(entry, target, runtime string, mode Mode) Cell {
	return Cell{Entry: MachineID(entry), Target: MachineID(target), Runtime: RuntimeID(runtime), Mode: mode}
}
