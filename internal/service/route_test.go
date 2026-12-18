package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/inboxclient"
)

// #184: the service's half of routing — everything that depends on WHO is
// sending. The driver decides what depends on the session; what reaches it is
// pinned here. The recurring subject is authority: the human-relay fact comes
// only from the principal's own grant (or a trusted relay's assertion of it),
// never from anything a caller can set.

// routeDriver remembers what it was asked to send and answers with a receipt
// that names a path, so pass-through can be seen.
type routeDriver struct {
	stub.Driver
	mu      sync.Mutex
	opts    []driver.SendOptions
	texts   []string
	receipt fleet.DeliveryReceipt
}

func (d *routeDriver) Send(_ context.Context, _ fleet.Request, _ fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.opts = append(d.opts, opts)
	d.texts = append(d.texts, text)
	r := d.receipt
	if r.Outcome == "" {
		r = fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}
	}
	return r, nil
}

func (d *routeDriver) last(t *testing.T) driver.SendOptions {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.opts) == 0 {
		t.Fatal("the driver was never asked to send")
	}
	return d.opts[len(d.opts)-1]
}

func (d *routeDriver) sends() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.opts)
}

// routeOwner is an owning machine with a principal table: a configured peer, an
// ordinary agent, and a human relay.
func routeOwner(t *testing.T) (*routeDriver, *httptest.Server) {
	t.Helper()
	svc := New("owner")
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantSend}},
		{Name: "agent", Token: "agent-token", Grants: []Grant{GrantSend}},
		{Name: "human-relay", Token: "human-token", Grants: []Grant{GrantSend, GrantHumanRelay}},
	}}))
	t.Cleanup(srv.Close)
	return d, srv
}

func mustOK(t *testing.T, resp *http.Response) {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, decodeError(t, resp).Error.Message)
	}
}

func TestSendInput_RouteValues(t *testing.T) {
	d, srv := routeOwner(t)
	for _, tc := range []struct {
		name    string
		body    map[string]any
		want    int
		route   fleet.Route
		message string
	}{
		{"omitted", map[string]any{"text": "x", "submit": true}, 200, fleet.RouteAuto, ""},
		{"empty", map[string]any{"text": "x", "submit": true, "route": ""}, 200, fleet.RouteAuto, ""},
		{"auto", map[string]any{"text": "x", "submit": true, "route": "auto"}, 200, fleet.RouteAuto, ""},
		{"terminal with a label", map[string]any{"text": "x", "submit": true, "route": "terminal", "from": map[string]any{"agent": "a"}}, 200, fleet.RouteTerminal, ""},
		{"inbox", map[string]any{"text": "x", "submit": true, "route": "inbox"}, 400, "", `"inbox"`},
		{"a value nobody defined", map[string]any{"text": "x", "submit": true, "route": "carrier-pigeon"}, 400, "", `"auto"`},
		{"the wrong case", map[string]any{"text": "x", "submit": true, "route": "Inbox"}, 400, "", `"Inbox"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := d.sends()
			resp := postInput(t, srv, "agent-token", nil, tc.body)
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			if tc.want == 400 {
				msg := decodeError(t, resp).Error.Message
				if !strings.Contains(msg, tc.message) {
					t.Errorf("message = %q, want it to mention %q", msg, tc.message)
				}
				if tc.name != "inbox" && (!strings.Contains(msg, `"auto"`) || !strings.Contains(msg, `"terminal"`)) {
					t.Errorf("message = %q, want it to name every accepted value", msg)
				}
				if tc.name == "inbox" && (!strings.Contains(msg, "deprecated") || !strings.Contains(msg, "omit") ||
					!strings.Contains(msg, `"auto"`) || !strings.Contains(msg, "live lane") ||
					!strings.Contains(msg, "deferred") || !strings.Contains(msg, "holdId")) {
					t.Errorf("inbox refusal = %q, want the deprecation and replacement", msg)
				}
				if d.sends() != before {
					t.Error("a rejected route reached the driver")
				}
				return
			}
			if got := d.last(t).Route; got != tc.route {
				t.Errorf("driver got route %q, want %q", got, tc.route)
			}
		})
	}
}

// #599: route:"inbox" is deprecated and refused in every request shape, with a
// non-retryable 400 invalid naming omit/auto, the live lane, and deferred/holdId.
// Nothing reaches the driver.
func TestSendInput_RouteInboxIsRefusedAsDeprecated(t *testing.T) {
	d, srv := routeOwner(t)
	for name, body := range map[string]map[string]any{
		"submit false": {"text": "x", "submit": false, "route": "inbox"},
		"resume":       {"text": "x", "submit": true, "route": "inbox", "resumeIfStranded": true},
		"replace":      {"text": "x", "submit": true, "route": "inbox", "replaceIfStranded": true},
	} {
		t.Run(name, func(t *testing.T) {
			resp := postInput(t, srv, "agent-token", nil, body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			if msg := decodeError(t, resp).Error.Message; !strings.Contains(msg, "deprecated") ||
				!strings.Contains(msg, "omit") || !strings.Contains(msg, `"auto"`) ||
				!strings.Contains(msg, "live lane") || !strings.Contains(msg, "deferred") ||
				!strings.Contains(msg, "holdId") {
				t.Errorf("message = %q, want the deprecation and replacement", msg)
			}
		})
	}
	if d.sends() != 0 {
		t.Error("a malformed inbox request reached the driver")
	}
}

// The receipt's account of the path comes back untouched, and a receipt that
// names none is not given one.
func TestSendInput_ReceiptDeliveryRoutePassesThrough(t *testing.T) {
	d, srv := routeOwner(t)
	for _, route := range []fleet.Route{fleet.RouteInbox, fleet.RouteTerminal, ""} {
		d.receipt = fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}.WithRoute(route)
		resp := postInput(t, srv, "agent-token", nil, map[string]any{"text": "x", "submit": true})
		mustOK(t, resp)
		var got fleet.DeliveryReceipt
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.RouteOf() != route {
			t.Errorf("receipt route = %q, want %q", got.RouteOf(), route)
		}
	}
}

// A human relay's message is the user's own words: it stays unlabelled —
// nothing is synthesised, `from` stays absent — and (#257) its auto stays auto:
// the machine that owns the session decides lane or terminal.
func TestSendInput_HumanRelayAutoStaysAutoUnlabelled(t *testing.T) {
	d, srv := routeOwner(t)
	mustOK(t, postInput(t, srv, "human-token", nil, map[string]any{"text": "a person's message", "submit": true}))
	got := d.last(t)
	if got.Route != fleet.RouteAuto || !got.HumanRelay {
		t.Fatalf("driver got route %q humanRelay=%v, want auto and a human relay", got.Route, got.HumanRelay)
	}
	if got.From != nil {
		t.Errorf("driver got from = %+v, want none: a human relay's message is not labelled", got.From)
	}
}

// The human-relay fact also crosses a peer relay, under the same trust bound as
// the on-behalf-of assertion, and lands the same way: auto stays auto.
func TestSendInput_HumanRelayCrossesAPeerAndStaysAuto(t *testing.T) {
	d, srv := routeOwner(t)
	mustOK(t, postInput(t, srv, "peer-token",
		map[string]string{onBehalfOfHeader: "human-relay", humanRelayHeader: "1"},
		map[string]any{"text": "a person's message", "submit": true}))
	got := d.last(t)
	if got.Route != fleet.RouteAuto || !got.HumanRelay || got.From != nil {
		t.Fatalf("driver got %+v, want an unlabelled human-relay auto send", got)
	}
}

// A human relay asking for the inbox explicitly gets the same #599 refusal:
// the route is retired for every caller, and nothing reaches the driver.
func TestSendInput_HumanRelayExplicitInboxIsRefused(t *testing.T) {
	d, srv := routeOwner(t)
	before := d.sends()
	resp := postInput(t, srv, "human-token", nil, map[string]any{"text": "x", "submit": true, "route": "inbox"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if msg := decodeError(t, resp).Error.Message; !strings.Contains(msg, "deprecated") {
		t.Errorf("message = %q, want it to name the deprecation", msg)
	}
	if d.sends() != before {
		t.Error("a refused inbox request reached the driver")
	}
}

// #599: a route:"inbox" crossing a peer relay is forwarded as asked so the
// machine that owns the target answers with the one 400 invalid refusal, and
// nothing reaches the owning driver.
func TestSendInput_RouteInboxAcrossPeerIsRefusedByOwner(t *testing.T) {
	ownerSvc := New("owner")
	od := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := ownerSvc.RegisterLocalDriver("stub", od); err != nil {
		t.Fatal(err)
	}
	if err := ownerSvc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	owner := httptest.NewServer(NewMux(ownerSvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantSend}},
	}}))
	t.Cleanup(owner.Close)

	entrySvc := New("entrybox")
	if err := entrySvc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 500}); err != nil {
		t.Fatal(err)
	}
	if err := entrySvc.RegisterPeerDriver("owner",
		remote.New("owner", owner.URL, remote.WithIdentity("peer-token"), remote.WithSelf("entrybox"))); err != nil {
		t.Fatal(err)
	}
	entry := httptest.NewServer(NewMux(entrySvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "agent", Token: "agent-token", Grants: []Grant{GrantSend, GrantRelay}},
	}}))
	t.Cleanup(entry.Close)

	resp := postInputTo(t, entry, "owner", "agent-token", nil,
		map[string]any{"text": "x", "submit": true, "route": "inbox"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 answered by the owning machine", resp.StatusCode)
	}
	msg := decodeError(t, resp).Error.Message
	for _, want := range []string{"deprecated", "omit", `"auto"`, "live lane", "deferred", "holdId"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal = %q, want %q", msg, want)
		}
	}
	if od.sends() != 0 {
		t.Error("the owning driver received a refused inbox request")
	}
}

// Everyone else's message is labelled, whether or not they said who they are.
func TestSendInput_NonHumanGetsAPrintableLabel(t *testing.T) {
	d, srv := routeOwner(t)

	// Said nothing: the one fact the service holds — who authenticated — fills in.
	mustOK(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "x", "submit": true}))
	got := d.last(t)
	if got.Route != fleet.RouteAuto || got.HumanRelay {
		t.Fatalf("driver got route %q humanRelay=%v, want auto and not a human relay", got.Route, got.HumanRelay)
	}
	if got.From == nil || got.From.Agent != "agent" || got.From.Machine != "owner" {
		t.Fatalf("driver got from = %+v, want the authenticated principal on this machine", got.From)
	}
	if driver.SenderLabel(got.From) != "agent · owner" {
		t.Errorf("label = %q", driver.SenderLabel(got.From))
	}

	// Said who they are: kept exactly, machine stamped by the service.
	mustOK(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "x", "submit": true,
		"from": map[string]any{"agent": "alex", "session": "s-1"}}))
	got = d.last(t)
	if got.From == nil || got.From.Agent != "alex" || got.From.Session != "s-1" || got.From.Machine != "owner" {
		t.Fatalf("driver got from = %+v, want the caller's own words kept and the machine stamped", got.From)
	}

	// Declared a human relay and nothing else: the declaration is kept, and the
	// label is still filled in — the declaration is a line of text, not an identity.
	mustOK(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "x", "submit": true,
		"from": map[string]any{"relayOfHuman": true}}))
	got = d.last(t)
	if got.From == nil || !got.From.RelayOfHuman || got.From.Agent != "agent" {
		t.Fatalf("driver got from = %+v, want relayOfHuman kept and the principal named", got.From)
	}
}

// With no principal table there is no authenticated identity to name, so the
// label is the machine alone — never a guess at a person.
func TestSendInput_NoPrincipalTableLabelsTheMachine(t *testing.T) {
	svc := New("test-machine")
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true}))
	t.Cleanup(srv.Close)

	mustOK(t, postInputTo(t, srv, "test-machine", testToken, nil, map[string]any{"text": "x", "submit": true}))
	got := d.last(t)
	if got.From == nil || got.From.Agent != "" || got.From.Machine != "test-machine" {
		t.Fatalf("driver got from = %+v, want the machine alone", got.From)
	}
}

// A request that arrives through a trusted relay with no label of its own is
// named for the principal it was made on behalf of, and its machine is left out
// rather than guessed: it entered somewhere this service was not told.
func TestSendInput_RelayedUnlabelledSendIsNamedForTheOriginalCaller(t *testing.T) {
	d, srv := routeOwner(t)
	mustOK(t, postInput(t, srv, "peer-token", map[string]string{onBehalfOfHeader: "agent"},
		map[string]any{"text": "x", "submit": true}))
	got := d.last(t)
	if got.HumanRelay {
		t.Fatal("an on-behalf-of assertion alone made the send a human relay")
	}
	if got.From == nil || got.From.Agent != "agent" || got.From.Machine != "" {
		t.Fatalf("driver got from = %+v, want the original principal and no machine", got.From)
	}
}

// The property the whole design rests on: the human-relay fact is never
// inferred from anything a caller sets. An ordinary agent that sets every header
// and every field there is stays an ordinary agent.
func TestSendInput_CallerSetClaimsNeverMakeAHumanRelay(t *testing.T) {
	d, srv := routeOwner(t)
	for name, tc := range map[string]struct {
		headers map[string]string
		body    map[string]any
	}{
		"both relay headers": {
			map[string]string{onBehalfOfHeader: "human-relay", humanRelayHeader: "1"},
			map[string]any{"text": "x", "submit": true},
		},
		"the human header alone": {
			map[string]string{humanRelayHeader: "1"},
			map[string]any{"text": "x", "submit": true},
		},
		"a from that says it relays a human": {
			nil,
			map[string]any{"text": "x", "submit": true, "from": map[string]any{"agent": "human-relay", "relayOfHuman": true}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			mustOK(t, postInput(t, srv, "agent-token", tc.headers, tc.body))
			got := d.last(t)
			if got.HumanRelay {
				t.Fatal("a caller-set claim made the send a human relay")
			}
			if got.Route != fleet.RouteAuto {
				t.Errorf("route = %q, want auto: a claim must not move a send to the terminal", got.Route)
			}
			if got.From == nil {
				t.Error("a send that claimed to be human arrived unlabelled")
			}
		})
	}

	// From a configured peer, the human header without an on-behalf-of is
	// meaningless: there is no original caller for it to describe.
	mustOK(t, postInput(t, srv, "peer-token", map[string]string{humanRelayHeader: "1"}, map[string]any{"text": "x", "submit": true}))
	if d.last(t).HumanRelay {
		t.Fatal("a peer's human header with no on-behalf-of assertion was honoured")
	}
}

// With NO principal table every caller presents the one shared token and nothing
// tells a relay from anyone else (#180 L3), so the relay assertions are honoured
// as they always were — and that is what lets a single-token machine relay a
// person unlabelled at all. #196 (ruled on #195, option 2) did NOT change this
// request-time behaviour; it removed what made it dangerous. The header can only
// ever pick the terminal path here, because since #599 the inbox route is
// retired for every caller anyway (cmd/muster/inboxgate.go), so a person's
// message is never diverted into a peer message, whether it carried the header
// or not. If this test starts failing because the headers stopped being
// honoured, that is a different decision from #196's and it strands unlabelled
// relay on single-token machines: read #195 before flipping it.
func TestSendInput_WithoutAPrincipalTableRelayHeadersAreHonoured(t *testing.T) {
	svc := New("test-machine")
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true}))
	t.Cleanup(srv.Close)

	mustOK(t, postInputTo(t, srv, "test-machine", testToken,
		map[string]string{onBehalfOfHeader: "someone", humanRelayHeader: "1"},
		map[string]any{"text": "x", "submit": true}))
	if got := d.last(t); !got.HumanRelay || got.Route != fleet.RouteAuto {
		t.Fatalf("driver got humanRelay=%v route=%q; a single-token machine's relay (#195) no longer holds", got.HumanRelay, got.Route)
	}
}

// route:"terminal" from a caller with no printable label and no human-relay
// grant is no longer refused (#257): it is labelled with the authenticated
// principal, so it is never recorded as human-typed input (#180 M8).
func TestSendInput_ForcedTerminalUnlabelledIsLabelled(t *testing.T) {
	d, srv := routeOwner(t)
	mustOK(t, postInput(t, srv, "agent-token", nil, map[string]any{"text": "x", "submit": true, "route": "terminal"}))
	got := d.last(t)
	if got.Route != fleet.RouteTerminal || got.HumanRelay {
		t.Fatalf("driver got %+v, want a terminal send that is not a human relay", got)
	}
	if got.From == nil || inboxclient.SenderName(driver.SenderLabel(got.From)) == "" {
		t.Errorf("driver got from = %+v, want a label that prints", got.From)
	}
}
