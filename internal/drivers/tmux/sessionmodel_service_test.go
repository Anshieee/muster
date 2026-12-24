package tmux

// muster #611: what a session was asked to run with is reported for as long as
// it lives and on its closed record — through the service and this driver, which
// keeps its own create record only for a while.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/service"
)

type hostedDriver struct {
	t   *testing.T
	f   *fakeMux
	srv *httptest.Server

	mu     sync.Mutex
	offset time.Duration
}

func (h *hostedDriver) now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return time.Now().Add(h.offset)
}

func (h *hostedDriver) advance(d time.Duration) {
	h.mu.Lock()
	h.offset += d
	h.mu.Unlock()
}

// hostDriver serves a terminal driver over the fake multiplexer, which this
// makes remember the sessions it starts and kills.
func hostDriver(t *testing.T) *hostedDriver {
	t.Helper()
	f := twoSessions()
	h := &hostedDriver{t: t, f: f}
	panes := 90
	d := New("testbox", withNonce(func() string { return testNonce }), withClock(h.now),
		withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
			out, err := f.exec(ctx, name, args...)
			if err != nil {
				return out, err
			}
			arg := func(flag string) string {
				for i := 0; i+1 < len(args); i++ {
					if args[i] == flag {
						return args[i+1]
					}
				}
				return ""
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			switch args[0] {
			case "new-session":
				panes++
				f.sessions = append(f.sessions, fakeSession{name: arg("-s"), paneID: "%" + itoa(panes),
					cwd: arg("-c"), pid: 4000 + panes, created: time.Now().Unix(), managed: true})
			case "kill-session":
				gone := strings.TrimPrefix(arg("-t"), "=")
				for i, s := range f.sessions {
					if s.name == gone {
						f.sessions = append(f.sessions[:i:i], f.sessions[i+1:]...)
						break
					}
				}
			}
			return out, nil
		}))
	svc := service.New("testbox")
	if err := svc.RegisterLocalDriver("tmux", d); err != nil {
		t.Fatal(err)
	}
	h.srv = httptest.NewServer(service.NewMux(svc, service.Config{Token: "secret", AllowLocalMutations: true}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hostedDriver) call(method, path, body string, out any) int {
	h.t.Helper()
	req, err := http.NewRequest(method, h.srv.URL+path, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	if method == http.MethodPost {
		req.Header.Set("Idempotency-Key", "key-"+path)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if out != nil && res.StatusCode < 300 {
		if err := json.Unmarshal(raw, out); err != nil {
			h.t.Fatalf("%s %s: decoding %s: %v", method, path, raw, err)
		}
	}
	if res.StatusCode >= 300 {
		h.t.Logf("%s %s: %d %s", method, path, res.StatusCode, raw)
	}
	return res.StatusCode
}

func (h *hostedDriver) listed(id string) (fleet.Session, bool) {
	h.t.Helper()
	var col struct {
		Items []fleet.Session `json:"items"`
	}
	h.call(http.MethodGet, "/v1/sessions?scope=local", "", &col)
	for _, s := range col.Items {
		if s.ID == id {
			return s, true
		}
	}
	return fleet.Session{}, false
}

func (h *hostedDriver) closed(id string) (fleet.ClosedSession, bool) {
	h.t.Helper()
	var col struct {
		Items []fleet.ClosedSession `json:"items"`
	}
	h.call(http.MethodGet, "/v1/sessions/closed?scope=local", "", &col)
	for _, c := range col.Items {
		if c.ID == id {
			return c, true
		}
	}
	return fleet.ClosedSession{}, false
}

func TestSessionModel_OutlivesTheCreateRecord(t *testing.T) {
	ends := []struct {
		name string
		by   fleet.ClosureKind
		end  func(h *hostedDriver, id string)
	}{
		{"closed here", fleet.ClosedByClose, func(h *hostedDriver, id string) {
			if code := h.call(http.MethodDelete, "/v1/machines/testbox/sessions/"+id, "", nil); code != http.StatusAccepted {
				h.t.Fatalf("close: %d", code)
			}
		}},
		{"its process exits", fleet.ClosedByExit, func(h *hostedDriver, id string) {
			h.f.mu.Lock()
			defer h.f.mu.Unlock()
			for i := range h.f.sessions {
				if h.f.sessions[i].name == id {
					h.f.sessions[i].dead, h.f.sessions[i].deadStatus = true, 3
				}
			}
		}},
		{"gone from a listing", fleet.ClosedByAbsent, func(h *hostedDriver, id string) {
			h.f.mu.Lock()
			defer h.f.mu.Unlock()
			for i, s := range h.f.sessions {
				if s.name == id {
					h.f.sessions = append(h.f.sessions[:i:i], h.f.sessions[i+1:]...)
					break
				}
			}
		}},
	}
	for _, c := range ends {
		t.Run(c.name, func(t *testing.T) {
			h := hostDriver(t)
			var made fleet.Session
			code := h.call(http.MethodPost, "/v1/machines/testbox/sessions",
				`{"name":"work","cwd":"/work/x","model":"opus","effort":"high"}`, &made)
			if code != http.StatusCreated {
				t.Fatalf("create: %d", code)
			}
			if made.Model != "opus" || made.Effort != "high" {
				t.Fatalf("create answered model %q effort %q, want opus and high", made.Model, made.Effort)
			}

			// Past the driver's own memory of the create.
			h.advance(createRecordRetention + time.Minute)

			s, ok := h.listed(made.ID)
			if !ok || s.Model != "opus" || s.Effort != "high" || s.ModelObserved != "" {
				t.Fatalf("listing = %v model %q effort %q observed %q, want opus, high and nothing observed", ok, s.Model, s.Effort, s.ModelObserved)
			}
			var one fleet.Session
			h.call(http.MethodGet, "/v1/machines/testbox/sessions/"+made.ID, "", &one)
			if one.Model != "opus" || one.Effort != "high" {
				t.Fatalf("read by id = model %q effort %q", one.Model, one.Effort)
			}

			c.end(h, made.ID)
			h.listed(made.ID)
			gone, ok := h.closed(made.ID)
			if !ok || gone.ClosedBy != c.by || gone.Model != "opus" || gone.Effort != "high" {
				t.Fatalf("closed record = %v %q model %q effort %q, want %q opus high", ok, gone.ClosedBy, gone.Model, gone.Effort, c.by)
			}
		})
	}
}
