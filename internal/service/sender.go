package service

import (
	"encoding/json"
	"net/http"
	"unicode"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/peerkey"
)

// The kinds a principal can be configured with (muster #612). Left out, a
// principal's kind reads unknown.
const (
	PrincipalService = string(fleet.OpenerService)
	PrincipalChannel = string(fleet.OpenerChannel)
)

// ValidPrincipalKind reports whether a configured kind is one a principal can
// have. The one definition anything parsing configuration goes through.
func ValidPrincipalKind(k string) bool {
	return k == "" || k == PrincipalService || k == PrincipalChannel
}

// senderFacts is what this service verified about the caller of a request
// (muster #612). Its JSON is the Fleet-Sender header a relaying machine sends.
type senderFacts struct {
	// Kind is "service", "channel" or "unknown".
	Kind fleet.OpenerKind `json:"kind"`
	// Name is the principal's name, empty when Kind is unknown.
	Name string `json:"name,omitempty"`
	// Session is set only for a session's own send (#738); nothing sets it yet.
	Session string `json:"session,omitempty"`
	// Machine is where the call entered the fleet.
	Machine fleet.MachineId `json:"machine,omitempty"`
}

var unknownSender = senderFacts{Kind: fleet.OpenerUnknown}

// relayedCall reports whether a request reached this machine from another one:
// it says whom it acts for, or its principal is named after a configured peer.
// Such a call's own principal never says what its caller is.
func (svc *Service) relayedCall(r *http.Request) bool {
	if r.Header.Get(onBehalfOfHeader) != "" {
		return true
	}
	p, ok := principalOf(r)
	if !ok {
		return false
	}
	_, isPeer := svc.peerDrivers()[fleet.MachineId(p.Name)]
	return isPeer
}

// callerFacts says what the caller of a request is.
//
// A call that entered here is judged by the calling principal's configured kind.
// A relayed one is judged by the peer's Fleet-Sender header, honoured only from
// a principal named after a configured peer, speaking for that machine, and only
// for a service or a channel: a peer can relay what its operator configured, and
// no more.
func (svc *Service) callerFacts(r *http.Request) senderFacts {
	p, ok := principalOf(r)
	if !ok || p.isSession() {
		return unknownSender
	}
	if !svc.relayedCall(r) {
		if p.Kind == "" || !ValidPrincipalKind(p.Kind) {
			return unknownSender
		}
		return senderFacts{Kind: fleet.OpenerKind(p.Kind), Name: p.Name, Machine: svc.self}
	}
	if _, isPeer := svc.peerDrivers()[fleet.MachineId(p.Name)]; !isPeer {
		return unknownSender
	}
	raw, state := relayExtension(r, peerkey.SenderHeader)
	if state != extensionHonoured {
		return unknownSender
	}
	var said senderFacts
	if json.Unmarshal([]byte(raw), &said) != nil || said.Machine != fleet.MachineId(p.Name) {
		return unknownSender
	}
	if (said.Kind != fleet.OpenerService && said.Kind != fleet.OpenerChannel) || !plainValue(said.Name, maxActingPartBytes) {
		return unknownSender
	}
	return senderFacts{Kind: said.Kind, Name: said.Name, Machine: said.Machine}
}

// plainValue reports whether a caller's value can be kept and shown: present,
// bounded, valid UTF-8 and with no control character.
func plainValue(s string, max int) bool {
	return s != "" && len(s) <= max && utf8.ValidString(s) && !containsControl(s)
}

func containsControl(s string) bool {
	for _, c := range s {
		if unicode.IsControl(c) {
			return true
		}
	}
	return false
}
