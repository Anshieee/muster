package service

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/humanproof"
)

// muster #639: a session's runtime connects the messaging tool as soon as it is
// up, which can be before its session has an id and before this service is
// ready, and it never tries a failed connection again.

const (
	rpcInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`
	rpcToolsList  = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
)

func TestMessagingTool_ATokenNotYetBoundGetsTheHandshakeAndNothingElse(t *testing.T) {
	one, _ := chatPair(t, false)
	one.join(t, "bob")
	p, err := one.store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	token := readTokenFile(t, p.Path())

	for _, body := range []string{rpcInitialize, rpcToolsList} {
		if code, out := one.rpc(t, token, body, nil); code != http.StatusOK || out["result"] == nil {
			t.Fatalf("%s = %d %v, want an answer", body, code, out)
		}
	}
	got := one.tool(t, token, "send_message", map[string]any{"session": "bob", "text": "hi"})
	if !got.isError || got.Kind != fleet.ErrorUnreachable {
		t.Fatalf("a send before the session is bound = %+v, want a refusal to try again", got)
	}
	if n := len(one.d.got("bob")); n != 0 {
		t.Fatalf("%d messages were delivered by a token that names no session", n)
	}
	for _, path := range []string{"/v1/sessions", "/v1/whoami"} {
		if code, _ := labelCall(t, http.MethodGet, one.srv.URL+path, token, nil, nil); code != http.StatusUnauthorized {
			t.Errorf("GET %s with an unbound token = %d, want 401", path, code)
		}
	}

	one.d.put("alice")
	if err := p.Bind("alice"); err != nil {
		t.Fatal(err)
	}
	if got := one.tool(t, token, "send_message", map[string]any{"session": "bob", "text": "hi"}); got.isError {
		t.Fatalf("the same token after the bind = %+v", got)
	}

	// A token whose create failed is nobody's.
	dropped, err := one.store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	gone := readTokenFile(t, dropped.Path())
	dropped.Drop()
	if code, _ := one.rpc(t, gone, rpcInitialize, nil); code != http.StatusUnauthorized {
		t.Errorf("a dropped token = %d, want 401", code)
	}
}

func TestMessagingTool_BeforeTheServiceIsReadyOnlyTheHandshakeIsAnswered(t *testing.T) {
	one, _ := chatPair(t, false)
	bound := one.join(t, "alice")
	p, err := one.store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	unbound := readTokenFile(t, p.Path())
	early := httptest.NewServer(one.svc.StartupHandler())
	t.Cleanup(early.Close)

	do := func(method, path, token, body string) (int, error) {
		req, err := http.NewRequest(method, early.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		return resp.StatusCode, nil
	}
	for _, token := range []string{bound, unbound} {
		for _, body := range []string{rpcInitialize, rpcToolsList} {
			if code, err := do(http.MethodPost, MCPPath, token, body); code != http.StatusOK {
				t.Errorf("%s = %d %v, want 200", body, code, err)
			}
		}
	}
	if code, err := do(http.MethodGet, MCPPath, bound, ""); code != http.StatusMethodNotAllowed {
		t.Errorf("GET the endpoint = %d %v, want 405", code, err)
	}
	// Anything else must read as "not up yet": a status would read as some other
	// service on the address to whatever is waiting for this one.
	for name, req := range map[string][3]string{
		"health":        {http.MethodGet, "/v1/health", "op-token"},
		"sessions":      {http.MethodGet, "/v1/sessions", bound},
		"an operator":   {http.MethodPost, MCPPath, "op-token"},
		"no credential": {http.MethodPost, MCPPath, ""},
	} {
		if code, err := do(req[0], req[1], req[2], rpcInitialize); err == nil {
			t.Errorf("%s was answered %d, want the connection dropped", name, code)
		}
	}
}

func TestSessionRate_CountsAWindowAndGivesBackWhatDidNotArrive(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	r := &sessionRate{now: func() time.Time { return now }}
	for i := 0; i < sessionMessagesPerHour; i++ {
		release, ok := r.reserve("a")
		if !ok {
			t.Fatalf("message %d was refused", i+1)
		}
		if i == 0 {
			release()
		}
		now = now.Add(time.Second)
	}
	if _, ok := r.reserve("a"); !ok {
		t.Fatal("a released message stayed counted")
	}
	if _, ok := r.reserve("a"); ok {
		t.Fatal("a message over the bound was let through")
	}
	if _, ok := r.reserve("b"); !ok {
		t.Fatal("another session shares the count")
	}
	now = now.Add(sessionRateWindow)
	if _, ok := r.reserve("a"); !ok {
		t.Fatal("the window never empties")
	}
	if len(r.seen) != 1 {
		t.Errorf("%d sessions are still remembered, want the one just counted", len(r.seen))
	}
}

func TestSessionRate_ASessionTakesOnlySoManyMessagesFromSessions(t *testing.T) {
	one, two := chatPair(t, false)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	carol := two.join(t, "carol")

	// A refused message is not counted.
	one.d.setMode("bob", "refused")
	for i := 0; i < 3; i++ {
		one.send(t, alice, one, "bob", "refused")
	}
	one.d.setMode("bob", "")

	// Sessions of this machine and of a peer count against the one receiver.
	for i := 0; i < sessionMessagesPerHour-1; i++ {
		if got := one.send(t, alice, one, "bob", "hi"); got.isError {
			t.Fatalf("message %d = %+v", i+1, got)
		}
	}
	if got := two.send(t, carol, one, "bob", "hi from a peer"); got.isError {
		t.Fatalf("the peer's message within the bound = %+v", got)
	}
	for name, got := range map[string]toolAnswer{
		"a local session":  one.send(t, alice, one, "bob", "over"),
		"a peer's session": two.send(t, carol, one, "bob", "over"),
	} {
		if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "within the last hour") {
			t.Errorf("%s over the bound = %+v, want refused with the reason", name, got)
		}
	}
	if n := len(one.d.got("bob")); n != sessionMessagesPerHour {
		t.Errorf("%d messages arrived, want %d", n, sessionMessagesPerHour)
	}
	// What is not from a session is not bounded.
	one.op(t, http.MethodPost, "/v1/machines/one/sessions/bob/input", map[string]any{"text": "from the operator", "submit": true})
	if n := len(one.d.got("bob")); n != sessionMessagesPerHour+1 {
		t.Errorf("the operator's message did not arrive: %d", n)
	}
	// A send that is held arrives later, so it is counted when it is taken.
	one.join(t, "dan")
	one.d.setMode("dan", "busy")
	if got := one.send(t, alice, one, "dan", "later"); got.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("a send to a busy session = %+v", got)
	}
	one.svc.sessionRate.mu.Lock()
	defer one.svc.sessionRate.mu.Unlock()
	if n := len(one.svc.sessionRate.seen[one.svc.sessionRateKey("fake", "dan")]); n != 1 {
		t.Errorf("a held send is counted %d times, want 1", n)
	}
}

// overTheBound fills bob's hour from alice, on bob's own machine.
func overTheBound(t *testing.T, one *chatMachine, alice string) {
	t.Helper()
	for i := 0; i < sessionMessagesPerHour; i++ {
		if got := one.send(t, alice, one, "bob", "hi"); got.isError || got.Outcome == fleet.OutcomeRefused {
			t.Fatalf("message %d = %+v", i+1, got)
		}
	}
	if got := one.send(t, alice, one, "bob", "over"); got.Outcome != fleet.OutcomeRefused {
		t.Fatalf("the bound is not reached: %+v", got)
	}
}

// Who the bound does not count, each on its own: every case here is exempt for
// that one reason and would be refused without it.
func TestSessionRate_WhoIsNotCounted(t *testing.T) {
	bobsInput := "/v1/machines/one/sessions/bob/input"

	t.Run("a caller that is not a session", func(t *testing.T) {
		// No human-relay grant: only not being a session exempts it.
		one, _ := chatPair(t, false, func(c, _ *Config) {
			c.Principals = append(c.Principals, Principal{Name: "bot", Token: "bot-token", Grants: []Grant{GrantRead, GrantSend}})
		})
		alice := one.join(t, "alice")
		one.join(t, "bob")
		overTheBound(t, one, alice)
		code, raw := labelCall(t, http.MethodPost, one.srv.URL+bobsInput, "bot-token",
			map[string]any{"text": "from a bot", "submit": true}, nil)
		if code != http.StatusOK || strings.Contains(string(raw), "within the last hour") {
			t.Fatalf("a service's send = %d %s", code, raw)
		}
		if n := len(one.d.got("bob")); n != sessionMessagesPerHour+1 {
			t.Errorf("%d messages arrived, want the service's one too", n)
		}
	})

	t.Run("a human relay", func(t *testing.T) {
		// The peer holds the human-relay grant, so what one of its sessions
		// sends is a person's: a session, relayed, and still not counted.
		one, two := chatPair(t, false, func(c, _ *Config) {
			c.Principals[0].Grants = append(c.Principals[0].Grants, GrantHumanRelay)
		})
		alice := one.join(t, "alice")
		one.join(t, "bob")
		carol := two.join(t, "carol")
		overTheBound(t, one, alice)
		if got := two.send(t, carol, one, "bob", "a person said"); got.isError || got.Outcome == fleet.OutcomeRefused {
			t.Fatalf("a human relay's send = %+v", got)
		}
	})

	t.Run("a proven person", func(t *testing.T) {
		iss := newProofIssuer(t)
		keys := filepath.Join(t.TempDir(), "keys.json")
		iss.keyList(t, keys)
		one, _ := chatPair(t, false)
		one.svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
		alice := one.join(t, "alice")
		one.join(t, "bob")
		overTheBound(t, one, alice)
		text := "a person typed this"
		proof := iss.mint(t, proofFor{aud: "one", target: "bob", text: text, id: "hp-rate"})
		code, raw := labelCall(t, http.MethodPost, one.srv.URL+bobsInput, alice,
			map[string]any{"text": text, "submit": true}, proofHeader(proof))
		if code != http.StatusOK || strings.Contains(string(raw), "within the last hour") {
			t.Fatalf("a proven person's send = %d %s", code, raw)
		}
		if n := len(one.d.got("bob")); n != sessionMessagesPerHour+1 {
			t.Errorf("%d messages arrived, want the person's one too", n)
		}
	})

	t.Run("text that is not submitted", func(t *testing.T) {
		one, _ := chatPair(t, false)
		alice := one.join(t, "alice")
		one.join(t, "bob")
		for i := 0; i < 3; i++ {
			code, raw := labelCall(t, http.MethodPost, one.srv.URL+bobsInput, alice,
				map[string]any{"text": "a draft", "submit": false}, nil)
			if code != http.StatusOK {
				t.Fatalf("an unsubmitted send = %d %s", code, raw)
			}
		}
		// The whole hour is still there.
		overTheBound(t, one, alice)
	})

	t.Run("a relaying machine", func(t *testing.T) {
		// The machine that owns the receiver counts; the one passing it on
		// keeps no count, or a message would be counted twice and against a
		// session that is not its own.
		one, two := chatPair(t, false)
		one.join(t, "bob")
		carol := two.join(t, "carol")
		if got := two.send(t, carol, one, "bob", "hi"); got.isError {
			t.Fatalf("send = %+v", got)
		}
		two.svc.sessionRate.mu.Lock()
		defer two.svc.sessionRate.mu.Unlock()
		if n := len(two.svc.sessionRate.seen); n != 0 {
			t.Errorf("the relaying machine counted: %v", two.svc.sessionRate.seen)
		}
	})
}

// The handler bound before the service is ready, and the handshake an unbound
// token gets after, are for this machine only: a request naming any other host
// (a rebound name) is refused.
func TestMessagingTool_TheEarlyHandshakeIsLoopbackOnly(t *testing.T) {
	one, _ := chatPair(t, false)
	p, err := one.store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	unbound := readTokenFile(t, p.Path())
	early := httptest.NewServer(one.svc.StartupHandler())
	t.Cleanup(early.Close)

	for name, url := range map[string]string{"before the service is ready": early.URL, "once it is": one.srv.URL} {
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			if method == http.MethodGet && url == one.srv.URL {
				continue // the ready service's GET is the mux's own 405
			}
			req, err := http.NewRequest(method, url+MCPPath, strings.NewReader(rpcInitialize))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "rebound.example"
			req.Header.Set("Authorization", "Bearer "+unbound)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s: %s: %v", name, method, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s: %s naming another host = %d, want 403", name, method, resp.StatusCode)
			}
		}
	}
}
