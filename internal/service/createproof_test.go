package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
)

// muster #743. A create's initial prompt carries a signed human proof exactly as
// an input does: the same checks, in the same order, judged with verb "create"
// and target the create's Idempotency-Key. A missing or invalid proof never
// fails the create — it only decides whether the audit record reads as the
// user's own turn — and the two verbs can never stand in for each other.

// createProofDriver accepts every create and remembers what the service handed
// it, so a test can read the Request (including HumanProof, the field a relayed
// create forwards the header on) and the spec that actually reached delivery.
type createProofDriver struct {
	stub.Driver
	mu     sync.Mutex
	reqs   []fleet.Request
	specs  []fleet.SessionSpec
	keys   []string
	prompt *fleet.PromptDelivery
	n      int
}

func (d *createProofDriver) Create(_ context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	d.reqs = append(d.reqs, req)
	d.specs = append(d.specs, spec)
	d.keys = append(d.keys, key)
	sess := fleet.Session{
		SessionRef: fleet.SessionRef{Machine: spec.Machine, ID: fmt.Sprintf("created-%d", d.n), Name: spec.Name},
		Cwd:        spec.Cwd,
	}
	// A session's state is knowable the moment it is asked for. State is set
	// here rather than left to the handler's fallback so the fixture never
	// depends on stub.Driver.State (which answers ErrUnsupported).
	sess.State = fleet.ObservedState(fleet.StatusIdle, "createProof fixture", nil)
	if spec.Prompt != "" {
		// A prompt was carried: give it the ordinary asynchronous answer, so a
		// create's "pending" outcome is exercised. A test may override it.
		if d.prompt != nil {
			sess.PromptDelivery = d.prompt
		} else {
			sess.PromptDelivery = fleet.PromptPending(fleet.WaitingStarting, "the composer has not painted yet")
		}
	}
	return sess, nil
}

func (d *createProofDriver) calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.reqs)
}

func (d *createProofDriver) lastReq(t *testing.T) fleet.Request {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.reqs) == 0 {
		t.Fatal("the driver was never asked to create")
	}
	return d.reqs[len(d.reqs)-1]
}

func (d *createProofDriver) lastSpec(t *testing.T) fleet.SessionSpec {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.specs) == 0 {
		t.Fatal("the driver was never asked to create")
	}
	return d.specs[len(d.specs)-1]
}

// createProofServer is an owning machine with a local "stub" driver and a
// principal table: a creator that may start sessions and an auditor that may
// read the log. iss nil means no trusted key list — a proof then verifies
// nothing, as on a machine that was never configured.
func createProofServer(t *testing.T, iss *proofIssuer) (*httptest.Server, *createProofDriver) {
	t.Helper()
	svc := New("owner")
	if iss != nil {
		keys := filepath.Join(t.TempDir(), "keys.json")
		iss.keyList(t, keys)
		svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	}
	d := &createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)
	return srv, d
}

// postCreateProof POSTs a create and returns the status, the decoded Session
// (only on 201) and the raw body.
func postCreateProof(t *testing.T, srv *httptest.Server, machine, token, key string, headers map[string]string, body map[string]any) (int, fleet.Session, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/"+machine+"/sessions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)
	var sess fleet.Session
	if resp.StatusCode == http.StatusCreated {
		if err := json.Unmarshal(rawResp, &sess); err != nil {
			t.Fatalf("create body %s: %v", rawResp, err)
		}
	}
	return resp.StatusCode, sess, string(rawResp)
}

func mustCreated(t *testing.T, status int, raw string) {
	t.Helper()
	if status != http.StatusCreated {
		t.Fatalf("create status = %d, want 201: %s", status, raw)
	}
}

// createRecordFor returns the one create record for prompt on machine, found by
// the hash of the text exactly as an input's is.
func createRecordFor(t *testing.T, srv *httptest.Server, machine, token, prompt string) InputRecord {
	t.Helper()
	_, page := getAudit(t, srv, machine, token, "sha256="+textSHA256(prompt))
	if len(page.Records) != 1 {
		t.Fatalf("records for prompt %q on %s = %+v", prompt, machine, page.Records)
	}
	return page.Records[0]
}

func createPromptBody(prompt string) map[string]any {
	return map[string]any{"cwd": "/tmp", "name": "s1", "prompt": prompt}
}

// A valid create-verb proof makes the initial prompt the user's own turn: the
// driver receives it, this machine judged the proof (it did not forward its own
// audience), and the record reads "proof".
func TestCreateProof_AValidProofMakesThePromptTheUsersOwnTurn(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := createProofServer(t, iss)
	prompt := "start on the parser"
	proof := iss.mint(t, proofFor{aud: "owner", target: "create-key-1", verb: "create", text: prompt, id: "cp-1"})

	status, sess, raw := postCreateProof(t, srv, "owner", "creator-token", "create-key-1", proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	if got := d.lastSpec(t); got.Prompt != prompt {
		t.Errorf("driver prompt = %q, want %q", got.Prompt, prompt)
	}
	if got := d.lastReq(t); got.HumanProof != "" {
		t.Errorf("a local create forwarded its own proof (%q): the owner judges it here", got.HumanProof)
	}

	r := createRecordFor(t, srv, "owner", "auditor-token", prompt)
	if !r.HumanRelay || r.Via != inputViaProof || r.Person != "boss" || r.Issuer != iss.fp || r.ProofRefused != "" {
		t.Errorf("record = %+v, want a proven turn", r)
	}
	if r.Direction != "local" || r.Machine != "owner" || r.Session != sess.ID {
		t.Errorf("record = %+v, want a local record for %s", r, sess.ID)
	}
	if r.Principal != "creator" || r.SHA256 != textSHA256(prompt) || r.Bytes != len(prompt) {
		t.Errorf("record = %+v, want the principal, hash and length of the prompt", r)
	}
	if r.Outcome != inputOutcomePending {
		t.Errorf("outcome = %q, want %q for an async prompt", r.Outcome, inputOutcomePending)
	}
}

// The verb binds the proof: an input's proof cannot make a create a person's
// own turn, and a create's proof cannot make an input one. Both are refused with
// CodeVerbMismatch (the target is deliberately correct, so the verb is what the
// check fails on).
func TestCreateProof_TheTwoVerbsNeverStandInForEachOther(t *testing.T) {
	// An input-verb proof on a create: target is the key (so target matches),
	// verb is "input" (so the verb is the check that fails).
	iss := newProofIssuer(t)
	srv, _ := createProofServer(t, iss)
	prompt := "a create prompt"
	proof := iss.mint(t, proofFor{aud: "owner", target: "key-input-verb", verb: "input", text: prompt, id: "xv-1"})
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-input-verb", proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)
	if r := createRecordFor(t, srv, "owner", "auditor-token", prompt); r.HumanRelay || r.Via != "" || r.ProofRefused != humanproof.CodeVerbMismatch {
		t.Errorf("a create accepted an input's proof: record = %+v", r)
	}

	// A create-verb proof on an input: target is the session id (so target
	// matches), verb is "create".
	iss2 := newProofIssuer(t)
	psrv, pd := proofServer(t, iss2)
	text := "an input"
	proof2 := iss2.mint(t, proofFor{aud: "owner", target: "s1", verb: "create", text: text, id: "xv-2"})
	mustOK(t, postInput(t, psrv, "viewer-token", proofHeader(proof2), map[string]any{"text": text}))
	if got := pd.last(t); got.HumanRelay {
		t.Error("an input accepted a create's proof")
	}
	if r := recordFor(t, psrv, text); r.HumanRelay || r.Via != "" || r.ProofRefused != humanproof.CodeVerbMismatch {
		t.Errorf("an input accepted a create's proof: record = %+v", r)
	}
}

// Every way a proof can be wrong still creates the session, delivers the prompt
// untouched, and records the code. Nothing is dropped and the caller is never
// told which check failed. Each sub-case uses its own key and prompt, so no two
// share the deterministic record id and every proof is actually judged.
func TestCreateProof_AnythingWrongIsStillCreatedWithTheCodeRecorded(t *testing.T) {
	iss := newProofIssuer(t)
	other := newProofIssuer(t)
	now := time.Now()
	cases := []struct {
		name  string
		proof func(key, text string) string
		code  string
	}{
		{"another key", func(key, text string) string {
			return iss.mint(t, proofFor{aud: "owner", target: "not-" + key, verb: "create", text: text, id: "w1"})
		}, humanproof.CodeTargetMismatch},
		{"another machine", func(key, text string) string {
			return iss.mint(t, proofFor{aud: "elsewhere", target: key, verb: "create", text: text, id: "w2"})
		}, humanproof.CodeAudienceMismatch},
		{"another text", func(key, text string) string {
			return iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: text + "!", id: "w3"})
		}, humanproof.CodeBodyMismatch},
		{"expired", func(key, text string) string {
			return iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: text, id: "w4",
				iat: now.Add(-3 * time.Minute), exp: now.Add(-2 * time.Minute)})
		}, humanproof.CodeExpired},
		{"an unlisted key", func(key, text string) string {
			return other.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: text, id: "w5"})
		}, humanproof.CodeIssuerUnknown},
		{"not a proof", func(string, string) string { return "not-a-proof" }, humanproof.CodeMalformed},
	}
	srv, d := createProofServer(t, iss)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt := "text for " + tc.name
			key := "key-" + tc.name
			status, _, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(tc.proof(key, prompt)), createPromptBody(prompt))
			mustCreated(t, status, raw)
			if got := d.lastSpec(t); got.Prompt != prompt {
				t.Errorf("driver prompt = %q, want %q: a wrong proof must not change delivery", got.Prompt, prompt)
			}
			r := createRecordFor(t, srv, "owner", "auditor-token", prompt)
			if r.HumanRelay || r.Via != "" || r.ProofRefused != tc.code {
				t.Errorf("record = %+v, want proofRefused %s", r, tc.code)
			}
		})
	}
}

// A create with no proof at all: a record with none of the proof fields, as an
// input without one.
func TestCreateProof_NoProofRecordsNoProofFields(t *testing.T) {
	srv, _ := createProofServer(t, newProofIssuer(t))
	prompt := "just a prompt"
	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "plain-key", nil, createPromptBody(prompt))
	mustCreated(t, status, raw)
	r := createRecordFor(t, srv, "owner", "auditor-token", prompt)
	if r.HumanRelay || r.Via != "" || r.ProofRefused != "" || r.Person != "" || r.Issuer != "" {
		t.Errorf("record = %+v, want no proof fields", r)
	}
}

// A create with no prompt is not an audited delivery: it writes no record at all.
func TestCreateProof_ACreateWithNoPromptWritesNoRecord(t *testing.T) {
	srv, d := createProofServer(t, nil)
	status, sess, raw := postCreateProof(t, srv, "owner", "creator-token", "noprompt-key", nil,
		map[string]any{"cwd": "/tmp", "name": "s1"})
	mustCreated(t, status, raw)
	if d.calls() != 1 {
		t.Fatalf("driver calls = %d, want 1", d.calls())
	}
	_, page := getAudit(t, srv, "owner", "auditor-token", "session="+sess.ID)
	if len(page.Records) != 0 {
		t.Errorf("a create with no prompt wrote records: %+v", page.Records)
	}
}

// A replay of the same create writes no second record and spends no second
// proof. The record keeps the first write's facts, and the driver is (as before
// #743) consulted again — the Idempotency-Key is the caller's to the driver.
func TestCreateProof_AReplayedCreateWritesOneRecord(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := createProofServer(t, iss)
	prompt := "only once"
	key := "replay-key"
	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "replay-1"})

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	if d.calls() != 2 {
		t.Fatalf("driver calls = %d, want 2: the audit replay must not have skipped the create", d.calls())
	}
	_, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(prompt))
	if len(page.Records) != 1 {
		t.Fatalf("records = %+v, want exactly one", page.Records)
	}
	// Had the replay judged the proof again, the second Verify would have refused
	// it as replayed; the record must still read as the valid first use.
	if r := page.Records[0]; !r.HumanRelay || r.Via != inputViaProof || r.ProofRefused != "" {
		t.Errorf("record = %+v, want the first, valid use kept", r)
	}
}

// A proof for a session another machine owns is not judged where it entered: the
// entering machine forwards the header untouched and records that it relayed the
// call; the owning machine checks it, with its own id as the audience, and
// records the person's own turn.
func TestCreateProof_VerifiedOnTheOwningMachineAfterARelay(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)

	ownerSvc := New("owner")
	ownerSvc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	od := &createProofDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := ownerSvc.RegisterLocalDriver("stub", od); err != nil {
		t.Fatal(err)
	}
	if err := ownerSvc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	owner := httptest.NewServer(NewMux(ownerSvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(owner.Close)

	// The entering machine trusts no key list: it cannot judge a proof meant for
	// another machine, and must not try.
	entrySvc := New("entrybox")
	if err := entrySvc.RegisterLocalDriver("stub", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	if err := entrySvc.RegisterPeerDriver("owner",
		remote.New("owner", owner.URL, remote.WithIdentity("peer-token"), remote.WithSelf("entrybox"))); err != nil {
		t.Fatal(err)
	}
	entry := httptest.NewServer(NewMux(entrySvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRelay}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(entry.Close)

	prompt := "across the wire create"
	key := "relay-create-key"
	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "relay-1"})
	status, _, raw := postCreateProof(t, entry, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	if got := od.lastSpec(t); got.Prompt != prompt {
		t.Errorf("owner driver prompt = %q, want %q", got.Prompt, prompt)
	}
	if got := od.lastReq(t); got.HumanProof != "" {
		t.Errorf("the owner forwarded its own proof (%q) instead of judging it", got.HumanProof)
	}

	or := createRecordFor(t, owner, "owner", "auditor-token", prompt)
	if !or.HumanRelay || or.Via != inputViaProof || or.Person != "boss" || or.Issuer != iss.fp || or.Direction != "relayed-in" {
		t.Errorf("owner's record = %+v, want a relayed-in proven turn", or)
	}
	if !strings.Contains(or.Principal, "entrybox") {
		t.Errorf("owner's principal = %q, want it to name the relaying peer", or.Principal)
	}

	er := createRecordFor(t, entry, "entrybox", "auditor-token", prompt)
	if er.Direction != "relayed-out" || er.HumanRelay || er.Via != "" || er.ProofRefused != "" {
		t.Errorf("entry's record = %+v, want a relayed-out record with no proof conclusion", er)
	}
}

// A create-record id is derived from the machine and the key, so a replay folds
// to one record, and it is prefixed so it can never collide with an input's.
func TestCreateRecordID_IsDeterministicAndPrefixed(t *testing.T) {
	a := createRecordID("owner", "k1")
	if a != createRecordID("owner", "k1") {
		t.Error("the same machine and key did not hash the same")
	}
	if a == createRecordID("owner", "k2") || a == createRecordID("other", "k1") {
		t.Error("a different machine or key collided")
	}
	if !strings.HasPrefix(a, "create-") {
		t.Errorf("id = %q, want a create- prefix", a)
	}
}

// recordOnce writes once per id and reports whether it wrote; the store then
// holds exactly one record for a replay.
func TestInputAudit_RecordOnceDedupesByID(t *testing.T) {
	st := newInputAuditStore()
	at := time.Now()
	rec := InputRecord{Machine: "owner", Session: "s1", SHA256: textSHA256("x"), Bytes: 1, Outcome: inputOutcomePending}

	if !st.recordOnce("create-x", rec, at) {
		t.Fatal("the first write reported nothing written")
	}
	if !st.hasRecord("create-x") {
		t.Fatal("hasRecord false after a write")
	}
	if st.recordOnce("create-x", rec, at) {
		t.Fatal("a replay reported a write")
	}
	page := st.query(inputAuditQuery{Session: "s1"})
	if len(page.Records) != 1 {
		t.Fatalf("records = %+v, want exactly one", page.Records)
	}
	if got := page.Records[0]; got.ID != "create-x" || got.At.IsZero() {
		t.Errorf("record = %+v, want the id and the call's own time", got)
	}
}
