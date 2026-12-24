package service

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/drivers/stub"
)

// routeOf's whole job is to name the route from something the service
// observed (ServeMux's own match), never from anything a caller supplies.
func TestRouteOfUsesTheMatchedPattern(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/machines/x/sessions/s1/input", nil)
	r.Pattern = "POST /v1/machines/{machine}/sessions/{id}/input"

	if got := routeOf(r); got != r.Pattern {
		t.Errorf("routeOf = %q, want the matched pattern %q", got, r.Pattern)
	}
}

// A request built directly (as this repo's own unit tests do throughout
// auth_test.go, bypassing NewMux) never had a pattern matched against it.
// routeOf must still name something rather than log an empty field.
func TestRouteOfFallsBackWhenUnmatched(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/machines/x/sessions/s1/input", nil)

	got := routeOf(r)
	if got == "" {
		t.Fatal("routeOf returned empty for an unmatched request")
	}
	if !strings.Contains(got, http.MethodPost) || !strings.Contains(got, "/input") {
		t.Errorf("routeOf fallback = %q, want it to still name method and path", got)
	}
}

// muster#105: input and respond both require GrantSend, so before this
// fix the audit line for each read verb=send and nothing else — identical,
// whatever route was actually hit. This is the fix's own oracle: two
// requests sharing a grant must not share a route in the log.
func TestAuditRouteDistinguishesInputFromRespond(t *testing.T) {
	var buf bytes.Buffer
	restore := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(restore) })

	srv := principalSrv(t, []Principal{
		{Name: "worker", Token: "tok-send", Grants: []Grant{GrantRead, GrantSend}},
	})

	// Neither call needs to succeed against a real session — logMutation
	// (or logDenied, if the grant check itself refuses) fires either way,
	// and the route it records is what this test checks.
	call(t, srv, http.MethodPost, "/v1/machines/testbox/sessions/s1/input", "tok-send")
	call(t, srv, http.MethodPost, "/v1/machines/testbox/sessions/s1/respond", "tok-send")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	var inputRoute, respondRoute string
	for _, line := range lines {
		if !strings.Contains(line, "verb=send") {
			continue
		}
		if strings.Contains(line, "/input") {
			inputRoute = routeField(line)
		}
		if strings.Contains(line, "/respond") {
			respondRoute = routeField(line)
		}
	}

	if inputRoute == "" || respondRoute == "" {
		t.Fatalf("did not find both audit lines; got:\n%s", buf.String())
	}
	if inputRoute == respondRoute {
		t.Errorf("input and respond logged the same route %q; #105 is unfixed", inputRoute)
	}
	if !strings.Contains(inputRoute, "/input") {
		t.Errorf("input route = %q, want it to name the input path", inputRoute)
	}
	if !strings.Contains(respondRoute, "/respond") {
		t.Errorf("respond route = %q, want it to name the respond path", respondRoute)
	}
}

// routeField pulls the space-delimited route=<value> token out of one audit
// log line — audit.go's format uses %s for a value that itself contains a
// space ("POST /v1/…"), so a naive split on the field name's own boundary
// would truncate it at the method/path space. The route is always the last
// field save target and outcome/status, so anchor on "route=" and take
// everything up to " target=".
func routeField(line string) string {
	const marker = "route="
	i := strings.Index(line, marker)
	if i < 0 {
		return ""
	}
	rest := line[i+len(marker):]
	if j := strings.Index(rest, " target="); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// muster#784: with the single shared token and no principal table, a session
// change left no line at all, allowed or refused. It writes the same lines as a
// principal's, naming the shared token and never its value.
func TestSharedTokenMutationsAreAudited(t *testing.T) {
	const token = "tok-shared-value"

	for _, tc := range []struct {
		name         string
		local, relay bool
		method, path string
		want         []string
	}{
		{"allowed create", true, false, http.MethodPost, "/v1/machines/testbox/sessions",
			[]string{"verb=create", "target=testbox/ ", "outcome=failed", "status=501", "took="}},
		{"allowed close", true, false, http.MethodDelete, "/v1/machines/testbox/sessions/s1",
			// The stub cannot close: the line says what happened, not what was allowed.
			[]string{"verb=close", "target=testbox/s1 ", "outcome=failed", "status=501", "took="}},
		{"allowed relay", false, true, http.MethodDelete, "/v1/machines/otherbox/sessions/s1",
			[]string{"verb=relay", "target=otherbox/s1 ", "outcome=failed", "status=501"}},
		{"mutations off", false, true, http.MethodDelete, "/v1/machines/testbox/sessions/s1",
			[]string{"verb=close", "target=testbox/s1 ", "outcome=DENIED", "kind=unauthorized", "FLEET_ALLOW_MUTATIONS"}},
		{"relay off", true, false, http.MethodDelete, "/v1/machines/otherbox/sessions/s1",
			[]string{"verb=relay", "target=otherbox/s1 ", "outcome=DENIED", "kind=unauthorized", "FLEET_ALLOW_RELAY"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := New("testbox")
			if err := svc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 1000}); err != nil {
				t.Fatal(err)
			}
			if err := svc.RegisterPeerDriver("otherbox", &stub.Driver{DeadlineMs: 1000}); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(NewMux(svc, Config{
				Token: token, AllowLocalMutations: tc.local, AllowPeerRelay: tc.relay,
			}))
			buf := captureLog(t)

			call(t, srv, tc.method, tc.path, token)
			// Close waits for the handler, and the line is written after the
			// response.
			srv.Close()

			var lines []string
			for _, line := range strings.Split(buf.String(), "\n") {
				if strings.Contains(line, "audit: actor=") {
					lines = append(lines, line)
				}
			}
			if len(lines) != 1 {
				t.Fatalf("want one audit line, got %d:\n%s", len(lines), buf.String())
			}
			for _, want := range append(tc.want, `actor="shared-token"`, "route="+tc.method+" /v1/machines/") {
				if !strings.Contains(lines[0], want) {
					t.Errorf("audit line lacks %q:\n%s", want, lines[0])
				}
			}
			if strings.Contains(buf.String(), token) {
				t.Errorf("the log carries the token's value:\n%s", buf.String())
			}
		})
	}
}
