package tmux

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/service/sendertest"
)

// muster #738, through the HTTP routes: the terminal runtime's entry says who
// the service saw send it, on every page.
func TestRecordSender_KindPerCallerThroughTheService(t *testing.T) {
	r := newLinkRig(t)
	svc := service.New("testbox")
	if err := svc.RegisterLocalDriver(r.d.runtime, r.d); err != nil {
		t.Fatal(err)
	}
	all := []service.Grant{service.GrantRead, service.GrantSend, service.GrantRecord}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{AllowLocalMutations: true, Principals: []service.Principal{
		{Name: "bot", Kind: "service", Token: "bot-token", Grants: all},
		{Name: "plain", Token: "plain-token", Grants: all},
	}}))
	t.Cleanup(srv.Close)
	base := srv.URL + "/v1/machines/testbox/sessions/" + url.PathEscape(r.ref.ID)

	call := func(method, u, token, body string) []byte {
		t.Helper()
		req, err := http.NewRequest(method, u, strings.NewReader(body))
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
			t.Fatalf("%s %s: %d %s", method, u, resp.StatusCode, raw)
		}
		return raw
	}
	page := func(query string) (fleet.RecordPage, []string) {
		t.Helper()
		var p fleet.RecordPage
		if err := json.Unmarshal(call(http.MethodGet, base+"/record"+query, "bot-token", ""), &p); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range p.Messages {
			s := "-"
			if m.Sender != nil {
				s = string(m.Sender.Kind) + " " + m.Sender.Name
				if m.LabelLine == "" && m.Sender.Kind != fleet.SenderUnknown {
					s += " (no label line)"
				}
			}
			got = append(got, s)
		}
		return p, got
	}

	call(http.MethodPost, base+"/input", "bot-token", `{"text":"ok","submit":true,"from":{"agent":"bot"}}`)
	first, _ := page("")
	call(http.MethodPost, base+"/input", "plain-token", `{"text":"ok","submit":true,"from":{"agent":"plain"}}`)

	want := []string{"service bot", "unknown "}
	if _, got := page(""); !slices.Equal(got, want) {
		t.Errorf("newest page senders %q, want %q\nlinks: %+v", got, want, r.store.all())
	}
	if _, got := page("?since=" + url.QueryEscape(first.Next)); !slices.Equal(got, want[1:]) {
		t.Errorf("since: senders %q, want %q", got, want[1:])
	}
	newest, _ := page("?limit=1")
	if _, got := page("?before=" + url.QueryEscape(newest.Prev)); !slices.Equal(got, want[:1]) {
		t.Errorf("before: senders %q, want %q", got, want[:1])
	}
}

// Each kind of caller, on this runtime.
func TestRecordSender_KindPerCaller(t *testing.T) {
	r := newLinkRig(t)
	sendertest.KindPerCaller(t, sendertest.Rig{Runtime: r.d.runtime, Driver: r.d, Session: r.ref.ID})
}
