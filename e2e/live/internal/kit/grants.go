package kit

// Grant is a verb a principal may hold. The names are the service's own, and
// they matter: P5 confirms them from `GET /v1/whoami` and from a peer's
// `peer.grantsToMe`, and a typo would make the harness demand a verb that can
// never exist.
type Grant string

const (
	GrantRead          Grant = "read"
	GrantCreate        Grant = "create"
	GrantSend          Grant = "send"
	GrantInterrupt     Grant = "interrupt"
	GrantClose         Grant = "close"
	GrantRename        Grant = "rename"
	GrantDiscard       Grant = "discard"
	GrantKeys          Grant = "keys"
	GrantLabel         Grant = "label"
	GrantRemoteControl Grant = "remote-control"
	GrantRelay         Grant = "relay"
	GrantModel         Grant = "model"
	GrantEffort        Grant = "effort"
	GrantRecord        Grant = "record"
	GrantDebug         Grant = "debug"
)

// CoreGrants are the four the run cannot begin without. Their absence is a P5
// failure that stops the run before any session is created; the others merely
// skip the cases that need them.
var CoreGrants = []Grant{GrantRead, GrantCreate, GrantSend, GrantClose}

// GrantSet is a principal's grants as a set.
type GrantSet map[Grant]bool

// NewGrantSet builds a set from the strings a whoami or machines report gave.
func NewGrantSet(grants []string) GrantSet {
	s := make(GrantSet, len(grants))
	for _, g := range grants {
		s[Grant(g)] = true
	}
	return s
}

// Has reports whether the named grant is held.
func (s GrantSet) Has(g Grant) bool { return s[g] }

// Missing returns the needed grants not held, in the order asked, without
// duplicates.
func (s GrantSet) Missing(need ...Grant) []Grant {
	var out []Grant
	seen := map[Grant]bool{}
	for _, g := range need {
		if s[g] || seen[g] {
			continue
		}
		seen[g] = true
		out = append(out, g)
	}
	return out
}
