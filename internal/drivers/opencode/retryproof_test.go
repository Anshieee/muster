package opencode

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/service"
)

// muster #738: a client that holds the human-relay grant and also forwards a
// proof repeats one request after a lost answer. Its proof is spent by then; the
// message is still handed over once.
func TestRecordSender_ARetryWithASpentProofPostsOnce(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	spki := []byte{0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00}
	fp := humanproof.Fingerprint(pub)
	raw, _ := json.Marshal(map[string]any{"v": 1, "keys": []map[string]string{{"fingerprint": fp, "alg": "ed25519",
		"publicKey": base64.RawURLEncoding.EncodeToString(append(spki, pub...))}}})
	keys := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(keys, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k1")
	f.mu.Lock()
	f.promptDrop = true
	f.mu.Unlock()
	svc := service.New("testbox")
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	if err := svc.RegisterLocalDriver("opencode", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{AllowLocalMutations: true, Principals: []service.Principal{
		{Name: "viewer", Token: "tok", Grants: []service.Grant{service.GrantRead, service.GrantSend, service.GrantHumanRelay}}}}))
	defer srv.Close()
	text := "please continue"
	now := time.Now()
	claims, _ := json.Marshal(map[string]any{"v": 1, "typ": "human-proof", "iss": fp, "person": "u-1", "app": "viewer",
		"sid": "s", "aud": "testbox", "target": ref.ID, "verb": "input", "bodyHash": humanproof.BodyHash(text),
		"iat": now.UnixMilli(), "exp": now.Add(30 * time.Second).UnixMilli(), "id": "p1"})
	head := base64.RawURLEncoding.EncodeToString(claims)
	proof := head + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(head)))
	for range 2 {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/machines/testbox/sessions/"+url.PathEscape(ref.ID)+"/input",
			strings.NewReader(`{"text":"please continue","submit":true}`))
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Fleet-Human-Proof", proof)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if n := len(f.promptsSnapshot()); n != 1 {
		t.Errorf("the runtime was handed the message %d times", n)
	}
}
