package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/service"
)

// muster #742: `muster human-proof trust|untrust|list`.

type trustRig struct {
	t      *testing.T
	dir    string
	cfg    string
	state  string
	keys   string
	priv   ed25519.PrivateKey
	issuer string
}

func newTrustRig(t *testing.T, extra map[string]any) *trustRig {
	t.Helper()
	dir := t.TempDir()
	r := &trustRig{t: t, dir: dir, cfg: filepath.Join(dir, "fleet.json"), state: t.TempDir(), keys: filepath.Join(dir, "issuer-keys.json")}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r.priv, r.issuer = priv, humanproof.Fingerprint(pub)
	spki := append([]byte{0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00}, pub...)
	raw, _ := json.Marshal(map[string]any{"v": 1, "keys": []map[string]string{{
		"alg": "ed25519", "publicKey": base64.RawURLEncoding.EncodeToString(spki)}}})
	r.write(r.keys, string(raw))

	doc := rlDoc(
		rlPrincipal("viewer", "tok-viewer", "send"),
		rlPrincipal("auditor", "tok-auditor", "read"),
	)
	// A number that does not survive a float64 round trip: the rewrite must
	// leave the settings it was not asked about alone.
	doc["maxInputBytes"] = json.Number("1000000")
	for k, v := range extra {
		doc[k] = v
	}
	putCfg(t, r.cfg, doc)
	return r
}

func (r *trustRig) write(path, body string) {
	r.t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *trustRig) read() []byte {
	r.t.Helper()
	raw, err := os.ReadFile(r.cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	return raw
}

func (r *trustRig) doc() map[string]any {
	r.t.Helper()
	var d map[string]any
	if err := json.Unmarshal(r.read(), &d); err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *trustRig) backups() int {
	r.t.Helper()
	m, err := filepath.Glob(r.cfg + ".*.bak*")
	if err != nil {
		r.t.Fatal(err)
	}
	return len(m)
}

func (r *trustRig) run(args ...string) (string, error) {
	r.t.Helper()
	env := map[string]string{"FLEET_CONFIG": r.cfg, "FLEET_STATE_DIR": r.state}
	var out bytes.Buffer
	handled, err := runHumanProof(append([]string{"human-proof"}, args...), func(k string) string { return env[k] }, &out)
	if !handled {
		r.t.Fatalf("human-proof %v was not handled", args)
	}
	return out.String(), err
}

func (r *trustRig) mustRun(args ...string) string {
	r.t.Helper()
	out, err := r.run(args...)
	if err != nil {
		r.t.Fatalf("human-proof %v: %v", args, err)
	}
	return out
}

// trustSink accepts every send, so the input route reaches the audit record.
type trustSink struct{ stub.Driver }

func (*trustSink) Send(context.Context, fleet.Request, fleet.SessionRef, string, driver.SendOptions) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

// sendSigned starts a service from the config file as it is now, the way a
// restart does, sends one signed input and returns its audit record.
func (r *trustRig) sendSigned(text string) service.InputRecord {
	r.t.Helper()
	cfg, err := loadConfig(r.cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	principals, err := cfg.principals()
	if err != nil {
		r.t.Fatal(err)
	}
	svc := service.New("test-machine")
	if err := svc.RegisterLocalDriver("stub", &trustSink{Driver: stub.Driver{DeadlineMs: 500}}); err != nil {
		r.t.Fatal(err)
	}
	configureHumanProof(svc, cfg)
	srv := httptest.NewServer(service.NewMux(svc, service.Config{AllowLocalMutations: true, Principals: principals}))
	defer srv.Close()

	now := time.Now()
	sum := sha256.Sum256([]byte(text))
	claims, _ := json.Marshal(map[string]any{
		"v": 1, "typ": "human-proof", "iss": r.issuer, "person": "u-1", "app": "viewer", "sid": "ses_1",
		"aud": "test-machine", "target": "s1", "verb": "input", "bodyHash": humanproof.BodyHash(text),
		"iat": now.UnixMilli(), "exp": now.Add(30 * time.Second).UnixMilli(), "id": "p-" + text,
	})
	head := base64.RawURLEncoding.EncodeToString(claims)
	proof := head + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(r.priv, []byte(head)))

	call := func(method, u, token, header, body string) []byte {
		req, err := http.NewRequest(method, srv.URL+u, strings.NewReader(body))
		if err != nil {
			r.t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if header != "" {
			req.Header.Set("Fleet-Human-Proof", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			r.t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			r.t.Fatalf("%s %s: %d %s", method, u, resp.StatusCode, raw)
		}
		return raw
	}
	body, _ := json.Marshal(map[string]any{"text": text})
	call(http.MethodPost, "/v1/machines/test-machine/sessions/s1/input", "tok-viewer", proof, string(body))
	var page service.InputAuditPage
	raw := call(http.MethodGet, "/v1/machines/test-machine/input-audit?sha256="+hex.EncodeToString(sum[:]), "tok-auditor", "", "")
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Records) != 1 {
		r.t.Fatalf("audit page = %s (%v), want one record", raw, err)
	}
	return page.Records[0]
}

// The done-when of #742: on a config with no humanProof block, the command and
// the restart it asks for make a valid proof arrive as via "proof", and the
// doctor row passes; a second run changes nothing.
func TestHumanProofTrust_AProofArrivesAfterTheRestart(t *testing.T) {
	r := newTrustRig(t, nil)
	if rec := r.sendSigned("before"); rec.Via != "" {
		t.Fatalf("before trusting, via = %q", rec.Via)
	}
	before := r.doc()

	out := r.mustRun("trust", r.keys)
	for _, want := range []string{"trusted " + r.keys, "1 key(s)", "backup:", "restart needed"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if rec := r.sendSigned("after"); rec.Via != "proof" || rec.Person != "u-1" || !rec.HumanRelay {
		t.Errorf("after trust and restart, record = %+v, want via proof", rec)
	}
	cfg, err := loadConfig(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	rows := checkHumanProof(cfg.HumanProof.Trust)
	if len(rows) != 1 || rows[0].Status != statusPass {
		t.Errorf("doctor rows = %+v", rows)
	}

	// Nothing else moved: humanRelay, the grants and every other key.
	after := r.doc()
	delete(after, "humanProof")
	if !reflect.DeepEqual(before, after) {
		t.Errorf("other settings changed:\nbefore %v\nafter  %v", before, after)
	}
	if !strings.Contains(string(r.read()), `"maxInputBytes": 1000000`) {
		t.Errorf("a number was reformatted:\n%s", r.read())
	}

	written, backups := r.read(), r.backups()
	if backups != 1 {
		t.Errorf("%d backups after one change", backups)
	}
	if out := r.mustRun("trust", r.keys); !strings.Contains(out, "no change") {
		t.Errorf("second run: %s", out)
	}
	if !bytes.Equal(written, r.read()) || r.backups() != backups {
		t.Error("a second run changed something")
	}
}

func TestHumanProofTrust_RefusesAListThatTrustsNothing(t *testing.T) {
	r := newTrustRig(t, nil)
	write := func(name, body string) string {
		p := filepath.Join(r.dir, name)
		r.write(p, body)
		return p
	}
	original := r.read()
	for name, tc := range map[string]struct{ path, want string }{
		// The system words the reason, and words it differently on Windows.
		"missing":         {filepath.Join(r.dir, "nope.json"), "nope.json: "},
		"a directory":     {r.dir, "not a regular file"},
		"no keys":         {write("empty.json", `{"v":1,"keys":[]}`), "no usable Ed25519 key"},
		"not a key list":  {write("junk.json", `hello`), "no usable Ed25519 key"},
		"a relative path": {"issuer-keys.json", "not an absolute path"},
		"too large":       {write("big.json", strings.Repeat(" ", maxKeyListBytes+1)), "larger than"},
	} {
		_, err := r.run("trust", tc.path)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
		if !bytes.Equal(original, r.read()) || r.backups() != 0 {
			t.Fatalf("%s: the config was touched", name)
		}
	}
}

func TestHumanProofUntrust(t *testing.T) {
	r := newTrustRig(t, nil)
	second := filepath.Join(r.dir, "second.json")
	raw, _ := os.ReadFile(r.keys)
	r.write(second, string(raw))
	r.mustRun("trust", r.keys)
	r.mustRun("trust", second)

	trust := func() []string {
		cfg, err := loadConfig(r.cfg)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.HumanProof == nil {
			return nil
		}
		return cfg.HumanProof.Trust
	}
	// The file may be gone: removing its entry is the repair.
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	if out := r.mustRun("list"); !strings.Contains(out, r.keys+"  1 key(s)") || !strings.Contains(out, second+"  0 keys, cannot be read") {
		t.Errorf("list:\n%s", out)
	}
	r.mustRun("untrust", second)
	if got := trust(); !reflect.DeepEqual(got, []string{r.keys}) {
		t.Fatalf("trust = %v", got)
	}
	written := r.read()
	if out := r.mustRun("untrust", second); !strings.Contains(out, "no change") || !bytes.Equal(written, r.read()) {
		t.Errorf("untrusting what is not listed: %s", out)
	}
	// The last list takes the block with it, so the file still loads.
	r.mustRun("untrust", r.keys)
	if _, ok := r.doc()["humanProof"]; ok || trust() != nil {
		t.Errorf("the block is left behind: %s", r.read())
	}
	if out := r.mustRun("list"); !strings.Contains(out, "no key list is trusted") {
		t.Errorf("list: %s", out)
	}
}

func TestHumanProofUntrust_RefusesTheLastListThatSomethingNeeds(t *testing.T) {
	keys := filepath.Join(t.TempDir(), "k.json")
	for name, extra := range map[string]map[string]any{
		"people": {"humanProof": map[string]any{"trust": []any{keys}, "people": filepath.Join(t.TempDir(), "p.json")}},
		"proof-only": {"humanProof": map[string]any{"trust": []any{keys}},
			"humanRelay": humanRelayModeProofOnly},
	} {
		r := newTrustRig(t, extra)
		original := r.read()
		if _, err := r.run("untrust", keys); err == nil || !strings.Contains(err.Error(), "last trusted list") {
			t.Errorf("%s: err = %v", name, err)
		}
		if !bytes.Equal(original, r.read()) || r.backups() != 0 {
			t.Errorf("%s: the config was touched", name)
		}
	}
}

// The loader reads keys without regard to case, so the command must too: a
// second block beside the first would drop an entry.
func TestHumanProofTrust_KeepsEntriesUnderAnotherSpelling(t *testing.T) {
	old := filepath.Join(t.TempDir(), "old.json")
	r := newTrustRig(t, map[string]any{"HumanProof": map[string]any{"Trust": []any{old}}})
	r.mustRun("trust", r.keys)
	cfg, err := loadConfig(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HumanProof == nil || !reflect.DeepEqual(cfg.HumanProof.Trust, []string{old, r.keys}) {
		t.Errorf("trust = %+v\n%s", cfg.HumanProof, r.read())
	}
}

// The restart line follows what the running service recorded, and never says a
// change is applied without that record.
func TestHumanProofTrust_SaysWhetherTheServiceHasIt(t *testing.T) {
	r := newTrustRig(t, nil)
	record := func(st reloadStatus) {
		if err := writeJSONAtomic(filepath.Join(r.state, reloadStatusFile), st); err != nil {
			t.Fatal(err)
		}
	}
	record(reloadStatus{AppliedHash: contentHash(r.read())})
	if out := r.mustRun("trust", r.keys); !strings.Contains(out, "restart needed") {
		t.Errorf("after a write the service has the old list:\n%s", out)
	}
	record(reloadStatus{AppliedHash: "old", RefusedHash: contentHash(r.read()), Error: "a restart would fail: why"})
	if out := r.mustRun("trust", r.keys); !strings.Contains(out, "restart needed") || !strings.Contains(out, "a restart would fail: why") {
		t.Errorf("a refused file:\n%s", out)
	}
	record(reloadStatus{AppliedHash: contentHash(r.read())})
	if out := r.mustRun("trust", r.keys); !strings.Contains(out, "no restart is needed") {
		t.Errorf("after the restart:\n%s", out)
	}
	if err := os.Remove(filepath.Join(r.state, reloadStatusFile)); err != nil {
		t.Fatal(err)
	}
	if out := r.mustRun("trust", r.keys); !strings.Contains(out, "cannot tell") {
		t.Errorf("with no record:\n%s", out)
	}
}

func TestHumanProofCommand_Usage(t *testing.T) {
	r := newTrustRig(t, nil)
	for _, args := range [][]string{{}, {"trust"}, {"list", "extra"}, {"bogus"}, {"trust", r.keys, "--force"}} {
		if _, err := r.run(args...); err == nil {
			t.Errorf("%v: accepted", args)
		}
	}
	if out := r.mustRun("-h"); !strings.Contains(out, "untrust") {
		t.Errorf("help: %s", out)
	}
	if handled, _ := runHumanProof([]string{"principal"}, os.Getenv, io.Discard); handled {
		t.Error("claimed another subcommand")
	}
	if !strings.Contains(usageTop(), "human-proof") {
		t.Error("usageTop does not name the command")
	}
}
