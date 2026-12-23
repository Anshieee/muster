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

// replayCreateDriver is a driver with the Idempotency-Key memory the real ones
// have, which createProofDriver deliberately lacks: the first create for a key
// starts a session and records the prompt it was handed; a repeat of a completed
// key returns that SAME session with Replayed set and delivers nothing. This is
// what makes the difference visible — the handler must judge what this call
// actually delivered against the driver's answer, not against the key.
//
// failAfterDelivery makes a first create hand the prompt over and then fail (a
// runtime that "may still arrive", opencode ops.go:441); the key is still
// remembered, so a retry replays it. forget makes the next call for a key treat
// it as never seen (a key memory that lapsed — a TTL or a restart, finding 4).
type replayCreateDriver struct {
	stub.Driver
	mu        sync.Mutex
	byKey     map[string]fleet.Session
	delivered []replayedDelivery
	created   []string
	calls     int
	n         int

	failAfterDelivery map[string]bool
	forget            map[string]bool
}

type replayedDelivery struct {
	key, session, text string
}

func newReplayCreateDriver() *replayCreateDriver {
	return &replayCreateDriver{
		byKey:             map[string]fleet.Session{},
		failAfterDelivery: map[string]bool{},
		forget:            map[string]bool{},
	}
}

func (d *replayCreateDriver) Create(_ context.Context, _ fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	if d.forget[key] {
		delete(d.forget, key)
		delete(d.byKey, key)
	}
	if sess, ok := d.byKey[key]; ok {
		sess.Replayed = true
		return sess, nil
	}
	d.n++
	id := fmt.Sprintf("rsess-%d", d.n)
	sess := fleet.Session{
		SessionRef: fleet.SessionRef{Machine: spec.Machine, ID: id, Name: spec.Name},
		Cwd:        spec.Cwd,
	}
	sess.State = fleet.ObservedState(fleet.StatusIdle, "replayCreate fixture", nil)
	if spec.Prompt != "" {
		d.delivered = append(d.delivered, replayedDelivery{key: key, session: id, text: spec.Prompt})
		sess.PromptDelivery = fleet.PromptPending(fleet.WaitingStarting, "the composer has not painted yet")
	}
	d.created = append(d.created, id)
	// The key is stored BEFORE any error: a create that fails after delivery is
	// still replayed by a retry (opencode ops.go:432).
	d.byKey[key] = sess
	if d.failAfterDelivery[key] {
		delete(d.failAfterDelivery, key)
		return fleet.Session{}, fmt.Errorf("create: session %s was started but its opening prompt may still arrive", id)
	}
	return sess, nil
}

// callCount is how many times the driver's Create was asked.
func (d *replayCreateDriver) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func (d *replayCreateDriver) deliveredPrompts() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.delivered))
	for i, v := range d.delivered {
		out[i] = v.text
	}
	return out
}

// createProofServerUsing is createProofServer with a caller-supplied driver, for
// the tests that need the real replays replayCreateDriver models.
func createProofServerUsing(t *testing.T, iss *proofIssuer, d *replayCreateDriver) *httptest.Server {
	t.Helper()
	svc := New("owner")
	if iss != nil {
		keys := filepath.Join(t.TempDir(), "keys.json")
		iss.keyList(t, keys)
		svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)
	return srv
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
// proof. The retry reuses the decision stored on the first record instead of
// judging the single-use proof again (which would refuse it as replayed), and
// the driver — still consulted, the Idempotency-Key is the caller's to it —
// answers with the same session and Replayed set, so nothing new is handed over
// and nothing new is recorded.
func TestCreateProof_AReplayedCreateWritesOneRecord(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "only once"
	key := "replay-key"
	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "replay-1"})

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	if d.callCount() != 2 {
		t.Fatalf("driver calls = %d, want 2: the audit replay must not have skipped the create", d.callCount())
	}
	if got := d.deliveredPrompts(); len(got) != 1 || got[0] != prompt {
		t.Fatalf("driver delivered %q, want the prompt exactly once: a replay hands over nothing", got)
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

// A create that fails after the driver has taken the prompt still leaves an
// honest record: the text was delivered (the driver says so), the outcome is
// "error", no session is claimed, and the caller is told the create failed. The
// pending record is written and synced before the delivery and settled on the
// answer, so a crash between the two cannot erase it.
func TestCreateProof_ACreateThatFailsAfterDeliveryLeavesARecord(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failAfterDelivery["fail-key"] = true
	srv := createProofServerUsing(t, iss, d)
	prompt := "handed over then refused"
	proof := iss.mint(t, proofFor{aud: "owner", target: "fail-key", verb: "create", text: prompt, id: "fail-1"})

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "fail-key", proofHeader(proof), createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("create status = %d, want 400: %s", status, raw)
	}
	if got := d.deliveredPrompts(); len(got) != 1 || got[0] != prompt {
		t.Fatalf("driver delivered %q, want %q: the fixture must fail after delivery", got, prompt)
	}
	r := createRecordFor(t, srv, "owner", "auditor-token", prompt)
	if r.Outcome != inputOutcomeError || r.Session != "" {
		t.Errorf("record = %+v, want outcome %q and no session", r, inputOutcomeError)
	}
	if !r.HumanRelay || r.Via != inputViaProof || r.ProofRefused != "" {
		t.Errorf("record = %+v, want the valid proof kept beside the error", r)
	}
}

// Finding 3. The first create spends the proof and then fails after delivery;
// its record is valid and says what happened. The retry carries the SAME
// single-use proof: it must reuse the decision already stored instead of judging
// the proof again, which would refuse it as replayed and record a person's own
// turn as refused. The retry's answer completes the one record; no second is
// written.
func TestCreateProof_ARetryReusesTheStoredDecisionAndSpendsNoSecondProof(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failAfterDelivery["key-r"] = true
	srv := createProofServerUsing(t, iss, d)
	prompt := "spent once"
	key := "key-r"
	proof := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "r-1"})

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	if status != http.StatusBadRequest {
		t.Fatalf("first create status = %d, want 400: %s", status, raw)
	}
	status, retried, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof), createPromptBody(prompt))
	mustCreated(t, status, raw)

	_, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(prompt))
	if len(page.Records) != 1 {
		t.Fatalf("records = %+v, want exactly one", page.Records)
	}
	r := page.Records[0]
	if r.ProofRefused != "" {
		t.Errorf("the reused proof was judged again and refused: %+v", r)
	}
	if !r.HumanRelay || r.Via != inputViaProof || r.Person != "boss" {
		t.Errorf("record = %+v, want the stored valid decision", r)
	}
	if r.Session != retried.ID || r.Outcome != inputOutcomePending {
		t.Errorf("record = %+v, want the retry's answer to complete it", r)
	}
}

// Case A of finding 1. The first create delivers "agent text" with no proof and
// then fails after delivery; the retry uses the same key with a valid proof for
// a DIFFERENT text. The driver replays the key, so "person text" is never handed
// over — and the fix must not record it as a proven turn. The only record is the
// honest one of what was actually delivered.
func TestCreateProof_ARetryThatReplayedTheKeyDoesNotRecordTheNewPrompt(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	d.failAfterDelivery["key-a"] = true
	srv := createProofServerUsing(t, iss, d)
	agentText := "agent text"
	personText := "person text"

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-a", nil, createPromptBody(agentText))
	if status != http.StatusBadRequest {
		t.Fatalf("first create status = %d, want 400: %s", status, raw)
	}
	proof := iss.mint(t, proofFor{aud: "owner", target: "key-a", verb: "create", text: personText, id: "a-1"})
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", "key-a", proofHeader(proof), createPromptBody(personText))
	mustCreated(t, status, raw)

	if got := d.deliveredPrompts(); len(got) != 1 || got[0] != agentText {
		t.Fatalf("driver delivered %q, want only %q: the retry replayed the key", got, agentText)
	}
	if _, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(personText)); len(page.Records) != 0 {
		t.Errorf("the undelivered %q was recorded: %+v", personText, page.Records)
	}
	r := createRecordFor(t, srv, "owner", "auditor-token", agentText)
	if r.Outcome != inputOutcomeError {
		t.Errorf("record for the delivered text = %+v, want outcome %q", r, inputOutcomeError)
	}
}

// Case B of finding 1. A key first used to create a session with NO prompt: the
// driver remembers the key, the first create is not an audited delivery. A later
// create that reuses the key with a prompt and a valid proof gets a replayed key
// — no prompt is handed over — so it must not be recorded as a proven turn.
func TestCreateProof_AKeyUsedWithNoPromptDoesNotProveALaterPrompt(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)

	status, _, raw := postCreateProof(t, srv, "owner", "creator-token", "key-b", nil,
		map[string]any{"cwd": "/tmp", "name": "s1"})
	mustCreated(t, status, raw)

	later := "later text"
	proof := iss.mint(t, proofFor{aud: "owner", target: "key-b", verb: "create", text: later, id: "b-1"})
	status, _, raw = postCreateProof(t, srv, "owner", "creator-token", "key-b", proofHeader(proof), createPromptBody(later))
	mustCreated(t, status, raw)

	if got := d.deliveredPrompts(); len(got) != 0 {
		t.Fatalf("driver delivered %q, want nothing: the key was replayed", got)
	}
	if _, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(later)); len(page.Records) != 0 {
		t.Errorf("a prompt the driver never took was recorded as proven: %+v", page.Records)
	}
}

// A key that starts a NEW session — its memory lapsed, so the driver did not
// replay — gets its own record, with the decision of the proof it carries. The
// old idea that a key maps to one record forever is what hid finding 4.
func TestCreateProof_AReusedKeyThatStartsANewSessionGetsItsOwnRecord(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	prompt := "the same text twice"
	key := "key-lapse"

	proof1 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "l-1"})
	status, first, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof1), createPromptBody(prompt))
	mustCreated(t, status, raw)

	// The key's memory lapses (a TTL or a restart): the next call starts a fresh
	// session and hands the prompt over again, so it must be recorded again.
	d.forget[key] = true
	proof2 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "l-2"})
	status, second, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof2), createPromptBody(prompt))
	mustCreated(t, status, raw)

	if first.ID == second.ID {
		t.Fatalf("both creates returned %s: the fixture must start a new session", first.ID)
	}
	if got := d.deliveredPrompts(); len(got) != 2 {
		t.Fatalf("driver delivered %q, want the prompt twice", got)
	}
	_, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(prompt))
	if len(page.Records) != 2 {
		t.Fatalf("records = %+v, want one per session", page.Records)
	}
	sessions := map[string]bool{}
	for _, r := range page.Records {
		if !r.HumanRelay || r.Via != inputViaProof || r.ProofRefused != "" {
			t.Errorf("record = %+v, want a proven turn", r)
		}
		sessions[r.Session] = true
	}
	if !sessions[first.ID] || !sessions[second.ID] {
		t.Errorf("records cover sessions %v, want %s and %s", sessions, first.ID, second.ID)
	}
}

// A key reused for DIFFERENT text whose driver no longer remembers the key (a
// lapse) starts a new session and delivers the new text: it gets its own record,
// judged on its own proof, beside the first key's record — the two prompts are
// never conflated.
func TestCreateProof_AKeyReusedForNewTextThatDeliversGetsItsOwnRecord(t *testing.T) {
	iss := newProofIssuer(t)
	d := newReplayCreateDriver()
	srv := createProofServerUsing(t, iss, d)
	first := "first text"
	second := "second text"
	key := "key-reuse"

	proof1 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: first, id: "ru-1"})
	status, s1, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof1), createPromptBody(first))
	mustCreated(t, status, raw)

	// The key's memory lapses, and the retry carries DIFFERENT text: a new session
	// is started and the new text is handed over, so it must be recorded too.
	d.forget[key] = true
	proof2 := iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: second, id: "ru-2"})
	status, s2, raw := postCreateProof(t, srv, "owner", "creator-token", key, proofHeader(proof2), createPromptBody(second))
	mustCreated(t, status, raw)

	if s1.ID == s2.ID {
		t.Fatalf("both creates returned %s: the fixture must start a new session", s1.ID)
	}
	if got := d.deliveredPrompts(); len(got) != 2 || got[0] != first || got[1] != second {
		t.Fatalf("driver delivered %q, want %q then %q", got, first, second)
	}
	r1 := createRecordFor(t, srv, "owner", "auditor-token", first)
	if !r1.HumanRelay || r1.Via != inputViaProof || r1.Session != s1.ID {
		t.Errorf("record for %q = %+v, want a proven turn for %s", first, r1, s1.ID)
	}
	r2 := createRecordFor(t, srv, "owner", "auditor-token", second)
	if !r2.HumanRelay || r2.Via != inputViaProof || r2.Session != s2.ID {
		t.Errorf("record for %q = %+v, want a proven turn for %s", second, r2, s2.ID)
	}
}

// A create from a principal that holds GrantHumanRelay is the person's own turn
// even without a proof header, exactly as an input is. The record says so, so a
// create is not the one hole a relay grant falls through.
func TestCreateProof_TheHumanRelayGrantMakesThePromptTheUsersOwnTurn(t *testing.T) {
	svc := New("owner")
	d := newReplayCreateDriver()
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "operator", Token: "operator-token", Grants: []Grant{GrantCreate, GrantHumanRelay, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)

	prompt := "the operator's own words"
	status, _, raw := postCreateProof(t, srv, "owner", "operator-token", "grant-key", nil, createPromptBody(prompt))
	mustCreated(t, status, raw)
	r := createRecordFor(t, srv, "owner", "auditor-token", prompt)
	if !r.HumanRelay || r.Via != inputViaGrant || r.Direction != "local" {
		t.Errorf("record = %+v, want a local turn via the human-relay grant", r)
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
