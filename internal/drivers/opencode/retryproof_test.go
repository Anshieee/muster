package opencode

import (
	"context"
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

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/service"
)

// muster #738: a send whose proof had lapsed went out as nobody's. While it is
// still unanswered, the person's own send with a valid proof is handed over
// too; a further lapsed retry is not.
func TestSendLedger_ALapsedSendDoesNotStandForThePersons(t *testing.T) {
	lapsed := driver.SendOptions{Submit: true, PersonID: "boss", PersonLapsed: true}
	valid := driver.SendOptions{Submit: true, PersonID: "boss", HumanRelay: true}
	for name, c := range map[string]struct {
		sends  []driver.SendOptions
		posted int
	}{
		"lapsed, then valid":         {[]driver.SendOptions{lapsed, valid}, 2},
		"lapsed, then lapsed":        {[]driver.SendOptions{lapsed, lapsed}, 1},
		"valid, then lapsed":         {[]driver.SendOptions{valid, lapsed}, 1},
		"lapsed, valid, then lapsed": {[]driver.SendOptions{lapsed, valid, lapsed}, 2},
	} {
		f := newFakeServer(t)
		d := newTestDriver(t, f)
		ref := createOne(t, d, "/work/x", "k1")
		f.mu.Lock()
		f.promptDrop = true
		f.mu.Unlock()
		for _, opts := range c.sends {
			_, _ = d.Send(context.Background(), fleet.RequestFrom(fleet.Caller{}), ref, "please continue", opts)
		}
		if n := len(f.promptsSnapshot()); n != c.posted {
			t.Errorf("%s: the runtime was handed the message %d times, want %d", name, n, c.posted)
		}
	}
}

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
