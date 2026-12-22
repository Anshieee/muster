package kit

import (
	"fmt"
	"sort"
	"strings"
)

// The wire types below mirror docs/api.md. They are the harness's own copy,
// deliberately: a live suite tests the HTTP contract, so decoding through the
// service's internal types would let a rename pass unnoticed. Only the fields
// a case reads are named; the rest is ignored.
type (
	// Build is a service's version-control stamp.
	Build struct {
		Known    bool    `json:"known"`
		Revision string  `json:"revision"`
		Modified bool    `json:"modified"`
		Time     string  `json:"time"`
		Go       string  `json:"go"`
		Version  *string `json:"version"`
	}

	// Health is `GET /v1/health`.
	Health struct {
		Epoch       string `json:"epoch"`
		Cursor      string `json:"cursor"`
		StartedAt   string `json:"startedAt"`
		Build       Build  `json:"build"`
		MaxInput    int    `json:"maxInputBytes"`
		LabelBounds any    `json:"labels"`
	}

	// PeerStanding is this service's own standing on a machine.
	PeerStanding struct {
		ListsMeBack *bool    `json:"listsMeBack"`
		GrantsToMe  []string `json:"grantsToMe"`
		Source      string   `json:"source"`
	}

	// MachineItem is one row of `GET /v1/machines`.
	MachineItem struct {
		Machine    MachineID    `json:"machine"`
		Self       bool         `json:"self"`
		Status     string       `json:"status"`
		ObservedAt string       `json:"observedAt"`
		Build      Build        `json:"build"`
		Peer       PeerStanding `json:"peer"`
	}

	// SourceStatus is one machine's contribution to a collection (§9): whether
	// it answered and what it reported. Sources is a list of these, not a list
	// of machine names — the service's Collection carries an object per machine
	// so a caller can see WHICH source was unreachable and why.
	SourceStatus struct {
		Machine    MachineID `json:"machine"`
		Status     string    `json:"status"`
		Count      *int      `json:"count"`
		Error      string    `json:"error"`
		ObservedAt string    `json:"observedAt"`
	}

	// Machines is `GET /v1/machines`.
	Machines struct {
		Items    []MachineItem  `json:"items"`
		Sources  []SourceStatus `json:"sources"`
		Complete bool           `json:"complete"`
	}

	// SandboxCap is a runtime's sandbox facility.
	SandboxCap struct {
		Mechanism string `json:"mechanism"`
	}

	// SwitchValue is the closed list of values one switch accepts on a
	// running session. The list, not a bool, is the answer: the service
	// advertises exactly what `POST …/model` or `POST …/effort` will take.
	SwitchValue struct {
		Values []string `json:"values"`
	}

	// SwitchCap says which facets a running session's switch may change. A
	// field is absent for a facet the runtime cannot switch and the whole key
	// is absent for one that can switch neither, so presence is the signal and
	// there is no bool to misread.
	SwitchCap struct {
		Model  *SwitchValue `json:"model"`
		Effort *SwitchValue `json:"effort"`
	}

	// Capabilities is one runtime's declared abilities.
	Capabilities struct {
		ReadsTurns          bool `json:"readsTurns"`
		ReadsRecord         bool `json:"readsRecord"`
		RecordFormat        int  `json:"recordFormat"`
		ReportsConversation bool `json:"reportsConversation"`
		// ReportsUsage says whether the runtime accounts a session's token
		// use; X7 reads it to decide whether a zero usage reading is a
		// failure or simply not reported here.
		ReportsUsage bool `json:"reportsUsage"`
		// ReportsAgent says whether the runtime can read the agent a session
		// runs; X1's `session.agent` check needs it.
		ReportsAgent bool `json:"reportsAgent"`
		// SupportsAgentSpec is a pointer, not a bool: a runtime that cannot
		// translate a portable agent answers `unsupported`, and an absent
		// field must read as "unknown", not "false" (api-http.md).
		SupportsAgentSpec *bool      `json:"supportsAgentSpec,omitempty"`
		Switch            SwitchCap  `json:"switch"`
		Sandbox           SandboxCap `json:"sandbox"`
		// SandboxUnavailable is a sentence saying why the runtime cannot
		// confine, empty when it can. It is a string on the wire, not an
		// object: the service reports one human-readable reason, and a
		// decoder that expected {abi,need} read every real value as an
		// object with no fields.
		SandboxUnavailable string `json:"sandboxUnavailable"`
	}

	// Models is the catalogue a create may name from.
	Models struct {
		Source  string   `json:"source"`
		ReadAt  string   `json:"readAt"`
		IDs     []string `json:"ids"`
		Default *string  `json:"default"`
	}

	// CredentialAccount is the account a subscription credential is signed in
	// to. It is an object (`{email,plan}`), not a bare string: the service
	// reports the email the engine names and the plan it is on.
	CredentialAccount struct {
		Email string  `json:"email"`
		Plan  *string `json:"plan"`
	}

	// Credential is one provider sign-in's state.
	Credential struct {
		Provider string             `json:"provider"`
		Kind     string             `json:"kind"`
		Source   string             `json:"source"`
		State    string             `json:"state"`
		Reason   string             `json:"reason"`
		Account  *CredentialAccount `json:"account"`
	}

	// RuntimeRow is one row of `GET /v1/runtimes`.
	RuntimeRow struct {
		Machine      MachineID    `json:"machine"`
		Runtime      RuntimeID    `json:"runtime"`
		Status       string       `json:"status"`
		Cause        string       `json:"cause"`
		Reason       string       `json:"reason"`
		Capabilities Capabilities `json:"capabilities"`
		Models       Models       `json:"models"`
		Credentials  []Credential `json:"credentials"`
	}

	// Runtimes is `GET /v1/runtimes`.
	Runtimes struct {
		Items    []RuntimeRow   `json:"items"`
		Sources  []SourceStatus `json:"sources"`
		Complete bool           `json:"complete"`
	}

	// Whoami is `GET /v1/whoami`.
	Whoami struct {
		Principal string    `json:"principal"`
		Machine   MachineID `json:"machine"`
		Grants    []string  `json:"grants"`
		Source    string    `json:"source"`
		Scope     string    `json:"scope"`
		ListsYou  *bool     `json:"listsYou"`
	}

	// PostureRow is one runtime's answer to a posture dry run.
	PostureRow struct {
		Machine     MachineID      `json:"machine"`
		Runtime     RuntimeID      `json:"runtime"`
		Enforceable bool           `json:"enforceable"`
		Known       bool           `json:"known"`
		Reason      string         `json:"reason"`
		Mapping     map[string]any `json:"mapping"`
	}

	// PostureDryRun is `POST /v1/posture/dry-run`.
	PostureDryRun struct {
		Runtimes []PostureRow `json:"runtimes"`
	}
)

// HasModel reports whether the runtime offers a live model switch at all. It
// reads presence, which is what the service advertises: the values are the
// closed set the switch accepts, and an absent field means the route would
// answer `501 switch-unsupported`.
func (c SwitchCap) HasModel() bool { return c.Model != nil }

// HasEffort reports whether the runtime offers a live effort switch at all.
func (c SwitchCap) HasEffort() bool { return c.Effort != nil }

// SessionStatuses is the closed set a session's `state.status` may hold.
var SessionStatuses = []string{
	"starting", "working", "waiting_input", "idle", "quota_blocked", "dead", "unknown",
}

// ValidStatus reports whether s is one of the closed set.
func ValidStatus(s string) bool {
	for _, v := range SessionStatuses {
		if s == v {
			return true
		}
	}
	return false
}

// Finding is one preflight observation. A fatal finding stops the run; a
// warning is recorded and the run continues; anything else skips what depends
// on it.
type Finding struct {
	Check   string // P1, P2, P3, P5 …
	Machine MachineID
	Runtime RuntimeID
	Missing Grant // set by P5 for a grant the principal lacks
	Fatal   bool
	Warning bool
	Detail  string
}

// ExpectedSandboxMechanism is the facility a host of the given GOOS would
// confine with, or "" when this suite does not know that host's OS.
func ExpectedSandboxMechanism(goos string) string {
	switch goos {
	case "darwin":
		return "macos-sandbox-exec"
	case "linux":
		return "linux-landlock-seccomp"
	default:
		return ""
	}
}

// CheckP2 checks the machines list against the expected peers. A missing peer,
// a peer not `ok`, or one that does not list this machine back is fatal —
// nothing through it could work. A build-version or revision skew across the
// fleet is a warning, not a failure: the harness runs against what is deployed.
func CheckP2(m *Machines, expect []string) []Finding {
	var out []Finding
	byID := map[MachineID]MachineItem{}
	for _, it := range m.Items {
		byID[it.Machine] = it
	}
	want := expect
	if len(want) == 0 {
		for _, it := range m.Items {
			if !it.Self {
				want = append(want, string(it.Machine))
			}
		}
	}
	for _, id := range want {
		mid := MachineID(id)
		it, ok := byID[mid]
		if !ok {
			out = append(out, Finding{Check: "P2", Machine: mid, Fatal: true, Detail: "machine not listed"})
			continue
		}
		if it.Status != "ok" {
			out = append(out, Finding{Check: "P2", Machine: mid, Fatal: true, Detail: "status " + it.Status})
		}
		if it.Peer.ListsMeBack == nil || !*it.Peer.ListsMeBack {
			out = append(out, Finding{Check: "P2", Machine: mid, Fatal: true, Detail: "peer does not list this machine back"})
		}
	}
	if skew := versionSkew(m); len(skew) > 1 {
		out = append(out, Finding{Check: "P2", Warning: true, Detail: "build versions differ: " + strings.Join(skew, ", ")})
	}
	return out
}

// versionSkew returns the distinct build stamps, sorted and de-duplicated.
func versionSkew(m *Machines) []string {
	seen := map[string]bool{}
	for _, it := range m.Items {
		stamp := it.Build.Revision
		if it.Build.Version != nil {
			stamp = *it.Build.Version + "@" + it.Build.Revision
		}
		if stamp != "" {
			seen[stamp] = true
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// RuntimeAvailable reports whether a runtime row's status means the runtime can
// be used. The service writes `available`; anything else it reports (typically
// `unavailable`) means the row's cells skip. An empty status means the service
// reported none, which the checks have always read as fine. Both the kit's
// CheckP3 and the preflight's own per-cell blocking read this one predicate, so
// the word the service uses lives in exactly one place.
func RuntimeAvailable(status string) bool {
	return status == "" || status == "available"
}

// CheckP3 checks runtime rows: a known OS whose runtime sandbox mechanism
// differs from what that OS confines with is fatal for the confined cells; a
// runtime that cannot confine at all is a warning (its confined cells skip)
// and an unavailable runtime is reported, not failed. OS comes from the
// machine's own report where one was obtained.
func CheckP3(rows []RuntimeRow, osByMachine map[MachineID]string) []Finding {
	var out []Finding
	for _, row := range rows {
		if !RuntimeAvailable(row.Status) {
			out = append(out, Finding{Check: "P3", Machine: row.Machine, Runtime: row.Runtime, Warning: true,
				Detail: "runtime unavailable: " + firstNonEmpty(row.Reason, row.Cause, row.Status)})
			continue
		}
		if row.Capabilities.SandboxUnavailable != "" {
			out = append(out, Finding{Check: "P3", Machine: row.Machine, Runtime: row.Runtime, Warning: true,
				Detail: "sandbox unavailable: " + row.Capabilities.SandboxUnavailable})
		}
		goos := osByMachine[row.Machine]
		want := ExpectedSandboxMechanism(goos)
		if want == "" {
			continue
		}
		if got := row.Capabilities.Sandbox.Mechanism; got != want {
			out = append(out, Finding{Check: "P3", Machine: row.Machine, Runtime: row.Runtime, Fatal: true,
				Detail: fmt.Sprintf("sandbox mechanism %q, want %q on %s", got, want, goos)})
		}
	}
	return out
}

// CheckP5 reads the entry principal's grants. A missing core grant is fatal;
// every other missing grant is recorded so the cases that need it can skip
// with a reason. The whole list is what the suite's own setup must hold.
func CheckP5(w *Whoami) []Finding {
	return CheckP5For(w, "entry")
}

// CheckP5For is CheckP5 with a label naming whose credential it is (the entry,
// or a peer read from its own service). A peer's missing core grant is never
// fatal to the run — it only skips that peer's cells — so peer findings are
// never Fatal.
func CheckP5For(w *Whoami, who string) []Finding {
	held := NewGrantSet(w.Grants)
	var out []Finding
	for _, g := range CoreGrants {
		if !held.Has(g) {
			out = append(out, Finding{Check: "P5", Missing: g, Fatal: who == "entry",
				Detail: who + " grant missing: " + string(g)})
		}
	}
	for _, g := range []Grant{GrantRecord, GrantRename, GrantLabel, GrantRelay, GrantInterrupt, GrantModel, GrantEffort} {
		if !held.Has(g) {
			out = append(out, Finding{Check: "P5", Missing: g, Detail: who + " grant missing: " + string(g)})
		}
	}
	return out
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}
