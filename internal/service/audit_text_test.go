package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/peerkey"
)

// muster #759: the session id and the machine name come from the request, and
// the audit lines printed them as they arrived. An id holding a line break put
// the rest of its text on a line of its own, which read like a record the
// service wrote. These tests send each audited request kind through NewMux and
// read everything the request put in the log.

const (
	textAllTok    = "tok-all"
	textNoneTok   = "tok-none"
	textPinnedTok = "tok-pinned"

	// forged is what a session id carries to fake a record: a line break, then
	// text shaped like an audit line, with a terminal escape in it.
	forged = "s1\naudit: actor=\"owner\" verb=close outcome=performed \x1b[31m\r\u2028end"
)

func textServer(t *testing.T) *httptest.Server {
	t.Helper()
	svc := New("testbox")
	if err := svc.RegisterLocalDriver("stub", &recordDriver{
		Driver: stub.Driver{DeadlineMs: 1000}, page: recordPageOf(1),
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Principals: []Principal{
		{Name: "all", Token: textAllTok, Grants: Grants()},
		{Name: "none", Token: textNoneTok},
		{Name: "pinned", Token: textPinnedTok, Grants: Grants(), Scope: ScopeLocal},
	}}))
	t.Cleanup(srv.Close)
	return srv
}

// oneLine returns what one request logged, failing unless it is exactly one
// line, free of raw control characters and no longer than max bytes.
func oneLine(t *testing.T, logged string, max int) string {
	t.Helper()
	if strings.Count(logged, "\n") != 1 || !strings.HasSuffix(logged, "\n") {
		t.Fatalf("want exactly one log line, got:\n%q", logged)
	}
	line := strings.TrimSuffix(logged, "\n")
	for _, r := range line {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			t.Fatalf("raw control character %U in the line: %q", r, line)
		}
	}
	if len(line) > max {
		t.Fatalf("line is %d bytes, over %d: %q", len(line), max, line)
	}
	return line
}

func TestEveryAuditedRequestKindLogsOneLineForAHostileSessionID(t *testing.T) {
	type kind struct {
		name, method, path, token string // {m} and {id} are filled in
	}
	const s = "/v1/machines/{m}/sessions/{id}"
	kinds := []kind{
		// Every mutating verb that names a session.
		{"send", http.MethodPost, s + "/input", textAllTok},
		{"respond", http.MethodPost, s + "/respond", textAllTok},
		{"interrupt", http.MethodPost, s + "/interrupt", textAllTok},
		{"discard", http.MethodPost, s + "/discard", textAllTok},
		{"rename", http.MethodPost, s + "/rename", textAllTok},
		{"keys", http.MethodPost, s + "/keys", textAllTok},
		{"labels", http.MethodPost, s + "/labels", textAllTok},
		{"remote-control", http.MethodPost, s + "/remote-control", textAllTok},
		{"model", http.MethodPost, s + "/model", textAllTok},
		{"effort", http.MethodPost, s + "/effort", textAllTok},
		{"revive", http.MethodPost, s + "/revive", textAllTok},
		{"cancel hold", http.MethodDelete, s + "/holds/h1", textAllTok},
		{"close", http.MethodDelete, s, textAllTok},
		// The reads of a session's content.
		{"turns", http.MethodGet, s + "/turns", textAllTok},
		{"composer", http.MethodGet, s + "/composer", textAllTok},
		{"record", http.MethodGet, s + "/record", textAllTok},
		{"record media", http.MethodGet, s + "/record/media/r1", textAllTok},
		// A refusal for want of a grant, at each gate.
		{"denied send", http.MethodPost, s + "/input", textNoneTok},
		{"denied close", http.MethodDelete, s, textNoneTok},
		{"denied get", http.MethodGet, s, textNoneTok},
		{"denied turns", http.MethodGet, s + "/turns", textNoneTok},
		{"denied composer", http.MethodGet, s + "/composer", textNoneTok},
		{"denied record", http.MethodGet, s + "/record", textNoneTok},
		{"denied record media", http.MethodGet, s + "/record/media/r1", textNoneTok},
		// A relaunch run is named by the same kind of path value.
		{"relaunch cancel", http.MethodDelete, "/v1/runtimes/stub/relaunch/{id}", textAllTok},
		{"denied relaunch cancel", http.MethodDelete, "/v1/runtimes/stub/relaunch/{id}", textNoneTok},
		// The credentials routes.
		{"credentials", http.MethodPut, "/v1/runtimes/{id}/credentials/{id}/api-key", textAllTok},
		{"denied credentials", http.MethodGet, "/v1/runtimes/stub/credentials/p/subscription/login/{id}", textNoneTok},
	}

	// Each id is bounded by what auditIDMax bytes can grow to when escaped, plus
	// the rest of the line.
	const restOfLine = 1000
	ids := []struct {
		name, id string
		max      int
		cut      bool
	}{
		{"line break and escape", forged, restOfLine, false},
		{"over long", forged + strings.Repeat("a", 3000), restOfLine + auditIDMax, true},
		{"over long, all control", strings.Repeat("\x1b\n", 1500), restOfLine + 4*auditIDMax, true},
	}

	srv := textServer(t)
	logs := captureAuditLog(t)
	for _, id := range ids {
		for _, k := range kinds {
			t.Run(k.name+"/"+id.name, func(t *testing.T) {
				path := strings.NewReplacer("{m}", "testbox", "{id}", url.PathEscape(id.id)).Replace(k.path)
				before := len(logs.String())
				textRequest(t, srv, k.method, path, k.token, nil)
				line := oneLine(t, logs.String()[before:], id.max)
				if !strings.Contains(line, "audit: ") {
					t.Fatalf("not an audit line: %q", line)
				}
				// The credentials line strips its two names down to 40 bytes of
				// its own (clipID), so it carries no mark.
				if id.cut && !strings.Contains(k.name, "credentials") && !strings.Contains(line, "...") {
					t.Errorf("an over-long id must be visibly cut: %q", line)
				}
				if strings.Contains(line, strings.Repeat("a", auditIDMax)) {
					t.Errorf("an over-long id is written whole: %q", line)
				}
			})
		}
	}
}

// The machine name in the path splits the line the same way the id does.
func TestAHostileMachineNameStaysOnOneLine(t *testing.T) {
	srv := textServer(t)
	logs := captureAuditLog(t)
	machine := url.PathEscape(forged + strings.Repeat("m", 3000))
	max := 1000 + auditMachineMax
	for _, k := range []struct{ name, method, path, token string }{
		{"create", http.MethodPost, "/v1/machines/" + machine + "/sessions", textAllTok},
		{"send", http.MethodPost, "/v1/machines/" + machine + "/sessions/s1/input", textAllTok},
		{"denied close", http.MethodDelete, "/v1/machines/" + machine + "/sessions/s1", textNoneTok},
		{"local only", http.MethodDelete, "/v1/machines/" + machine + "/sessions/s1", textPinnedTok},
		{"turns", http.MethodGet, "/v1/machines/" + machine + "/sessions/s1/turns", textAllTok},
	} {
		t.Run(k.name, func(t *testing.T) {
			before := len(logs.String())
			textRequest(t, srv, k.method, k.path, k.token, nil)
			// The error message a refusal ends with names the machine too, under
			// its own cap, which is why the bound has room for it twice over.
			oneLine(t, logs.String()[before:], max+4*auditReasonMax)
		})
	}
}

// A dropped acting-person claim writes its own line before the mutation's, so
// such a request logs two, each bounded. The name the peer relayed for is the
// caller's text and may be any length; the peer that vouched for it is not
// pushed off the line.
func TestALongRelayedNameIsCutAndKeepsWhoVouched(t *testing.T) {
	srv := textServer(t)
	logs := captureAuditLog(t)
	textRequest(t, srv, http.MethodDelete, "/v1/machines/testbox/sessions/s1", textAllTok,
		map[string]string{onBehalfOfHeader: strings.Repeat("b", 5000)})
	line := oneLine(t, logs.String(), 1000+auditActorMax)
	if !strings.Contains(line, "...") || !strings.Contains(line, ` via all"`) {
		t.Errorf("the actor must be cut in the middle and keep its end: %q", line)
	}
}

// An ordinary name is written as it always was, so the greps the docs name still
// match; only a value that could be taken for more than one field is quoted.
func TestAnOrdinaryTargetIsWrittenBare(t *testing.T) {
	for id, want := range map[string]string{
		"s1":          "testbox/s1",
		"fix-759.1_x": "testbox/fix-759.1_x",
		"filing💬":     "testbox/filing💬",
		"":            "testbox/",
		"two words":   `"testbox/two words"`,
		`a"b`:         `"testbox/a\"b"`,
		"a\nb":        `"testbox/a\nb"`,
	} {
		if got := auditTarget(fleet.MachineId("testbox"), id); got != want {
			t.Errorf("auditTarget(%q) = %s, want %s", id, got, want)
		}
	}
}

func TestTheRelaunchRunsOwnLineKeepsAHostileIDOnIt(t *testing.T) {
	logs := captureAuditLog(t)
	svc := New("testbox")
	svc.auditRelaunch(&relaunchRun{}, GrantClose, forged+strings.Repeat("a", 3000), nil)
	oneLine(t, logs.String(), 1000+auditIDMax)
}

// r.Pattern is set on every route this service logs; the fallback is the
// caller's own method and path.
func TestTheRouteFallbackIsEscaped(t *testing.T) {
	r := &http.Request{Method: "GET", URL: &url.URL{Path: "/v1/x\nforged"}}
	if got := routeOf(r); got != `GET "/v1/x\nforged"` {
		t.Errorf("routeOf = %q", got)
	}
}

// A dropped acting-session claim writes the same kind of line on a create.
func TestADroppedActingSessionLineCutsTheRelayedName(t *testing.T) {
	srv := textServer(t)
	logs := captureAuditLog(t)
	textRequest(t, srv, http.MethodPost, "/v1/machines/testbox/sessions", textAllTok,
		map[string]string{
			onBehalfOfHeader:            strings.Repeat("b", 5000),
			peerkey.ActingSessionHeader: "not an extension value",
		})
	dropped := ""
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "audit: acting-session dropped") {
			dropped = line
		}
	}
	if dropped == "" {
		t.Fatalf("no acting-session line in %q", logs.String())
	}
	if len(dropped) > 1000+auditActorMax || !strings.Contains(dropped, ` via all"`) {
		t.Errorf("the actor must be cut and keep its end: %d bytes: %q", len(dropped), dropped)
	}
}

func textRequest(t *testing.T, srv *httptest.Server, method, path, token string, headers map[string]string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", "k-text")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Reading to the end waits for the handler to return, and so for its line.
	_, _ = io.Copy(io.Discard, resp.Body)
}
