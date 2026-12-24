// Package sendertest runs one caller matrix through the HTTP routes against a
// runtime driver (muster #738), so each runtime's record is judged with the same
// callers: a session credential, a configured service and channel, a token the
// operator said nothing about, and a proven person.
//
// It is imported by tests only.
package sendertest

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
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// Rig is the runtime under test and the one session the callers write into.
type Rig struct {
	Runtime fleet.RuntimeId
	Driver  driver.Driver
	Session string
	// Delivered is called after each send, for a fake runtime that has to be
	// told to store what it was given. May be nil.
	Delivered func()
}

const machine = "testbox"

// KindPerCaller sends one message per kind of caller and checks what each
// entry of the record says sent it.
func KindPerCaller(t *testing.T, rig Rig) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	dir := t.TempDir()
	write := func(name string, v any) string {
		path := filepath.Join(dir, name)
		raw, err := json.Marshal(v)
		must(t, err)
		must(t, os.WriteFile(path, raw, 0o600))
		return path
	}
	spki := []byte{0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00}
	fingerprint := humanproof.Fingerprint(pub)
	keys := write("keys.json", map[string]any{"v": 1, "keys": []map[string]string{{
		"fingerprint": fingerprint, "alg": "ed25519",
		"publicKey": base64.RawURLEncoding.EncodeToString(append(spki, pub...))}}})
	people := write("people.json", map[string]any{"v": 1, "count": 2,
		"people": []humanproof.Person{{ID: "u-1", Name: "Ada Lovelace"}}})

	st, err := state.Open(t.TempDir())
	must(t, err)
	creds, err := sessioncred.Open(st)
	must(t, err)
	pending, err := creds.Mint(rig.Runtime)
	must(t, err)
	must(t, pending.Bind("lead"))
	pending.Keep()
	rawToken, err := os.ReadFile(pending.Path())
	must(t, err)

	svc := service.New(machine)
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	svc.SetPeople(humanproof.NewPeople(people))
	svc.SetSessionCredentials(creds)
	must(t, svc.RegisterLocalDriver(rig.Runtime, rig.Driver))
	all := []service.Grant{service.GrantRead, service.GrantSend, service.GrantRecord}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{AllowLocalMutations: true, Principals: []service.Principal{
		{Name: "bot", Kind: "service", Token: "bot-token", Grants: all},
		{Name: "chat", Kind: "channel", Token: "chat-token", Grants: all},
		{Name: "plain", Token: "plain-token", Grants: all},
	}}))
	t.Cleanup(srv.Close)
	base := srv.URL + "/v1/machines/" + machine + "/sessions/" + url.PathEscape(rig.Session)

	call := func(method, u, token, proof, body string) []byte {
		t.Helper()
		req, err := http.NewRequest(method, u, strings.NewReader(body))
		must(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if proof != "" {
			req.Header.Set("Fleet-Human-Proof", proof)
		}
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, u, resp.StatusCode, raw)
		}
		return raw
	}
	mint := func(text string) string {
		now := time.Now()
		claims, err := json.Marshal(map[string]any{
			"v": 1, "typ": "human-proof", "iss": fingerprint, "person": "u-1", "app": "viewer", "sid": "ses_1",
			"aud": machine, "target": rig.Session, "verb": "input", "bodyHash": humanproof.BodyHash(text),
			"iat": now.UnixMilli(), "exp": now.Add(30 * time.Second).UnixMilli(), "id": "proof-" + text,
		})
		must(t, err)
		head := base64.RawURLEncoding.EncodeToString(claims)
		return head + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(head)))
	}

	for _, c := range []struct {
		token, text string
		proven      bool
	}{
		{strings.TrimSpace(string(rawToken)), "from a session", false},
		{"bot-token", "from a service", false},
		{"chat-token", "from a channel", false},
		{"plain-token", "from a token", false},
		{"plain-token", "from a person", true},
	} {
		proof := ""
		if c.proven {
			proof = mint(c.text)
		}
		body, err := json.Marshal(map[string]any{"text": c.text, "submit": true})
		must(t, err)
		call(http.MethodPost, base+"/input", c.token, proof, string(body))
		if rig.Delivered != nil {
			rig.Delivered()
		}
	}

	var page fleet.RecordPage
	must(t, json.Unmarshal(call(http.MethodGet, base+"/record", "bot-token", "", ""), &page))
	var got []string
	for _, m := range page.Messages {
		if m.Role != fleet.RecordRoleUser {
			continue
		}
		s := "-"
		if m.Sender != nil {
			s = string(m.Sender.Kind) + " " + m.Sender.Name + " " + m.Sender.Session + " " + m.Sender.Person
		}
		got = append(got, s)
	}
	want := []string{"session lead lead ", "service bot  ", "channel chat  ", "unknown   ", "person Ada Lovelace  u-1"}
	if !slices.Equal(got, want) {
		t.Errorf("%s: senders %q, want %q", rig.Runtime, got, want)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
