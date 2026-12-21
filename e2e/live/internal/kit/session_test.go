package kit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeFleet is a small stand-in for the service's session endpoints, enough to
// exercise Create/Close/Sweep without a real service.
type fakeFleet struct {
	mu       sync.Mutex
	nextID   int
	byKey    map[string]Session // Idempotency-Key → session already created
	sessions map[string]Session
	calls    []string
}

func newFakeFleet() *fakeFleet {
	return &fakeFleet{byKey: map[string]Session{}, sessions: map[string]Session{}}
}

func (f *fakeFleet) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		var items []Session
		for _, s := range f.sessions {
			items = append(items, s)
		}
		_ = json.NewEncoder(w).Encode(SessionList{Items: items})
	})
	mux.HandleFunc("/v1/machines/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		rest := strings.TrimPrefix(r.URL.Path, "/v1/machines/")
		machine, tail, _ := strings.Cut(rest, "/")
		switch {
		case r.Method == http.MethodPost && tail == "sessions":
			key := r.Header.Get("Idempotency-Key")
			if s, ok := f.byKey[key]; ok {
				_ = json.NewEncoder(w).Encode(s)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.nextID++
			id := fmt.Sprintf("sess-%d", f.nextID)
			labels, _ := body["labels"].(map[string]string)
			if labels == nil {
				raw, _ := body["labels"].(map[string]any)
				labels = map[string]string{}
				for k, v := range raw {
					labels[k] = fmt.Sprint(v)
				}
			}
			s := Session{
				Machine: MachineID(machine), ID: id,
				Runtime: RuntimeID(fmt.Sprint(body["runtime"])),
				Labels:  labels,
				State:   State{Status: "starting"},
			}
			f.sessions[id] = s
			f.byKey[key] = s
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(s)
		case r.Method == http.MethodGet && tail != "sessions":
			s, ok := f.sessions[tail]
			if !ok {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(s)
		case r.Method == http.MethodDelete && tail != "sessions":
			if _, ok := f.sessions[tail]; !ok {
				w.WriteHeader(404)
				return
			}
			delete(f.sessions, tail)
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	})
	return mux
}

func newTestSessions(t *testing.T) (*Sessions, *fakeFleet, func()) {
	t.Helper()
	f := newFakeFleet()
	srv := httptest.NewServer(f.handler())
	s := NewSessions(NewClient(srv.URL, "tok", 5*time.Second), "20261222T051234Z-abcdef")
	return s, f, srv.Close
}

func localCell() Cell {
	return NewCell("machine-a", "machine-a", "claude-code", ModeNone)
}

func TestCreateSendsIdempotencyKeyAndLabels(t *testing.T) {
	s, _, done := newTestSessions(t)
	defer done()
	sess, err := s.Create(context.Background(), CreateOpts{
		Cell:   localCell(),
		Case:   "L1",
		Cwd:    "/tmp/scratch",
		Prompt: "hello",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sess.ID == "" || sess.Machine != "machine-a" {
		t.Fatalf("session = %+v", sess)
	}
	if sess.Labels["e2e-run"] != s.RunID || sess.Labels["e2e-case"] != "L1" {
		t.Fatalf("labels = %v", sess.Labels)
	}
	if got := s.Created(); len(got) != 1 || got[0] != sess.ID {
		t.Fatalf("created = %v", got)
	}
}

func TestCreateReplayWithSameKeyIsOneSession(t *testing.T) {
	s, f, done := newTestSessions(t)
	defer done()
	key := "fixed-key"
	opts := CreateOpts{Cell: localCell(), Case: "L1", IdempotencyKey: key}
	first, err := s.Create(context.Background(), opts)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	second, err := s.Create(context.Background(), opts)
	if err != nil {
		t.Fatalf("replay Create: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("replay made a new session: %s vs %s", first.ID, second.ID)
	}
	if len(f.sessions) != 1 {
		t.Fatalf("server holds %d sessions, want 1", len(f.sessions))
	}
}

func TestCreateSendsPosture(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Session{ID: "sess-1", Machine: "machine-a", Runtime: "claude-code"})
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	if _, err := s.Create(context.Background(), CreateOpts{
		Cell:    localCell(),
		Posture: map[string]any{"attendance": "unattended"},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	posture, ok := body["posture"].(map[string]any)
	if !ok || posture["attendance"] != "unattended" {
		t.Fatalf("create body posture = %v", body["posture"])
	}
}

func TestCreateKeepsStatusOnRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":"grant missing: create"}`)
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	_, err := s.Create(context.Background(), CreateOpts{Cell: localCell()})
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusForbidden {
		t.Fatalf("a refused create should be a *StatusError 403, got %v", err)
	}
}

func TestCreateRefusesAThirdSessionOnOneMachine(t *testing.T) {
	s, _, done := newTestSessions(t)
	defer done()
	for i := 0; i < 2; i++ {
		if _, err := s.Create(context.Background(), CreateOpts{Cell: localCell(), Attempt: i}); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, err := s.Create(context.Background(), CreateOpts{Cell: localCell(), Attempt: 2}); err == nil {
		t.Fatalf("third session on one machine was allowed")
	}
	// A session on another machine is still fine.
	if _, err := s.Create(context.Background(), CreateOpts{Cell: NewCell("machine-b", "machine-b", "claude-code", ModeNone)}); err != nil {
		t.Fatalf("other machine refused: %v", err)
	}
}

func TestCloseForgetsAndTreats404AsSuccess(t *testing.T) {
	s, _, done := newTestSessions(t)
	defer done()
	sess, err := s.Create(context.Background(), CreateOpts{Cell: localCell()})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.Close(context.Background(), "machine-a", sess.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := s.Created(); len(got) != 0 {
		t.Fatalf("close did not forget: %v", got)
	}
	if err := s.Close(context.Background(), "machine-a", sess.ID); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestSweepClosesThisRunAndOldOthers(t *testing.T) {
	s, f, done := newTestSessions(t)
	defer done()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	f.mu.Lock()
	f.sessions["mine"] = Session{ID: "mine", Machine: "machine-a", Labels: map[string]string{"e2e-run": s.RunID}, StartedAt: now.Add(-time.Minute).Format(time.RFC3339Nano)}
	f.sessions["old"] = Session{ID: "old", Machine: "machine-b", Labels: map[string]string{"e2e-run": "20260101T000000Z-aaaaaa"}}
	f.sessions["young"] = Session{ID: "young", Machine: "machine-b", Labels: map[string]string{"e2e-run": "20261222T110000Z-bbbbbb"}}
	f.sessions["notours"] = Session{ID: "notours", Machine: "machine-b", Labels: map[string]string{}}
	f.mu.Unlock()

	res, err := s.Sweep(context.Background(), s.RunID, 90*time.Minute, now)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if res.Closed != 2 {
		t.Errorf("closed = %d, want 2 (this run's and the old one)", res.Closed)
	}
	if res.Left != 1 {
		t.Errorf("left = %d, want 1 (the young other run)", res.Left)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sessions["young"]; !ok {
		t.Errorf("sweep closed a young session of another run")
	}
	if _, ok := f.sessions["notours"]; !ok {
		t.Errorf("sweep touched a session that is not ours")
	}
}

func TestTurnsBuildsSinceQuery(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(Turns{Turns: []Turn{{At: "T", Text: "hi"}}})
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	turns, err := s.Turns(context.Background(), "machine-a", "s1", "cur sor")
	if err != nil {
		t.Fatalf("Turns: %v", err)
	}
	if !strings.Contains(gotQuery, "since=cur") {
		t.Errorf("since not escaped in %q", gotQuery)
	}
	if len(turns.Turns) != 1 || turns.Turns[0].Text != "hi" {
		t.Errorf("turns = %+v", turns)
	}
}

func TestSendDecodesReceipt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"text"`) {
			t.Errorf("send body = %s", body)
		}
		_ = json.NewEncoder(w).Encode(Receipt{Outcome: "delivered", Delivery: Delivery{Route: "auto"}})
	}))
	defer srv.Close()
	s := NewSessions(NewClient(srv.URL, "", time.Second), "run")
	rec, err := s.Send(context.Background(), "machine-a", "s1", "hello")
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if rec.Outcome != "delivered" || rec.Delivery.Route != "auto" {
		t.Fatalf("receipt = %+v", rec)
	}
}

func TestTurnsForAndReplyContains(t *testing.T) {
	turns := &Turns{Turns: []Turn{
		{At: "2026-12-22T05:00:00Z", Text: "old"},
		{At: "2026-12-22T06:00:00Z", Text: "new one"},
	}}
	after := time.Date(2026, 12, 22, 5, 30, 0, 0, time.UTC)
	got := TurnsFor(turns, after)
	if len(got) != 1 || got[0] != "new one" {
		t.Fatalf("TurnsFor = %v", got)
	}
	if !ReplyContains(turns, "new") || ReplyContains(turns, "absent") {
		t.Fatalf("ReplyContains wrong")
	}
}

func TestRunStampTime(t *testing.T) {
	got := runStampTime("20261222T051234Z-abcdef")
	if !got.Equal(time.Date(2026, 12, 22, 5, 12, 34, 0, time.UTC)) {
		t.Fatalf("runStampTime = %v", got)
	}
	if !runStampTime("nonsense").IsZero() {
		t.Fatalf("bad stamp not zero")
	}
}
