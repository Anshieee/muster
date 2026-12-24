//go:build !windows

package e2efake

// A client that follows the record while a send is running (muster #738), over
// the real terminal driver and multiplexer.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// The name matches the pattern the multiplexer job runs the contract by, so
// this runs there too.
func TestRuntimeContractLiveReader(t *testing.T) {
	t.Run("terminal", func(t *testing.T) {
		words := []string{"first of all", "and then", "after that"}
		scripted := make([][]Step, len(words))
		for i := range scripted {
			// The runtime writes the message a little after the submit, so the
			// send's first look misses it and the next one is an interval later:
			// the time a follower can read the line before it is proven.
			scripted[i] = turn(Step{Kind: stepEcho, AfterMs: 20}, says("reply"), idle())
		}
		h := newHarness(t, termRuntime{}, turns(scripted...))
		h.create()
		h.await(fleet.StatusIdle)

		since := ""
		// follow reads what is new and returns the user entries in it.
		follow := func() (users []fleet.RecordMessage) {
			query := ""
			if since != "" {
				query = "?since=" + url.QueryEscape(since)
			}
			a := h.request("GET", h.sessionPath("/record")+query, nil)
			if a.status == http.StatusNotFound || a.status == http.StatusConflict {
				return nil // no record file yet
			}
			var page fleet.RecordPage
			h.into(a, "follow", &page)
			since = page.Next
			for _, m := range page.Messages {
				if m.Kind == fleet.RecordKindText && m.Role == fleet.RecordRoleUser {
					users = append(users, m)
				}
			}
			return users
		}

		for _, text := range words {
			sent := make(chan string, 1)
			go func() {
				body, _ := json.Marshal(map[string]any{"text": text})
				req, _ := http.NewRequest("POST", h.srv.URL+h.sessionPath("/input"), strings.NewReader(string(body)))
				req.Header.Set("Authorization", "Bearer "+contractToken)
				res, err := h.srv.Client().Do(req)
				if err != nil {
					sent <- err.Error()
					return
				}
				defer res.Body.Close()
				raw, _ := io.ReadAll(res.Body)
				sent <- string(raw)
			}()
			var got []fleet.RecordMessage
			var answer string
			for answer == "" {
				got = append(got, follow()...)
				select {
				case answer = <-sent:
				case <-time.After(2 * time.Millisecond):
				}
			}
			if !strings.Contains(answer, `"queued"`) {
				t.Fatalf("send %q: %s", text, answer)
			}
			got = append(got, follow()...)
			h.await(fleet.StatusIdle)
			got = append(got, follow()...)

			if len(got) != 1 || got[0].Text != text {
				t.Fatalf("following %q read %d user entries: %+v", text, len(got), got)
			}
			// The machine is filled in from the send's own record: an entry read
			// before the send had checked it would have none.
			if s := got[0].Sender; s == nil || s.Machine != contractMachine {
				t.Errorf("following %q read sender %+v, want the one the send proved", text, got[0].Sender)
			}
		}
	})
}
