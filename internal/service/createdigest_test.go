package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #758, the service's half: what a create's body is read as, and what a
// refused second body leaves behind.

func digestOf(t *testing.T, raw string) string {
	t.Helper()
	var body createSessionBody
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	d, err := createBodyDigest(body)
	if err != nil {
		t.Fatalf("digest %s: %v", raw, err)
	}
	return d
}

func TestCreateBodyDigest(t *testing.T) {
	base := `{"cwd":"/w","name":"s","env":{"A":"1","B":"2"},"settings":{"a":1,"b":2}}`
	for name, same := range map[string]string{
		"key order and white space": `{ "settings": {"b": 2, "a": 1}, "env": {"B":"2","A":"1"}, "name":"s", "cwd":"/w" }`,
		"zero values spelled out":   `{"cwd":"/w","name":"s","env":{"A":"1","B":"2"},"settings":{"a":1,"b":2},"prompt":"","trustCwd":false,"labels":{},"consents":[],"posture":null,"remoteControl":null}`,
		"a member nothing reads":    `{"cwd":"/w","name":"s","env":{"A":"1","B":"2"},"settings":{"a":1,"b":2},"unknownMember":true}`,
	} {
		if digestOf(t, same) != digestOf(t, base) {
			t.Errorf("%s: read as another request", name)
		}
	}
	for name, other := range map[string]string{
		"cwd":                 `{"cwd":"/x","name":"s","env":{"A":"1","B":"2"},"settings":{"a":1,"b":2}}`,
		"an env value":        `{"cwd":"/w","name":"s","env":{"A":"1","B":"3"},"settings":{"a":1,"b":2}}`,
		"a setting":           `{"cwd":"/w","name":"s","env":{"A":"1","B":"2"},"settings":{"a":1,"b":3}}`,
		"a prompt":            `{"cwd":"/w","name":"s","env":{"A":"1","B":"2"},"settings":{"a":1,"b":2},"prompt":"go"}`,
		"an agent":            `{"cwd":"/w","name":"s","env":{"A":"1","B":"2"},"settings":{"a":1,"b":2},"agent":"a"}`,
		"remoteControl false": `{"cwd":"/w","name":"s","env":{"A":"1","B":"2"},"settings":{"a":1,"b":2},"remoteControl":false}`,
	} {
		if digestOf(t, other) == digestOf(t, base) {
			t.Errorf("%s: read as the same request", name)
		}
	}
}

// digestDriver records the body digest and the spec each create was handed.
type digestDriver struct {
	confinedDriver
	digests []string
	specs   []fleet.SessionSpec
}

func (d *digestDriver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.digests = append(d.digests, req.BodyDigest)
	d.specs = append(d.specs, spec)
	return d.confinedDriver.Create(ctx, req, key, spec)
}

// The digest is of what the caller sent: this machine's policy rewrites the body
// before the driver sees it, and a policy that changed between a create and its
// exact repeat must not make the repeat another request.
func TestTheDigestDoesNotChangeWithThePolicy(t *testing.T) {
	r := newPolicyRig(t, nil)
	d := &digestDriver{confinedDriver: confinedDriver{carryDriverImpl{Driver: stub.Driver{DeadlineMs: 1000}}}}
	if err := r.svc.RegisterLocalDriver("digest", d); err != nil {
		t.Fatal(err)
	}
	body := `{"runtime":"digest","cwd":"/w"}`
	create := func() {
		t.Helper()
		if code, _, raw := carryCreate(t, r.srv, testToken, "same-key", body); code != http.StatusCreated {
			t.Fatalf("status = %d: %s", code, raw)
		}
	}
	create()
	if err := r.svc.SetCreatePolicy(createpolicy.Policy{sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, workProfile)}); err != nil {
		t.Fatal(err)
	}
	create()
	if len(d.specs) != 2 || d.specs[0].Sandbox != nil || d.specs[1].Sandbox == nil {
		t.Fatalf("setup: the policy did not rewrite the second create: %+v", d.specs)
	}
	if d.digests[0] == "" || d.digests[0] != d.digests[1] {
		t.Errorf("digests = %q, want one and the same", d.digests)
	}
}

func keyReusedAfter(first fleet.Session) func() (fleet.Session, error) {
	calls := 0
	return func() (fleet.Session, error) {
		calls++
		if calls == 1 {
			return first, nil
		}
		return fleet.Session{}, fleet.KeyReusedError("k-757", "testbox")
	}
}

// A refused second body delivered nothing, so it leaves no audit record, whether
// or not the first body carried a prompt.
func TestARefusedSecondBodyLeavesNoInputRecord(t *testing.T) {
	for name, c := range map[string]struct {
		first   string
		records int
	}{
		"the first create carried a prompt": {`{"cwd":"/tmp","name":"s1","prompt":"do the thing"}`, 1},
		"the first create carried none":     {`{"cwd":"/tmp","name":"s1"}`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			svc := New("testbox")
			srv := scriptedServer(t, svc, &scriptedDriver{Driver: stub.Driver{DeadlineMs: 2000},
				answer: keyReusedAfter(fleet.Session{SessionRef: fleet.SessionRef{Machine: "testbox", ID: "s1", Name: "s1"}})})
			postRetryCreate(t, srv, c.first)
			resp, body := postRetryCreate(t, srv, `{"cwd":"/tmp","name":"s1","prompt":"do something else"}`)
			var env fleet.ErrorEnvelope
			if err := json.Unmarshal(body, &env); err != nil {
				t.Fatalf("decode: %v; body %q", err, body)
			}
			if resp.StatusCode != http.StatusConflict || env.Error.Reason != fleet.ReasonIdempotencyKeyReused || env.Error.Retryable {
				t.Errorf("answer = %d %+v, want a 409 with its reason", resp.StatusCode, env.Error)
			}
			records := svc.inputAudit.query(inputAuditQuery{}).Records
			if len(records) != c.records {
				t.Errorf("records = %+v, want %d", records, c.records)
			}
			for _, r := range records {
				if r.SHA256 != textSHA256("do the thing") {
					t.Errorf("a record of the refused text was left: %+v", r)
				}
			}
		})
	}
}

// A second body refused while the key's first create is unsettled does not spend
// that create's decision: its exact retry is still the person's own turn.
func TestARefusedSecondBodyKeepsTheFirstDecision(t *testing.T) {
	st := newInputAuditStore()
	claim := func(text, header string, judge func() proofDecision) createClaim {
		return st.claimCreate("owner", "k", textSHA256(text), header, time.Now(),
			InputRecord{Machine: "owner", SHA256: textSHA256(text)}, judge)
	}
	valid := func() proofDecision { return proofDecision{Valid: true} }
	first := claim("signed once", "header", valid)
	st.settleCreate(first, "", inputOutcomeError, false)
	other := claim("another text", "", func() proofDecision { return proofDecision{} })
	st.refuseClaim(other)
	retry := claim("signed once", "header", func() proofDecision { return proofDecision{Refused: humanproof.CodeReplayed} })
	st.settleCreate(retry, "s1", inputOutcomePending, false)

	if st.byID[other.id] != nil {
		t.Error("the refused call kept a record")
	}
	r := st.byID[retry.id]
	if r == nil || !r.HumanRelay || r.Via != inputViaProof || r.ProofRefused != "" {
		t.Errorf("delivery recorded as %+v, want the person's own turn", r)
	}
}

// scriptedServer serves one scripted driver to one principal.
func scriptedServer(t *testing.T, svc *Service, d *scriptedDriver) *httptest.Server {
	t.Helper()
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Principals: []Principal{
		{Name: "worker", Token: "tok", Grants: []Grant{GrantRead, GrantCreate, GrantSend}},
	}}))
	t.Cleanup(srv.Close)
	return srv
}
