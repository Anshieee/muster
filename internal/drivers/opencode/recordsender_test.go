package opencode

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/service"
)

// muster #738: which message a delivery became is kept by the id the driver
// chose for it, and the entry names a sender only while the message still holds
// exactly what was delivered.

type memLinks struct {
	mu    sync.Mutex
	n     int
	links map[string]driver.DeliveryLink
}

func newMemLinks() *memLinks { return &memLinks{links: map[string]driver.DeliveryLink{}} }

func (m *memLinks) PutLink(l driver.DeliveryLink) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l.ID == "" {
		m.n++
		l.ID = "link-" + strconv.Itoa(m.n)
	}
	m.links[l.ID] = l
	return l.ID
}

func (m *memLinks) RemoveLink(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.links, id)
}

func (m *memLinks) Links(conversation, _ string) []driver.DeliveryLink {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []driver.DeliveryLink
	for _, l := range m.links {
		if l.Conversation == conversation {
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b driver.DeliveryLink) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func (m *memLinks) SameSender(a, b string) bool { return a == b }

func (m *memLinks) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.links)
}

type senderRig struct {
	t     *testing.T
	f     *fakeServer
	d     *Driver
	store *memLinks
	ref   fleet.SessionRef
}

func newSenderRig(t *testing.T) *senderRig {
	t.Helper()
	f, d, ref := newRecordSession(t)
	r := &senderRig{t: t, f: f, d: d, store: newMemLinks(), ref: ref}
	d.SetDeliveryLinks(r.store)
	return r
}

// send delivers text and returns the id the runtime was asked to give it.
func (r *senderRig) send(delivery, text string) (string, fleet.DeliveryReceipt) {
	r.t.Helper()
	before := len(r.f.promptsSnapshot())
	got, err := r.d.Send(context.Background(), fleet.RequestFrom(fleet.Caller{}), r.ref, text,
		driver.SendOptions{Submit: true, DeliveryID: delivery})
	if err != nil {
		r.t.Fatal(err)
	}
	prompts := r.f.promptsSnapshot()
	if len(prompts) != before+1 {
		r.t.Fatalf("send %q: %d prompts reached the runtime (%s)", text, len(prompts)-before, got.Reason)
	}
	return prompts[before].messageID, got
}

// store adds the message the runtime makes of a prompt.
func (r *senderRig) message(id string, at time.Time, texts ...string) {
	parts := make([]any, 0, len(texts))
	for _, text := range texts {
		parts = append(parts, tText(text))
	}
	r.f.addMessage(r.ref.ID, map[string]any{
		"info":  map[string]any{"id": id, "role": "user", "time": map[string]any{"created": at.UnixMilli()}, "agent": "build"},
		"parts": parts,
	})
}

// reads says what each user text entry reads.
func (r *senderRig) reads() string {
	r.t.Helper()
	var out []string
	for _, m := range getRecord(r.t, r.d, r.ref, "", 0).Messages {
		if m.Kind != fleet.RecordKindText || m.Role != fleet.RecordRoleUser {
			continue
		}
		switch {
		case m.Delivery != "":
			out = append(out, m.Delivery)
		case m.Sender != nil:
			out = append(out, string(m.Sender.Kind))
		default:
			out = append(out, "-")
		}
	}
	return strings.Join(out, " ")
}

func (r *senderRig) want(want string) {
	r.t.Helper()
	if got := r.reads(); got != want {
		r.t.Errorf("entries read %q, want %q", got, want)
	}
}

func TestRecordSender_SameTextTwoSenders(t *testing.T) {
	r := newSenderRig(t)
	a, _ := r.send("a", "ok")
	r.message(a, time.Now(), "ok")
	b, _ := r.send("b", "ok")
	r.message(b, time.Now(), "ok")
	// The same words typed at the runtime: another id, no sender.
	r.message("msg_typed", time.Now(), "ok")
	r.want("a b -")
}

// The chosen id can be posted to again. Each way of adding to the message or
// changing it leaves the entry naming nobody.
func TestRecordSender_ACopyUnderTheBoundIdReadsUnknown(t *testing.T) {
	for _, c := range []struct {
		name  string
		after time.Duration
		texts []string
		want  string
	}{
		{"as delivered", 0, []string{"ok"}, "a"},
		{"a second part with the same words", 0, []string{"ok", "ok"}, "unknown unknown"},
		{"other words", 0, []string{"something else"}, "unknown"},
		{"the same part, the message moved later", time.Hour, []string{"ok"}, "unknown"},
		{"made before the post", -time.Hour, []string{"ok"}, "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSenderRig(t)
			id, _ := r.send("a", "ok")
			r.message(id, time.Now().Add(c.after), c.texts...)
			r.want(c.want)
		})
	}
}

// A fork copies the messages under new ids, into another session.
func TestRecordSender_ForkHasNoSender(t *testing.T) {
	r := newSenderRig(t)
	id, _ := r.send("a", "ok")
	r.message(id, time.Now(), "ok")
	r.ref = createOne(t, r.d, "/work/y", "k2")
	r.message("msg_copy", time.Now(), "ok")
	r.want("-")
}

// The answer to the post is lost: the link named its message before the post.
func TestRecordSender_UnansweredPostStillNamesItsSender(t *testing.T) {
	r := newSenderRig(t)
	r.f.mu.Lock()
	r.f.promptDrop = true
	r.f.mu.Unlock()
	id, got := r.send("a", "ok")
	if got.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("setup: outcome = %s (%s)", got.Outcome, got.Reason)
	}
	r.message(id, time.Now(), "ok")
	r.want("a")
}

func TestRecordSender_ARefusedPostKeepsNoLink(t *testing.T) {
	r := newSenderRig(t)
	r.f.mu.Lock()
	r.f.promptStatus = http.StatusBadRequest
	r.f.mu.Unlock()
	_, err := r.d.Send(context.Background(), fleet.RequestFrom(fleet.Caller{}), r.ref, "ok",
		driver.SendOptions{Submit: true, DeliveryID: "a"})
	if err == nil {
		t.Fatal("setup: the post was not refused")
	}
	if n := r.store.count(); n != 0 {
		t.Errorf("%d links kept for a post the runtime refused", n)
	}
}

// On 2.x a repeated id changes nothing, so the message's time is not weighed.
func TestRecordSender_TheTimeBoundIsForTheRuntimeThatCanAdd(t *testing.T) {
	ls := &recordLinks{byMessage: map[string]driver.DeliveryLink{"m": {Delivery: "a", Message: "m",
		TextSHA256: driver.LinkTextSHA256("ok"), Written: time.Now()}}}
	rec := recordMessage{id: "m", parts: []recordPart{{kind: partEntry, entry: fleet.RecordMessage{Kind: fleet.RecordKindText}}}}
	ls.nameUserMessage(&rec, []string{"ok"}, false, time.Now().Add(time.Hour).UnixMilli())
	if rec.parts[0].entry.Delivery != "a" {
		t.Errorf("entry = %+v, want the delivery", rec.parts[0].entry)
	}
}

// 2.x serves another message shape; its translation keeps the id and the text a
// link is matched on.
func TestRecordSender_TheSecondWireShapeKeepsTheLink(t *testing.T) {
	m, ok := wire2MessageToWire1(map[string]any{
		"type": "user", "id": "msg_chosen", "text": "ok", "time": map[string]any{"created": 1},
	}, nil, 0)
	if !ok {
		t.Fatal("a user message was not translated")
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	links := &recordLinks{byMessage: map[string]driver.DeliveryLink{"msg_chosen": {
		Delivery: "a", Message: "msg_chosen", TextSHA256: driver.LinkTextSHA256("ok"), Written: time.Now(),
	}}}
	rec := classifyRecordMessage(raw, recordScope{session: "s", links: links})
	if len(rec.parts) != 1 || rec.parts[0].entry.Delivery != "a" {
		t.Errorf("record = %+v, want one entry naming the delivery", rec)
	}
}

func TestMessageID_ShapeAndOrder(t *testing.T) {
	var g messageIDs
	shape := regexp.MustCompile(`^msg_[0-9a-f]{12}[0-9A-Za-z]{14}$`)
	at := time.Now()
	last := ""
	for i := range 5000 {
		// The clock standing still, then stepping back, never repeats an id or
		// puts one before an earlier one.
		id := g.next(at.Add(time.Duration(i/1000) * time.Millisecond))
		if i == 4000 {
			id = g.next(at.Add(-time.Hour))
		}
		if !shape.MatchString(id) {
			t.Fatalf("id %q is not the runtime's shape", id)
		}
		if id[:16] <= last {
			t.Fatalf("id %d: %q does not come after %q", i, id[:16], last)
		}
		last = id[:16]
	}
}

// Through the HTTP routes: the entry says who the service saw send it.
func TestRecordSender_KindPerCallerThroughTheService(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k1")
	svc := service.New("test-machine")
	if err := svc.RegisterLocalDriver("opencode", d); err != nil {
		t.Fatal(err)
	}
	all := []service.Grant{service.GrantRead, service.GrantSend, service.GrantRecord}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{AllowLocalMutations: true, Principals: []service.Principal{
		{Name: "bot", Kind: "service", Token: "bot-token", Grants: all},
		{Name: "plain", Token: "plain-token", Grants: all},
	}}))
	t.Cleanup(srv.Close)
	base := srv.URL + "/v1/machines/test-machine/sessions/" + ref.ID

	call := func(method, url, token, body string) []byte {
		t.Helper()
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, url, resp.StatusCode, raw)
		}
		return raw
	}
	for _, token := range []string{"bot-token", "plain-token"} {
		call(http.MethodPost, base+"/input", token, `{"text":"ok","submit":true,"from":{"agent":"`+token+`"}}`)
		prompts := f.promptsSnapshot()
		last := prompts[len(prompts)-1]
		f.addMessage(ref.ID, tUser(last.messageID, time.Now().UnixMilli(), last.text))
	}
	var page fleet.RecordPage
	if err := json.Unmarshal(call(http.MethodGet, base+"/record", "bot-token", ""), &page); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range page.Messages {
		if m.Sender == nil {
			t.Fatalf("an entry names no sender: %+v", m)
		}
		if m.LabelLine == "" || !strings.HasPrefix(m.Text, m.LabelLine+"\n") {
			t.Errorf("labelLine %q is not the entry's first line: %q", m.LabelLine, m.Text)
		}
		got = append(got, string(m.Sender.Kind)+" "+m.Sender.Name)
	}
	if want := []string{"service bot", "unknown "}; !slices.Equal(got, want) {
		t.Errorf("senders %q, want %q", got, want)
	}
}
