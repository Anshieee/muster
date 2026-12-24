package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
)

// muster #757, the service's half of a create whose answer was lost.

// scriptedDriver answers each create with what answer says.
type scriptedDriver struct {
	stub.Driver
	answer func() (fleet.Session, error)
}

func (d *scriptedDriver) Create(_ context.Context, _ fleet.Request, _ string, spec fleet.SessionSpec) (fleet.Session, error) {
	s, err := d.answer()
	s.Cwd = spec.Cwd
	return s, err
}

func (d *scriptedDriver) State(context.Context, fleet.Request, fleet.SessionRef) (fleet.SessionState, error) {
	return fleet.InferredState(fleet.StatusIdle, "test", nil), nil
}

func postRetryCreate(t *testing.T, srv *httptest.Server, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/testbox/sessions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Idempotency-Key", "k-757")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp, readWhole(t, resp)
}

func TestAnUnknownStartAnswersRetryable(t *testing.T) {
	srv := createServer(t, &scriptedDriver{Driver: stub.Driver{DeadlineMs: 2000}, answer: func() (fleet.Session, error) {
		return fleet.Session{}, &fleet.Error{
			Kind: fleet.ErrorUnreachable, Reason: fleet.ReasonCreateOutcomeUnknown,
			Message: "create: not known", Machine: "testbox", Retryable: true,
			RetryAfter: 12500 * time.Millisecond,
		}
	}})
	resp, body := postRetryCreate(t, srv, `{"cwd":"/tmp","name":"s1"}`)
	var env fleet.ErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode: %v; body %q", err, body)
	}
	if resp.StatusCode != http.StatusGatewayTimeout || env.Error.Kind != fleet.ErrorUnreachable ||
		env.Error.Reason != fleet.ReasonCreateOutcomeUnknown || !env.Error.Retryable {
		t.Errorf("answer = %d %+v, want a retryable 504 with its reason", resp.StatusCode, env.Error)
	}
	if got := resp.Header.Get("Retry-After"); got != "13" {
		t.Errorf("Retry-After = %q, want 13", got)
	}
}

// adoptedServer answers one adopted create of session s1, whose first create
// asked at firstAsked.
func adoptedServer(t *testing.T, svc *Service, firstAsked time.Time, labels map[string]string) *httptest.Server {
	t.Helper()
	started := fleet.Timestamp(firstAsked.Add(time.Second).Truncate(time.Second))
	d := &scriptedDriver{Driver: stub.Driver{DeadlineMs: 2000}, answer: func() (fleet.Session, error) {
		return fleet.Session{
			SessionRef: fleet.SessionRef{Machine: "testbox", ID: "s1", Name: "s1"},
			StartedAt:  &started, Replayed: true,
			Adopted: &fleet.Adoption{FirstAsked: firstAsked, Labels: labels},
		}, nil
	}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Principals: []Principal{
		{Name: "worker", Token: "tok", Grants: []Grant{GrantRead, GrantCreate, GrantSend}},
	}}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAnAdoptedCreateDoesNotInheritAnEarlierRun(t *testing.T) {
	svc := New("testbox")
	earlier := time.Now().Add(-time.Hour)
	// What an earlier session of the same name left, with neither a start nor a
	// create time: the sighting test alone would read it as this session's.
	svc.history.mu.Lock()
	svc.history.seen[labelKey{"stub", "s1"}] = &seenRecord{
		Runtime: "stub", ID: "s1", Name: "s1", FirstSeen: earlier, LastSeen: earlier,
		SetModel: "an-earlier-model", OpenedBy: &fleet.Opener{Kind: "principal", ID: "somebody"},
		Parent: &fleet.ParentSession{ID: "an-earlier-parent"},
	}
	svc.history.mu.Unlock()
	svc.labels.mu.Lock()
	svc.labels.recs[labelKey{"stub", "s1"}] = &labelRecord{
		Runtime: "stub", ID: "s1", Labels: map[string]string{"job": "earlier"}, UpdatedAt: earlier,
	}
	svc.labels.mu.Unlock()

	srv := adoptedServer(t, svc, time.Now(), nil)
	resp, body := postRetryCreate(t, srv, `{"cwd":"/tmp","name":"s1"}`)
	var got fleet.Session
	if err := json.Unmarshal(body, &got); err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("answer = %d %q: %v", resp.StatusCode, body, err)
	}
	if got.Model != "" || got.OpenedBy != nil || got.Parent != nil || len(got.Labels) != 0 {
		t.Errorf("model %q, openedBy %+v, parent %+v, labels %v: want none of the earlier session's",
			got.Model, got.OpenedBy, got.Parent, got.Labels)
	}
}

func TestAnAdoptedCreateKeepsItsFirstLabels(t *testing.T) {
	svc := New("testbox")
	srv := adoptedServer(t, svc, time.Now(), map[string]string{"job": "first"})
	_, body := postRetryCreate(t, srv, `{"cwd":"/tmp","name":"s1","labels":{"job":"the repeat"}}`)
	var got fleet.Session
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode: %v; body %q", err, body)
	}
	if got.Labels["job"] != "first" || len(got.Labels) != 1 {
		t.Errorf("labels = %v, want the first create's", got.Labels)
	}
}

// A repeat that could not yet settle an earlier call asked the runtime for
// nothing and leaves no audit record; the call whose answer was lost keeps its.
func TestARepeatThatAskedNothingLeavesNoInputRecord(t *testing.T) {
	calls := 0
	svc := New("testbox")
	d := &scriptedDriver{Driver: stub.Driver{DeadlineMs: 2000}, answer: func() (fleet.Session, error) {
		calls++
		return fleet.Session{}, &fleet.Error{
			Kind: fleet.ErrorUnreachable, Reason: fleet.ReasonCreateOutcomeUnknown,
			Message: "create: not known", Retryable: true, AskedNothing: calls > 1,
		}
	}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Principals: []Principal{
		{Name: "worker", Token: "tok", Grants: []Grant{GrantRead, GrantCreate, GrantSend}},
	}}))
	t.Cleanup(srv.Close)
	for range 3 {
		postRetryCreate(t, srv, `{"cwd":"/tmp","name":"s1","prompt":"do the thing"}`)
	}
	records := svc.inputAudit.query(inputAuditQuery{}).Records
	if len(records) != 1 || records[0].Outcome != inputOutcomeError {
		t.Errorf("records = %+v, want the first call's alone, outcome error", records)
	}
}

// The first answer of a create is lost, the caller repeats too early, then
// repeats again and the prompt is delivered. The early repeat asked nothing of
// the runtime, so the delivery still takes the first proof's decision: it is the
// person's own turn, not a spent proof.
func TestAnEarlyRepeatDoesNotSpendThePersonsDecision(t *testing.T) {
	iss := newProofIssuer(t)
	calls := 0
	d := &scriptedDriver{Driver: stub.Driver{DeadlineMs: 2000}, answer: func() (fleet.Session, error) {
		calls++
		if calls < 3 {
			return fleet.Session{}, &fleet.Error{
				Kind: fleet.ErrorUnreachable, Reason: fleet.ReasonCreateOutcomeUnknown,
				Message: "create: not known", Retryable: true, AskedNothing: calls == 2,
			}
		}
		return fleet.Session{SessionRef: fleet.SessionRef{Machine: "owner", ID: "s1", Name: "s1"}}, nil
	}}
	svc := New("owner")
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "creator", Token: "creator-token", Grants: []Grant{GrantCreate, GrantRead}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)

	prompt, key := "signed once", "early-key"
	proof := proofHeader(iss.mint(t, proofFor{aud: "owner", target: key, verb: "create", text: prompt, id: "early-1"}))
	for range 3 {
		postCreateProof(t, srv, "owner", "creator-token", key, proof, createPromptBody(prompt))
	}
	var delivered []InputRecord
	records := recordsForPrompt(t, srv, "owner", "auditor-token", prompt)
	for _, r := range records {
		if r.Session == "s1" {
			delivered = append(delivered, r)
		}
	}
	if len(records) != 2 || len(delivered) != 1 {
		t.Fatalf("records = %+v, want the lost call's and the delivery's", records)
	}
	if r := delivered[0]; !r.HumanRelay || r.Via != inputViaProof || r.ProofRefused != "" {
		t.Errorf("delivery recorded as %+v, want the person's own turn", r)
	}
}

// Two sends of one signed create overlap, the second reaches the driver first and
// its answer is lost, and the first only waits. The first holds the key's record
// and its decision: both stay, for the call that does deliver.
func TestAFirstCallThatWasOvertakenKeepsTheDecision(t *testing.T) {
	st := newInputAuditStore()
	hash := textSHA256("signed once")
	claim := func(judge func() proofDecision) createClaim {
		return st.claimCreate("owner", "k", hash, "header", time.Now(),
			InputRecord{Machine: "owner", SHA256: hash}, judge)
	}
	spent := func() proofDecision { return proofDecision{Refused: humanproof.CodeReplayed} }
	first := claim(func() proofDecision { return proofDecision{Valid: true} })
	second := claim(spent)
	st.dropClaim(first)
	st.settleCreate(second, "", inputOutcomeError, false)
	third := claim(spent)
	st.settleCreate(third, "s1", inputOutcomePending, false)

	r := st.byID[third.id]
	if r == nil || !r.HumanRelay || r.Via != inputViaProof || r.ProofRefused != "" {
		t.Errorf("delivery recorded as %+v, want the person's own turn", r)
	}
}
