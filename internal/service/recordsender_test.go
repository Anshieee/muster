package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/state"
)

// muster #738: a record entry says who sent it, from what the service verified
// about the send and never from the text.

// linkingDriver is a runtime whose record holds one entry per send, linked the
// way a real driver links one.
type linkingDriver struct {
	stub.Driver
	mu      sync.Mutex
	links   driver.DeliveryLinks
	entries []fleet.RecordMessage
}

func (d *linkingDriver) SetDeliveryLinks(l driver.DeliveryLinks) { d.links = l }

func (d *linkingDriver) Send(_ context.Context, _ fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.links.PutLink(driver.DeliveryLink{Delivery: opts.DeliveryID, Session: ref.ID, Conversation: "c1",
		TextSHA256: textSHA256(text), Written: time.Now(), Message: "m" + strconv.Itoa(len(d.entries))})
	d.entries = append(d.entries, fleet.RecordMessage{Kind: fleet.RecordKindText, Role: fleet.RecordRoleUser,
		Text: text, Delivery: opts.DeliveryID, LabelLine: "[from: someone]"})
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (d *linkingDriver) Record(context.Context, fleet.Request, fleet.SessionRef, fleet.RecordQuery) (fleet.RecordPage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return fleet.RecordPage{Messages: append([]fleet.RecordMessage(nil), d.entries...), Format: fleet.RecordFormat}, nil
}

func senderPrincipals(extra ...Principal) []Principal {
	send := []Grant{GrantRead, GrantSend}
	return append([]Principal{
		{Name: "bot", Kind: "service", Token: "bot-token", Grants: send},
		{Name: "chat", Kind: "channel", Token: "chat-token", Grants: send},
		{Name: "plain", Token: "plain-token", Grants: send},
		{Name: "reader", Token: "reader-token", Grants: []Grant{GrantRead, GrantRecord}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}, extra...)
}

// senderOfText is the sender the record shows on the entry holding text.
func senderOfText(t *testing.T, srv *httptest.Server, machine, text string) string {
	t.Helper()
	code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/machines/"+machine+"/sessions/s1/record", "reader-token", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("record: %d %s", code, raw)
	}
	var page fleet.RecordPage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	for _, m := range page.Messages {
		if m.Text != text {
			continue
		}
		s := m.Sender
		if s == nil {
			return "absent"
		}
		out := fmt.Sprintf("%s name=%s session=%s machine=%s person=%s", s.Kind, s.Name, s.Session, s.Machine, s.Person)
		if s.ClaimsRelay {
			out += " claimsRelay"
		}
		return out
	}
	t.Fatalf("no entry holds %q: %s", text, raw)
	return ""
}

func TestRecordSender_KindPerCaller(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	svc := New("owner")
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	svc.SetPeople(humanproof.NewPeople(writePeopleFile(t, 2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})))
	store := credStoreFor(t, t.TempDir())
	svc.SetSessionCredentials(store)
	if err := svc.RegisterLocalDriver("fake", &linkingDriver{Driver: stub.Driver{DeadlineMs: 500}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: senderPrincipals()}))
	t.Cleanup(srv.Close)
	session := mintBare(t, store, "s-sender")
	// A session the service holds a record of is named from it, not by its id.
	named := mintBare(t, store, "s-named")
	svc.history.observe("fake", []fleet.Session{{SessionRef: fleet.SessionRef{Machine: "owner", ID: "s-named", Name: "planner"}}}, false, time.Now(), nil)

	proof := func(text, id string) map[string]string {
		return proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: id}))
	}
	for _, c := range []struct {
		name, token, text string
		headers           map[string]string
		body              map[string]any
		want              string
	}{
		{"a session", session, "from a session", nil, nil,
			"session name=s-sender session=s-sender machine=owner person="},
		{"a named session", named, "from a named session", nil, nil,
			"session name=planner session=s-named machine=owner person="},
		{"a configured service", "bot-token", "from a service", nil, nil,
			"service name=bot session= machine=owner person="},
		{"an unconfigured shared token", "plain-token", "from a token", nil, nil,
			"unknown name= session= machine=owner person="},
		{"a proven person", "plain-token", "from a person", proof("from a person", "p-1"), nil,
			"person name=Ada Lovelace session= machine=owner person=boss"},
		{"a person through a channel", "chat-token", "via a channel", proof("via a channel", "p-2"), nil,
			"channel name=chat session= machine=owner person=boss"},
		{"a claimed relay", "bot-token", "claims a relay", nil, map[string]any{"from": map[string]any{"agent": "x", "relayOfHuman": true}},
			"service name=bot session= machine=owner person= claimsRelay"},
		// Imitation changes nothing: the text, `from` and a client's own header.
		{"a typed label line", "plain-token", "[from: bot]\nhello", nil, nil,
			"unknown name= session= machine=owner person="},
		{"a from naming a session", "plain-token", "naming another", nil, map[string]any{"from": map[string]any{"session": "s-sender", "machine": "owner"}},
			"unknown name= session= machine=owner person="},
		{"a client's own sender header", "plain-token", "my own header", senderSaying("service", "bot", "owner"), nil,
			"unknown name= session= machine=owner person="},
	} {
		body := map[string]any{"text": c.text}
		for k, v := range c.body {
			body[k] = v
		}
		mustOK(t, postInput(t, srv, c.token, c.headers, body))
		if got := senderOfText(t, srv, "owner", c.text); got != c.want {
			t.Errorf("%s: sender %q, want %q", c.name, got, c.want)
		}
	}

	// The audit route says nothing new.
	if rec := recordFor(t, srv, "from a service"); rec.Sender != nil {
		t.Errorf("the input audit returns sender %+v", rec.Sender)
	}
}

// The same callers entering at another machine, over a signing peer.
func TestRecordSender_KindPerCallerAcrossAPeer(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	ownerSvc := New("owner")
	// Only the owner judges a proof: the entering machine passes it on.
	ownerSvc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	ownerSvc.SetPeople(humanproof.NewPeople(writePeopleFile(t, 2, []humanproof.Person{{ID: "boss", Name: "Ada Lovelace"}})))
	if err := ownerSvc.RegisterLocalDriver("fake", &linkingDriver{Driver: stub.Driver{DeadlineMs: 500}}); err != nil {
		t.Fatal(err)
	}
	if err := ownerSvc.RegisterPeerDriver("entry", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	k := newKeyPeer(t, "entry")
	owner := httptest.NewServer(NewMux(ownerSvc, Config{AllowLocalMutations: true, Principals: senderPrincipals(
		Principal{Name: "entry", PublicKey: k.pub, Grants: []Grant{GrantRead, GrantSend}})}))
	t.Cleanup(owner.Close)

	entrySvc := New("entry")
	store := credStoreFor(t, t.TempDir())
	entrySvc.SetSessionCredentials(store)
	if err := entrySvc.RegisterLocalDriver("fake", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	if err := entrySvc.RegisterPeerDriver("owner",
		remote.New("owner", owner.URL, remote.WithSigner(k.signer), remote.WithSelf("entry"))); err != nil {
		t.Fatal(err)
	}
	relaying := senderPrincipals()
	for i := range relaying {
		relaying[i].Grants = append([]Grant{GrantRelay}, relaying[i].Grants...)
	}
	entry := httptest.NewServer(NewMux(entrySvc, Config{AllowLocalMutations: true, Principals: relaying}))
	t.Cleanup(entry.Close)
	session := mintBare(t, store, "s-sender")

	proof := func(text, id string) map[string]string {
		return proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: id}))
	}
	for _, c := range []struct {
		name, token, text string
		headers           map[string]string
		want              string
	}{
		{"a session", session, "far session", nil, "session name=s-sender session=s-sender machine=entry person="},
		{"a service", "bot-token", "far service", nil, "service name=bot session= machine=entry person="},
		{"a channel", "chat-token", "far channel", nil, "channel name=chat session= machine=entry person="},
		{"an unconfigured token", "plain-token", "far token", nil, "unknown name= session= machine=entry person="},
		{"a proven person", "plain-token", "far person", proof("far person", "p-1"),
			"person name=Ada Lovelace session= machine=entry person=boss"},
		{"a person through a channel", "chat-token", "far via a channel", proof("far via a channel", "p-2"),
			"channel name=chat session= machine=entry person=boss"},
		// A proof for other words: the peer's say-so does not make it a person.
		{"a proof the owner refuses", "plain-token", "far refused", proof("other words", "p-3"),
			"unknown name= session= machine=entry person="},
	} {
		mustOK(t, postInputTo(t, entry, "owner", c.token, c.headers, map[string]any{"text": c.text}))
		if got := senderOfText(t, owner, "owner", c.text); got != c.want {
			t.Errorf("%s: sender %q, want %q", c.name, got, c.want)
		}
	}
}

// A signing peer's sender header is honoured only as it signed it, and a header
// that is not honoured never refuses the send.
func TestSigned_AnAlteredSenderIsNotHonoured(t *testing.T) {
	svc := New("owner")
	if err := svc.RegisterLocalDriver("fake", &linkingDriver{Driver: stub.Driver{DeadlineMs: 500}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterPeerDriver("entry", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	k := newKeyPeer(t, "entry")
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: senderPrincipals(
		Principal{Name: "entry", PublicKey: k.pub, Grants: []Grant{GrantRead, GrantSend}})}))
	t.Cleanup(srv.Close)

	n := 0
	request := func(text string, hdr map[string]string) *http.Request {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"text": text})
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/owner/sessions/s1/input", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		for name, v := range hdr {
			req.Header.Set(name, v)
		}
		if err := k.signer.Sign(req, raw, "owner"); err != nil {
			t.Fatal(err)
		}
		return req
	}
	f := &signedFixture{srv: srv, svc: svc, key: k, self: "owner"}
	read := func(req *http.Request) string {
		t.Helper()
		n++
		resp, raw := f.send(t, req)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("send %d: %d %s", n, resp.StatusCode, raw)
		}
		var sent struct{ Text string }
		body, _ := req.GetBody()
		_ = json.NewDecoder(body).Decode(&sent)
		return senderOfText(t, srv, "owner", sent.Text)
	}
	genuine := senderSaying("service", "webui", "entry")
	// Nothing honoured: not even the machine is taken from the header.
	const unknown = "unknown name= session= machine= person="

	if got := read(request("genuine", genuine)); got != "service name=webui session= machine=entry person=" {
		t.Fatalf("a genuine send reads %q", got)
	}
	other := request("another", genuine)
	h := peerkey.SenderHeader
	for name, change := range map[string]func(*http.Request){
		"changed": func(r *http.Request) {
			_, sig, _ := strings.Cut(r.Header.Get(h), "; ")
			r.Header.Set(h, extensionOf(map[string]any{"kind": "channel", "name": "x", "machine": "entry"})+"; "+sig)
		},
		"moved from another request": func(r *http.Request) { r.Header.Set(h, other.Header.Get(h)) },
		"unsigned":                   func(r *http.Request) { r.Header.Set(h, genuine[h]) },
	} {
		req := request(name, genuine)
		change(req)
		if got := read(req); got != unknown {
			t.Errorf("%s: sender %q, want %q", name, got, unknown)
		}
	}
	req := request("added", nil)
	req.Header.Set(h, genuine[h])
	if got := read(req); got != unknown {
		t.Errorf("added after signing: sender %q, want %q", got, unknown)
	}
	if got := read(request("another machine", senderSaying("service", "webui", "elsewhere"))); got != unknown {
		t.Errorf("a header naming another machine: sender %q, want %q", got, unknown)
	}
}

// Links go with their records, and survive a restart and a rewrite of the log.
func TestDeliveryLinks_SurviveARestartAndArePrunedWithTheAudit(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	open := func() *inputAuditStore {
		t.Helper()
		svc, err := NewWithState("owner", st)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = svc.Close() })
		return svc.inputAudit
	}
	a := open()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	id := a.begin(InputRecord{Sender: &fleet.RecordSender{Kind: fleet.SenderService, Name: "bot"}})
	owned := a.PutLink(driver.DeliveryLink{Delivery: id, Conversation: "c1", Written: now, Message: "m1"})
	opening := a.PutLink(driver.DeliveryLink{Conversation: "c1", Written: now})
	gone := a.PutLink(driver.DeliveryLink{Delivery: id, Conversation: "c1", Written: now})
	a.RemoveLink(gone)
	a.PutLink(driver.DeliveryLink{ID: gone, Delivery: id, Conversation: "c1"}) // ended links stay ended

	ids := func(a *inputAuditStore) string {
		var out []string
		for _, l := range a.Links("c1", "") {
			out = append(out, l.ID)
		}
		return strings.Join(out, " ")
	}
	want := owned + " " + opening
	if got := ids(a); got != want {
		t.Fatalf("links %q, want %q", got, want)
	}

	b := open()
	b.now = func() time.Time { return now }
	if got := ids(b); got != want {
		t.Errorf("after a restart: links %q, want %q", got, want)
	}
	if s := b.senderOf(id); s == nil || s.Name != "bot" {
		t.Errorf("after a restart: sender %+v", s)
	}
	b.mu.Lock()
	b.rewriteLocked()
	b.mu.Unlock()
	if got := ids(open()); got != want {
		t.Errorf("after a rewrite: links %q, want %q", got, want)
	}

	b.now = func() time.Time { return now.Add(30 * 24 * time.Hour) }
	b.mu.Lock()
	b.pruneLocked(b.now())
	b.mu.Unlock()
	if got := ids(b); got != "" {
		t.Errorf("past retention: links %q, want none", got)
	}
	if b.senderOf(id) != nil {
		t.Error("past retention: the sender is still there")
	}
}

// A record read asks by conversation and by session run, and the store answers
// from an index of the two. It stays what a scan of every link would answer
// through a moved link, a removed one, a dropped record and retention.
func TestDeliveryLinks_TheIndexMatchesTheLinks(t *testing.T) {
	a := newInputAuditStore()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	check := func(when string) {
		t.Helper()
		a.mu.Lock()
		all := make([]driver.DeliveryLink, 0, len(a.links))
		for _, l := range a.links {
			all = append(all, *l)
		}
		a.mu.Unlock()
		for _, q := range [][2]string{{"c1", ""}, {"c2", ""}, {"", "r1"}, {"c1", "r1"}, {"c2", "r1"}, {"c1", "r2"}, {"", ""}} {
			var want, got []string
			for _, l := range all {
				if (q[0] != "" && l.Conversation == q[0]) || (q[1] != "" && l.Run == q[1]) {
					want = append(want, l.ID)
				}
			}
			for _, l := range a.Links(q[0], q[1]) {
				got = append(got, l.ID)
			}
			slices.Sort(want)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("%s: Links(%q, %q) = %v, want %v", when, q[0], q[1], got, want)
			}
		}
	}
	one, two := a.begin(InputRecord{}), a.begin(InputRecord{})
	moved := driver.DeliveryLink{Delivery: one, Conversation: "c1", Run: "r1", Written: now}
	moved.ID = a.PutLink(moved)
	removed := a.PutLink(driver.DeliveryLink{Delivery: one, Conversation: "c1", Run: "r2", Written: now})
	a.PutLink(driver.DeliveryLink{Delivery: two, Conversation: "c2", Run: "r1", Written: now})
	a.PutLink(driver.DeliveryLink{Conversation: "c1", Run: "r2", Written: now}) // no record
	a.PutLink(driver.DeliveryLink{Run: "r1", Written: now})                     // no conversation yet
	check("stored")
	moved.Conversation = "c2"
	a.PutLink(moved)
	check("moved")
	a.RemoveLink(removed)
	check("removed")
	a.mu.Lock()
	a.removeLocked(two)
	a.mu.Unlock()
	check("record dropped")
	a.mu.Lock()
	a.pruneLocked(now.Add(365 * 24 * time.Hour))
	left, indexed := len(a.links), len(a.byConv)+len(a.byRun)
	a.mu.Unlock()
	if left != 0 || indexed != 0 {
		t.Errorf("past retention: %d links, %d index keys, want none", left, indexed)
	}
}

// Two proven people, the same words, no people file (so no person line tells them
// apart): two holds, two deliveries, each carrying its own audit id, also after a
// restart while they are held.
func TestRecordSender_TwoPeopleHeld(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	noPeople := filepath.Join(t.TempDir(), "absent.json")
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	session := &holdSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true}
	svc, srv := provenHoldRigOn(t, st, session, keys, noPeople)
	text := "the same words"
	proven := func(id, person string) fleet.DeliveryReceipt {
		return receiptOf(t, postInput(t, srv, "viewer-token",
			proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: id, person: person})),
			map[string]any{"text": text, "submit": true}))
	}
	boss, other := proven("held-1", "boss"), proven("held-2", "other")
	if boss.Outcome != fleet.OutcomeDeferred || other.Outcome != fleet.OutcomeDeferred || boss.HoldID == other.HoldID {
		t.Fatalf("boss=%+v other=%+v, want two holds", boss, other)
	}
	srv.Close()
	_ = svc.Close()

	svc, _ = provenHoldRigOn(t, st, session, keys, noPeople)
	session.setUnsent(false)
	holdWait(t, "both turns", func() bool { return len(session.got()) == 2 })

	persons := map[string]string{}
	for _, o := range session.gotOpts() {
		s := svc.inputAudit.senderOf(o.DeliveryID)
		if s == nil || s.Person != o.PersonID {
			t.Errorf("released delivery %q (person %q) has sender %+v", o.DeliveryID, o.PersonID, s)
		}
		persons[o.PersonID] = o.DeliveryID
	}
	if persons["boss"] == "" || persons["other"] == "" || persons["boss"] == persons["other"] {
		t.Errorf("delivered ids %v, want one record each", persons)
	}
}
