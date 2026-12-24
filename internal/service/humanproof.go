package service

import (
	"net/http"
	"time"

	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/humanproof"
)

// humanProofHeader carries a signed human proof on /input (muster #565, ADR 565).
// The proof, not the client, says that an input is the user's own turn: it is
// checked against a key list this machine's operator trusts, and it is bound to
// one session, one verb, this machine and one text, so it cannot be moved to
// another input.
const humanProofHeader = "Fleet-Human-Proof"

// maxHumanProofBytes bounds the header. A proof is two base64url parts of a
// small JSON object and a 64-byte signature, about 700 bytes; a header this much
// larger is not one, and it must not reach the audit log or a peer request.
const maxHumanProofBytes = 4096

// inputVerb is the verb a proof for /input names.
const inputVerb = "input"

// createVerb is the verb a proof for a create's initial prompt names (muster
// #743). It is a distinct verb on purpose: a proof minted for an input carries
// this session's id as its target, which is not what a create has — a create's
// target is its Idempotency-Key — so the two can never be moved onto each other.
const createVerb = "create"

// codeProofOff is recorded when a proof arrives on a machine that trusts no key
// list. It is this service's own code, not the issuer's.
const codeProofOff = "human-proof-not-configured"

// SetHumanProof gives the service the verifier for the Fleet-Human-Proof header.
// Without it no proof verifies and every input falls back to its grants. Set at
// start, before the service takes requests.
func (s *Service) SetHumanProof(v *humanproof.Verifier) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.humanProof = v
}

func (s *Service) humanProofVerifier() *humanproof.Verifier {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.humanProof
}

// SetHumanRelayProofOnly retires the client-vouched paths to human relay
// (muster #566): with it on, the human-relay grant, humanRelayFor and a trusted
// peer's assertion no longer make an input the user's own turn — only a valid
// Fleet-Human-Proof does. Set at start, before the service takes requests.
func (s *Service) SetHumanRelayProofOnly(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.humanRelayProofOnly = on
}

func (s *Service) relayProofOnly() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.humanRelayProofOnly
}

// SetPeople gives the service this machine's people file (muster #604). Set at
// start, before the service takes requests. A nil file means one person, and
// every input then reads exactly as it did before the field existed.
func (s *Service) SetPeople(p *humanproof.People) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.people = p
}

func (s *Service) peopleReader() *humanproof.People {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.people
}

// PeopleStatus reports the host's people file as this service's reader last read
// it (muster #604) — the reader SetPeople was handed, not a fresh read of any
// path. The zero value means no file was wired. Nothing else reads it: it exists
// so the start-up wiring can be asserted as an effect (the service's own view of
// the file) rather than as a log line.
func (s *Service) PeopleStatus() humanproof.PeopleStatus {
	people := s.peopleReader()
	if people == nil {
		return humanproof.PeopleStatus{}
	}
	return people.Status()
}

// personLine is the display name for a proven input's person line (muster #604),
// or "" when the delivered text gets no person line. It is the "who" half of the
// rule in ADR 604: a machine with more than one person labels the turn with
// whoever proved it, and a machine with one person does not label at all.
//
// Empty everywhere the host's file cannot answer: no proof, no file, one person.
// A proof whose person id is not in the file, or whose name reduces to nothing,
// gets "unidentified" rather than being dropped — the count says more than one
// person holds sessions here, so an unlisted id is a fact the reader may need.
func (s *Service) personLine(p proofDecision) string {
	if !p.Valid {
		return ""
	}
	people := s.peopleReader()
	if people == nil {
		return ""
	}
	count, name, found := people.Lookup(p.Claims.Person)
	if count <= 1 {
		return ""
	}
	if !found || driver.PersonName(name) == "" {
		return "unidentified"
	}
	return driver.PersonName(name)
}

// proofDecision is what this machine concluded about a call's proof — an input's
// or a create's.
type proofDecision struct {
	// Header is the value as sent ("" when the call carried none).
	Header string
	// Forward is true when the session is another machine's: this machine does
	// not judge the proof (its audience is the owner), it passes it on.
	Forward bool
	// Valid is true when the proof verified here and its id is now spent.
	Valid  bool
	Claims humanproof.Claims
	// Refused is the code of the first failed check, when a proof was sent and
	// did not verify. Never returned to the caller.
	Refused string
	// LapsedPerson is the person of a proof refused only because it is spent or
	// expired (muster #738). See repeatPerson.
	LapsedPerson string
}

// repeatPerson is whom a repeat of this call is recognised by: the proven
// person, or the person of a proof that lapsed, which is what a client's retry
// of the same request carries. It is for matching a repeat only; it makes
// nothing the person's and names nobody.
func (p proofDecision) repeatPerson() string {
	if p.Valid {
		return p.Claims.Person
	}
	return p.LapsedPerson
}

// repeatLapsed reports that repeatPerson comes from a proof that lapsed.
func (p proofDecision) repeatLapsed() bool {
	return !p.Valid && p.LapsedPerson != ""
}

// humanProofOf judges the proof on an /input call for session id on machine, with
// text. It never fails the call: a proof that does not verify only means the input
// is delivered as it would be without one.
func (s *Service) humanProofOf(r *http.Request, machineID, id, text string) proofDecision {
	return s.judgeHumanProof(r, machineID, inputVerb, id, text)
}

// humanProofForCreate judges the proof on a create call on machine (muster
// #743). Its target is key, the create's Idempotency-Key: a session has no id
// yet, and the key is the one identifier the request already requires and
// already names this create by. body is the create's prompt.
//
// It never fails the create: a proof that does not verify only means the prompt
// is delivered exactly as it would be without one, and the audit record says
// which check it failed.
func (s *Service) humanProofForCreate(r *http.Request, machineID, key, prompt string) proofDecision {
	return s.judgeHumanProof(r, machineID, createVerb, key, prompt)
}

// judgeHumanProof is the one place a Fleet-Human-Proof header is decided,
// whatever verb carried it. The checks and their order are shared so a create's
// proof and an input's can never drift: absent, forwarded (another machine owns
// the target), too large, no verifier here, then the verifier's own answer.
func (s *Service) judgeHumanProof(r *http.Request, machineID, verb, target, body string) proofDecision {
	header := r.Header.Get(humanProofHeader)
	if header == "" {
		return proofDecision{}
	}
	if string(s.Self()) != machineID {
		return proofDecision{Header: header, Forward: len(header) <= maxHumanProofBytes}
	}
	if len(header) > maxHumanProofBytes {
		return proofDecision{Header: header, Refused: humanproof.CodeMalformed}
	}
	v := s.humanProofVerifier()
	if v == nil {
		return proofDecision{Header: header, Refused: codeProofOff}
	}
	in := humanproof.Input{
		Aud: machineID, Target: target, Verb: verb, Body: body, NowMs: time.Now().UnixMilli(),
	}
	claims, code := v.Verify(header, in)
	if code != "" {
		d := proofDecision{Header: header, Refused: code}
		if c, ok := v.Lapsed(header, in); ok {
			d.LapsedPerson = c.Person
		}
		return d
	}
	return proofDecision{Header: header, Valid: true, Claims: claims}
}

// withProof copies a proof decision into the record.
func (rec InputRecord) withProof(p proofDecision) InputRecord {
	switch {
	case p.Valid:
		rec.Via = inputViaProof
		rec.Person = p.Claims.Person
		rec.Issuer = p.Claims.Iss
	case p.Refused != "":
		rec.ProofRefused = p.Refused
	}
	return rec
}
