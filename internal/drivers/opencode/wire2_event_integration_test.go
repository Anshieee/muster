package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The whole 2.x event path against a stand-in server, end to end: a real SSE
// /api/event connection, the bus's translation (wire2_event.go), and the 1.x
// handling the rest of the driver already had (subscribe.go). wire2_event_test.go
// is the translation table in isolation; this is what a subscription actually
// reports when a 2.x server writes those events.
//
// No real binary is needed: a stand-in server speaks the measured 2.x wire, the
// same reasoning the exchange seam already uses (wire2_exchange_test.go). The
// events are the recorded fixtures' types and shapes (testdata/v2, docs/adr/575).

// wire2BusStandIn is a server that speaks only 2.x for the whole bus path: the
// SSE /api/event stream and the two reads a translated permission event makes
// (docs/adr/575). It answers every other read with an empty object, which no read
// here treats as a fact, so the stand-in never has to model the whole 2.x API.
type wire2BusStandIn struct {
	t  *testing.T
	mu sync.Mutex

	conns map[int]*wire2BusConn
	next  int

	// active and permissions are the bodies served for GET /api/session/active
	// and GET /api/permission/request.
	active      string
	permissions string

	lastUser, lastPass string
}

// wire2BusConn is one open GET /api/event connection.
type wire2BusConn struct {
	events chan string
}

func (s *wire2BusStandIn) serveHTTP(w http.ResponseWriter, r *http.Request) {
	user, pass, _ := r.BasicAuth()
	s.mu.Lock()
	s.lastUser, s.lastPass = user, pass
	active, perms := s.active, s.permissions
	s.mu.Unlock()
	// 2.x always answers to the username the wire names, whatever the driver was
	// configured as (protocol.go, wire2Username).
	if user != wire2Username || pass != "pw" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/event":
		s.handleEvent(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/session/active":
		writeBody(w, active)
	case r.Method == http.MethodGet && r.URL.Path == "/api/permission/request":
		writeBody(w, perms)
	default:
		writeBody(w, `{"data":{}}`)
	}
}

// handleEvent serves GET /api/event as a 2.x runtime does: a text/event-stream of
// {type,data} frames, opened by server.connected. A frame's data is the event's
// payload; the envelope's own id/created/location/durable are 2.x bookkeeping the
// translation does not read.
func (s *wire2BusStandIn) handleEvent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	c := &wire2BusConn{events: make(chan string, 64)}
	s.mu.Lock()
	s.next++
	n := s.next
	s.conns[n] = c
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, n)
		s.mu.Unlock()
	}()
	write := func(frame string) {
		_, _ = fmt.Fprint(w, frame)
		if flusher != nil {
			flusher.Flush()
		}
	}
	write("data: {\"type\":\"server.connected\",\"data\":{}}\n\n")
	for {
		select {
		case frame := <-c.events:
			write(frame)
		case <-r.Context().Done():
			return
		}
	}
}

// emit publishes one 2.x event to every open /api/event connection.
func (s *wire2BusStandIn) emit(typ string, data any) {
	raw, err := json.Marshal(map[string]any{"type": typ, "data": data})
	if err != nil {
		s.t.Fatalf("emit: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		c.events <- "data: " + string(raw) + "\n\n"
	}
}

// setActive / setAsks script the reads a translated permission event makes.
func (s *wire2BusStandIn) setActive(body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = body
}

func (s *wire2BusStandIn) setAsks(body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.permissions = body
}

// openConns reports how many GET /api/event connections are open.
func (s *wire2BusStandIn) openConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

func writeBody(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

// newWire2BusRig builds a driver pointed at a stand-in 2.x server whose bus is
// the point: it is the same WithBaseURL/withSharedWire2 seam the exchange tests
// use, with an /api/event stream behind it.
func newWire2BusRig(t *testing.T) (*Driver, *server, *wire2BusStandIn) {
	t.Helper()
	s := &wire2BusStandIn{t: t, conns: map[int]*wire2BusConn{}, active: `{"data":{}}`, permissions: `{"data":[]}`}
	httpSrv := httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(httpSrv.Close)
	d, err := New(context.Background(), "test-machine",
		WithBaseURL(httpSrv.URL),
		WithCredential("opencode", "pw"),
		withSharedWire2(),
		withStatusTTL(0, 0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.stopFeeds)
	if d.shared.wire != wire2 {
		t.Fatalf("the shared server is not on the 2.x wire: %v", d.shared.wire)
	}
	return d, d.shared, s
}

// attachBus subscribes, waits for the 2.x bus connection, and asserts the driver
// presented the username the 2.x wire names.
func attachBus(t *testing.T, d *Driver, s *wire2BusStandIn) driver.EventStream {
	t.Helper()
	stream := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the 2.x bus connection", func() bool { return s.openConns() == 1 })
	s.mu.Lock()
	user := s.lastUser
	s.mu.Unlock()
	if user != wire2Username {
		t.Fatalf("the bus was opened as %q, want %q", user, wire2Username)
	}
	return stream
}

func TestWire2EventIntegration_ATurnGoesBusyThenIdleOnTheBus(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_1", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	s.emit("session.execution.started", map[string]any{"sessionID": "ses_1"})
	p := statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_1" || p.State.Status != fleet.StatusWorking {
		t.Fatalf("execution.started -> %+v, want working on ses_1", p)
	}

	// A 2.x turn is a sequence of steps. A step opening and closing is the record
	// moving, never the turn ending: no state event comes from it.
	s.emit("session.step.started", map[string]any{"sessionID": "ses_1", "assistantMessageID": "msg_1"})
	s.emit("session.step.ended", map[string]any{"sessionID": "ses_1", "assistantMessageID": "msg_1"})
	silent(t, stream, "a step boundary is not a turn end")

	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_1"})
	p = statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_1" || p.State.Status != fleet.StatusIdle || p.State.LastTurn != nil {
		t.Fatalf("execution.succeeded -> %+v, want idle with no failed turn", p)
	}
}

func TestWire2EventIntegration_AFailedTurnCarriesItsReasonThroughTheIdle(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_1", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	// 2.x names a failure twice: the step failure is the turn's error, and the
	// execution failure is only the idle that ends the turn and carries it back
	// (docs/adr/575). The idle must not announce a turn end before its failure
	// has been read, so the step failure comes first.
	s.emit("session.execution.started", map[string]any{"sessionID": "ses_1"})
	if got := statePayload(t, next(t, stream)).State.Status; got != fleet.StatusWorking {
		t.Fatalf("first = %s, want working", got)
	}
	errObj := map[string]any{"type": "provider.invalid-request", "message": "stub refused"}
	s.emit("session.step.failed", map[string]any{"sessionID": "ses_1", "assistantMessageID": "msg_1", "error": errObj})
	s.emit("session.execution.failed", map[string]any{"sessionID": "ses_1", "error": errObj})

	p := statePayload(t, next(t, stream))
	if p.State.Status != fleet.StatusIdle {
		t.Fatalf("execution.failed -> %s, want idle", p.State.Status)
	}
	if p.State.LastTurn == nil || p.State.LastTurn.Outcome != "failed" {
		t.Fatalf("the idle carried no failed turn: %+v", p.State.LastTurn)
	}
	if want := "provider.invalid-request: stub refused"; p.State.LastTurn.Reason != want {
		t.Errorf("LastTurn.Reason = %q, want %q", p.State.LastTurn.Reason, want)
	}
}

func TestWire2EventIntegration_APermissionAskIsAWaitingPrompt(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_1", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	// The session's own status still reads busy, and the ask is what stops it.
	s.setActive(`{"data":{"ses_1":{"type":"running"}}}`)
	s.setAsks(`{"data":[{"action":"shell","id":"per_1","resources":["echo hi"],"save":["echo *"],"sessionID":"ses_1"}]}`)
	s.emit("permission.asked", map[string]any{"sessionID": "ses_1"})

	p := statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_1" || p.State.Status != fleet.StatusWaitingInput || p.State.WaitingOn != fleet.WaitingPrompt {
		t.Fatalf("permission.asked -> %+v, want waiting-input on a prompt", p)
	}
	if p.State.Prompt == nil || p.State.Prompt.Kind != fleet.PromptToolPermission {
		t.Fatalf("the ask carries no tool-permission prompt: %+v", p.State.Prompt)
	}
	// The state stops the turn on the ask: the ready-made question names it, and
	// the options are the three answering it sends (permission.go, askOptions).
	if want := "the runtime is asking permission to use shell: echo hi"; p.State.Prompt.Question != want {
		t.Errorf("Prompt.Question = %q, want %q", p.State.Prompt.Question, want)
	}
	if len(p.State.Prompt.Options) != 3 {
		t.Errorf("Prompt.Options = %v, want the three an ask is answered with", p.State.Prompt.Options)
	}
	// The ask id 2.x answered with is carried, session id and all: it is what an
	// answer turns back into POST /api/session/{id}/permission/{id}/reply
	// (wire2_ask.go). A 1.x caller answers the ask it was shown, so the id must
	// survive the translation whole.
	if want := encode2xAskID("ses_1", "per_1"); p.State.Prompt.Nonce != want {
		t.Errorf("Prompt.Nonce = %q, want %q", p.State.Prompt.Nonce, want)
	}
}

func TestWire2EventIntegration_AParentsIdleIsHeldWhileItsSubTaskRuns(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_p", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	// 2.x names the parent on the child's session.created. The child is a session
	// of its own, not one this driver holds; its running is the parent's work, so
	// the parent's own turn end must not read as idle while it is still going.
	s.emit("session.created", map[string]any{"sessionID": "ses_c", "parentID": "ses_p"})
	s.emit("session.execution.started", map[string]any{"sessionID": "ses_c"})

	// The parent's turn ends; the child is still running, so nothing is emitted.
	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_p"})
	silent(t, stream, "the parent's idle is held while its sub-task runs")

	// The sub-task ends: now the parent's held idle is released.
	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_c"})
	p := statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_p" || p.State.Status != fleet.StatusIdle {
		t.Fatalf("the released idle -> %+v, want idle on ses_p", p)
	}
}

func TestWire2EventIntegration_AHeldIdleIsDroppedWhenTheParentStartsAgain(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_p", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	s.emit("session.created", map[string]any{"sessionID": "ses_c", "parentID": "ses_p"})
	s.emit("session.execution.started", map[string]any{"sessionID": "ses_c"})

	// The parent's turn ends while the sub-task runs: held.
	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_p"})
	silent(t, stream, "the parent's idle is held while its sub-task runs")

	// The parent starts its next turn: the held idle is stale, whatever the
	// sub-task is doing, because the parent is working again.
	s.emit("session.execution.started", map[string]any{"sessionID": "ses_p"})
	if p := statePayload(t, next(t, stream)); p.Ref.ID != "ses_p" || p.State.Status != fleet.StatusWorking {
		t.Fatalf("the parent's next turn -> %+v, want working on ses_p", p)
	}

	// The sub-task ends; the stale held idle must not be released.
	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_c"})
	silent(t, stream, "the stale held idle is not released when the sub-task ends")

	// The parent's own turn ends with no sub-task left: the idle is real.
	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_p"})
	p := statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_p" || p.State.Status != fleet.StatusIdle {
		t.Fatalf("the parent's own idle -> %+v, want idle on ses_p", p)
	}
}
