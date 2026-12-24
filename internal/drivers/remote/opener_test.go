package remote

// muster #612 across one relay hop: who opened a session is verified where the
// call entered, carried by the remote driver and judged again by the machine
// that owns the session.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/service"
)

// creatingDriver creates, lists and closes sessions on the owning machine.
type creatingDriver struct {
	stub.Driver
	mu       sync.Mutex
	n        int
	sessions map[string]fleet.Session
}

func (d *creatingDriver) Create(_ context.Context, _ fleet.Request, _ string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	id := fmt.Sprintf("s%d", d.n)
	started := time.Now().UTC().Truncate(time.Second)
	s := fleet.Session{SessionRef: fleet.SessionRef{Machine: spec.Machine, ID: id}, Cwd: spec.Cwd,
		StartedAt: &started, State: fleet.ObservedState(fleet.StatusIdle, "fixture", nil)}
	d.sessions[id] = s
	return s, nil
}

func (d *creatingDriver) List(_ context.Context, _ fleet.Request, f driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []fleet.Session
	for id, s := range d.sessions {
		if f.ID == "" || f.ID == id {
			out = append(out, s)
		}
	}
	return fleet.NewCollection(out, []fleet.SourceStatus{{Machine: "owner", Status: fleet.SourceOK, ObservedAt: time.Now()}})
}

func (d *creatingDriver) Close(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.sessions, ref.ID)
	return fleet.Ack{Accepted: true}, nil
}

// creatingHop is two services, the entry machine relaying to the owner with a
// token or by signing.
func creatingHop(t *testing.T, signed bool) (entry, owner *httptest.Server, toOwner *Driver) {
	t.Helper()
	grants := []service.Grant{service.GrantRead, service.GrantCreate, service.GrantClose, service.GrantActingPerson}
	peer := service.Principal{Name: "entry", Token: "entry-on-owner", Grants: grants}
	auth := WithIdentity("entry-on-owner")
	if signed {
		pub, priv, err := peerkey.Generate()
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "machine.key")
		if err := peerkey.SavePrivate(path, priv); err != nil {
			t.Fatal(err)
		}
		signer, err := peerkey.NewSigner(path, "entry")
		if err != nil {
			t.Fatal(err)
		}
		peer.Token, peer.PublicKey = "", pub
		auth = WithSigner(signer)
	}
	svcB := service.New("owner")
	if err := svcB.RegisterLocalDriver("stub", &creatingDriver{Driver: stub.Driver{DeadlineMs: 2000}, sessions: map[string]fleet.Session{}}); err != nil {
		t.Fatal(err)
	}
	if err := svcB.RegisterPeerDriver("entry", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	owner = httptest.NewServer(service.NewMux(svcB, service.Config{AllowLocalMutations: true, Principals: []service.Principal{
		peer,
		{Name: "reader", Token: "reader-token", Grants: []service.Grant{service.GrantRead}},
		{Name: "auditor", Token: "auditor-b", Grants: []service.Grant{service.GrantRead}},
	}}))
	t.Cleanup(owner.Close)

	svcA := service.New("entry")
	if err := svcA.RegisterLocalDriver("stub", &creatingDriver{Driver: stub.Driver{DeadlineMs: 2000}, sessions: map[string]fleet.Session{}}); err != nil {
		t.Fatal(err)
	}
	toOwner = New("owner", owner.URL, auth, WithSelf("entry"))
	if err := svcA.RegisterPeerDriver("owner", toOwner); err != nil {
		t.Fatal(err)
	}
	all := []service.Grant{service.GrantRead, service.GrantCreate, service.GrantClose, service.GrantRelay}
	entry = httptest.NewServer(service.NewMux(svcA, service.Config{AllowLocalMutations: true, AllowPeerRelay: true, Principals: []service.Principal{
		{Name: "webui", Token: "webui-token", Grants: append(append([]service.Grant(nil), all...), service.GrantActingPerson)},
		{Name: "botsvc", Token: "botsvc-token", Kind: service.PrincipalService, Grants: all},
		{Name: "plain", Token: "plain-token", Grants: all},
		{Name: strings.Repeat("n", 3000), Token: "longname-token", Kind: service.PrincipalService, Grants: all},
		{Name: "reader", Token: "reader-token", Grants: []service.Grant{service.GrantRead}},
		{Name: "auditor", Token: "auditor-a", Grants: []service.Grant{service.GrantRead}},
	}}))
	t.Cleanup(entry.Close)
	return entry, owner, toOwner
}

// The entry machine knows when the acting session started, and the child keeps
// it: the parent's name alone would not tell it from a later session's.
func TestOpener_ARelayedChildKeepsItsParentsStart(t *testing.T) {
	for _, signed := range []bool{false, true} {
		t.Run(fmt.Sprintf("signed=%v", signed), func(t *testing.T) {
			entry, _, _ := creatingHop(t, signed)
			create := func(machine, key string, h map[string]string) fleet.Session {
				t.Helper()
				h["Idempotency-Key"] = key
				code, raw := callAt(t, entry, http.MethodPost, "/v1/machines/"+machine+"/sessions", "webui-token", `{"cwd":"/work"}`, h)
				var made fleet.Session
				if code != http.StatusCreated || json.Unmarshal(raw, &made) != nil {
					t.Fatalf("create on %s: %d %s", machine, code, raw)
				}
				return made
			}
			lead := create("entry", "lead", map[string]string{})
			child := create("owner", "child", map[string]string{
				peerkey.ActingSessionHeader: peerkey.EncodeExtension([]byte(`{"machine":"entry","id":"` + lead.ID + `"}`)),
			})
			if lead.StartedAt == nil || child.Parent == nil || child.Parent.StartedAt == nil || !child.Parent.StartedAt.Equal(*lead.StartedAt) {
				t.Errorf("parent = %+v, want the start %v", child.Parent, lead.StartedAt)
			}
		})
	}
}

func callAt(t *testing.T, srv *httptest.Server, method, path, token, body string, h map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range h {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, raw
}

func said(o *fleet.Opener, p *fleet.ParentSession) string {
	out := "absent"
	if o != nil {
		out = fmt.Sprintf("%s|%s|%s|%s", o.Kind, o.ID, o.Issuer, o.Machine)
	}
	if p != nil {
		out += " from " + string(p.Machine) + "/" + p.ID
	}
	return out
}

func TestOpener_AcrossAPeer(t *testing.T) {
	acting := peerkey.EncodeExtension([]byte(`{"machine":"entry","id":"lead"}`))
	// The longest id accepted, of the character a JSON encoder writes longest:
	// the header the relay builds must stay inside an extension value.
	long := strings.Repeat("&", 512)
	longActing := peerkey.EncodeExtension([]byte(`{"machine":"entry","id":"` + long + `"}`))
	cases := []struct {
		name, token string
		headers     map[string]string
		want        string
	}{
		{"a person acting from a session", "webui-token",
			map[string]string{"Fleet-Acting-Person": "u-7", "Fleet-Acting-Issuer": "idp", peerkey.ActingSessionHeader: acting},
			"person|u-7|idp| from entry/lead"},
		{"a session", "webui-token", map[string]string{peerkey.ActingSessionHeader: acting}, "session|lead||entry from entry/lead"},
		{"a session with the longest id", "webui-token", map[string]string{peerkey.ActingSessionHeader: longActing},
			"session|" + long + "||entry from entry/" + long},
		{"a service", "botsvc-token", nil, "service|botsvc||entry"},
		// A name too long for the header is left out of it, not sent cut.
		{"a service with a very long name", "longname-token", nil, "unknown|||"},
		{"nobody in particular", "plain-token", map[string]string{
			// Neither claim is this caller's to make.
			peerkey.ActingSessionHeader: acting,
			peerkey.SenderHeader:        peerkey.EncodeExtension([]byte(`{"kind":"channel","name":"forged","machine":"entry"}`)),
		}, "unknown|||"},
	}
	for _, signed := range []bool{false, true} {
		for i, c := range cases {
			t.Run(fmt.Sprintf("signed=%v/%s", signed, c.name), func(t *testing.T) {
				entry, owner, toOwner := creatingHop(t, signed)
				h := map[string]string{"Idempotency-Key": fmt.Sprintf("hop-%v-%d", signed, i)}
				for k, v := range c.headers {
					h[k] = v
				}
				code, raw := callAt(t, entry, http.MethodPost, "/v1/machines/owner/sessions", c.token, `{"cwd":"/work"}`, h)
				var made fleet.Session
				if code != http.StatusCreated || json.Unmarshal(raw, &made) != nil {
					t.Fatalf("create: %d %s", code, raw)
				}
				check := func(route, got string) {
					t.Helper()
					if got != c.want {
						t.Errorf("%s: %s, want %s", route, got, c.want)
					}
				}
				check("create", said(made.OpenedBy, made.Parent))
				// A claim the relay could not send must not be read as the
				// peer failing.
				if n := toOwner.down.fails; n != 0 {
					t.Errorf("the peer is counted as failing: %d", n)
				}

				machines := map[string]struct {
					srv           *httptest.Server
					token, scoped string
				}{"entry": {entry, "reader-token", "fleet"}, "owner": {owner, "reader-token", "local"}}
				for name, m := range machines {
					_, raw := callAt(t, m.srv, http.MethodGet, "/v1/sessions?scope="+m.scoped, m.token, "", nil)
					var list fleet.Collection[fleet.Session]
					if err := json.Unmarshal(raw, &list); err != nil || len(list.Items()) != 1 {
						t.Fatalf("%s list: %s", name, raw)
					}
					check(name+" list", said(list.Items()[0].OpenedBy, list.Items()[0].Parent))
					_, raw = callAt(t, m.srv, http.MethodGet, "/v1/machines/owner/sessions/"+made.ID, m.token, "", nil)
					var one fleet.Session
					if err := json.Unmarshal(raw, &one); err != nil {
						t.Fatalf("%s read: %s", name, raw)
					}
					check(name+" read", said(one.OpenedBy, one.Parent))
				}

				if code, raw := callAt(t, entry, http.MethodDelete, "/v1/machines/owner/sessions/"+made.ID, c.token, "", nil); code >= 300 {
					t.Fatalf("close: %d %s", code, raw)
				}
				for name, m := range machines {
					_, raw := callAt(t, m.srv, http.MethodGet, "/v1/sessions/closed?scope="+m.scoped, m.token, "", nil)
					var closed fleet.Collection[fleet.ClosedSession]
					if err := json.Unmarshal(raw, &closed); err != nil || len(closed.Items()) != 1 {
						t.Fatalf("%s closed: %s", name, raw)
					}
					check(name+" closed", said(closed.Items()[0].OpenedBy, closed.Items()[0].Parent))
				}
			})
		}
	}
}

// The acting person was carried on every relayed verb but a create.
func TestActingPersonCrossesOnACreate(t *testing.T) {
	for _, signed := range []bool{false, true} {
		entry, owner, _ := creatingHop(t, signed)
		code, raw := callAt(t, entry, http.MethodPost, "/v1/machines/owner/sessions", "webui-token",
			`{"cwd":"/work","prompt":"first words"}`, map[string]string{"Idempotency-Key": "person-create",
				"Fleet-Acting-Person": "u-7", "Fleet-Acting-Issuer": "idp"})
		if code != http.StatusCreated {
			t.Fatalf("create: %d %s", code, raw)
		}
		_, raw = callAt(t, owner, http.MethodGet, "/v1/machines/owner/input-audit?session=s1", "auditor-b", "", nil)
		var page auditPage
		if err := json.Unmarshal(raw, &page); err != nil || len(page.Records) != 1 {
			t.Fatalf("signed=%v: owner's audit: %s", signed, raw)
		}
		if got := page.Records[0]; got.Person != "u-7@idp" {
			t.Errorf("signed=%v: the owner audited person %q (dropped %q)", signed, got.Person, got.PersonDropped)
		}
	}
}
