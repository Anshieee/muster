package e2efake

// The harness: a real service and its HTTP routes over one runtime's driver,
// driven by one principal. It opens no feed; it waits by reading the session.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/state"
)

// Runtime is one engine version the contract runs against.
type Runtime interface {
	Name() string
	// Start makes a fresh engine that plays sc. It may skip.
	Start(t *testing.T, sc Scenario) Backend
}

// Backend is one started engine and what reaches it.
type Backend interface {
	// Root is the scratch directory the engine lives in.
	Root() string
	RuntimeID() fleet.RuntimeId
	// CreateFields are the create body's fields only this runtime needs.
	CreateFields() map[string]any
	// Driver returns a new driver over the same state on each call.
	Driver(t *testing.T) (d driver.Driver, stop func())
	Release(barrier string)
	// Writes is every request or keystroke that changed something in the engine,
	// oldest first; Answers the choices given to its asks.
	Writes(t *testing.T) []string
	Answers(t *testing.T) []int
}

var runtimes []Runtime

func registerRuntime(r Runtime) { runtimes = append(runtimes, r) }

const (
	contractMachine = "owner"
	contractToken   = "contract-token"
	// waitLimit is how long a wait for a state may take before the case fails.
	// It is a bound on a failure, not a pause.
	waitLimit = 60 * time.Second
)

type harness struct {
	t    *testing.T
	be   Backend
	cwd  string
	id   string
	svc  *service.Service
	srv  *httptest.Server
	stop func()
}

func newHarness(t *testing.T, rt Runtime, sc Scenario) *harness {
	t.Helper()
	be := rt.Start(t, sc)
	h := &harness{t: t, be: be, cwd: filepath.Join(be.Root(), "work")}
	if err := os.MkdirAll(h.cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	h.open()
	t.Cleanup(h.shut)
	return h
}

// open starts a service and a driver over whatever state is there.
func (h *harness) open() {
	h.t.Helper()
	store, err := state.Open(filepath.Join(h.be.Root(), "service-state"))
	if err != nil {
		h.t.Fatal(err)
	}
	svc, err := service.NewWithState(contractMachine, store)
	if err != nil {
		h.t.Fatal(err)
	}
	d, stopDriver := h.be.Driver(h.t)
	if err := svc.RegisterLocalDriver(h.be.RuntimeID(), d); err != nil {
		stopDriver()
		h.t.Fatal(err)
	}
	h.svc = svc
	h.srv = httptest.NewServer(service.NewMux(svc, service.Config{Principals: []service.Principal{{
		Name: "tester", Token: contractToken,
		Grants: []service.Grant{service.GrantRead, service.GrantCreate, service.GrantSend,
			service.GrantInterrupt, service.GrantClose, service.GrantRecord, service.GrantHumanRelay},
	}}}))
	srv := h.srv
	h.stop = func() {
		srv.Close()
		if err := svc.Close(); err != nil {
			h.t.Errorf("closing the service: %v", err)
		}
		stopDriver()
	}
}

func (h *harness) shut() {
	if h.stop != nil {
		h.stop()
		h.stop = nil
	}
}

// restart is a new service and a new driver over the same state.
func (h *harness) restart() {
	h.t.Helper()
	h.shut()
	h.open()
}

type answer struct {
	status int
	body   []byte
}

func (a answer) String() string { return fmt.Sprintf("%d %s", a.status, bytes.TrimSpace(a.body)) }

// request does one HTTP call. A transport failure ends the case: it is never a
// result.
func (h *harness) request(method, path string, body any, header ...string) answer {
	h.t.Helper()
	var in io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		in = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.srv.URL+path, in)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+contractToken)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		h.t.Fatalf("%s %s: reading the answer: %v", method, path, err)
	}
	return answer{res.StatusCode, raw}
}

// into decodes a 2xx answer; anything else ends the case.
func (h *harness) into(a answer, what string, out any) {
	h.t.Helper()
	if a.status/100 != 2 {
		h.t.Fatalf("%s: %s", what, a)
	}
	if err := json.Unmarshal(a.body, out); err != nil {
		h.t.Fatalf("%s: %v: %s", what, err, a)
	}
}

func (h *harness) sessionPath(rest string) string {
	return "/v1/machines/" + contractMachine + "/sessions/" + h.id + rest
}

func (h *harness) create() {
	h.t.Helper()
	body := map[string]any{"cwd": h.cwd, "name": "contract", "runtime": h.be.RuntimeID()}
	for k, v := range h.be.CreateFields() {
		body[k] = v
	}
	var sess fleet.Session
	h.into(h.request("POST", "/v1/machines/"+contractMachine+"/sessions", body, "Idempotency-Key", "contract-create"),
		"create", &sess)
	h.id = sess.ID
}

// send sends text and returns the receipt.
func (h *harness) send(text string) fleet.DeliveryReceipt {
	h.t.Helper()
	var r fleet.DeliveryReceipt
	h.into(h.request("POST", h.sessionPath("/input"), map[string]any{"text": text}), "send "+text, &r)
	return r
}

// sendQueued is send where anything but an accepted message ends the case.
func (h *harness) sendQueued(text string) {
	h.t.Helper()
	if r := h.send(text); r.Outcome != fleet.OutcomeQueued {
		h.t.Fatalf("send %q: outcome %q, want %q: %s", text, r.Outcome, fleet.OutcomeQueued, r.Reason)
	}
}

func (h *harness) state() fleet.SessionState {
	h.t.Helper()
	var s struct {
		State fleet.SessionState `json:"state"`
	}
	h.into(h.request("GET", h.sessionPath(""), nil), "session read", &s)
	return s.State
}

// await reads the session until it has the status.
func (h *harness) await(want fleet.Status) fleet.SessionState {
	h.t.Helper()
	deadline := time.Now().Add(waitLimit)
	for {
		st := h.state()
		if st.Status == want {
			return st
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("the session is %q (%s), never %q", st.Status, st.Evidence, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ask sends one prompt and waits for its turn to end.
func (h *harness) ask(text string) fleet.SessionState {
	h.t.Helper()
	h.sendQueued(text)
	return h.await(fleet.StatusIdle)
}

// rawReading is what the two read routes answered.
type rawReading struct{ record, turns []byte }

func (h *harness) read() rawReading {
	h.t.Helper()
	rec, trn := h.request("GET", h.sessionPath("/record"), nil), h.request("GET", h.sessionPath("/turns"), nil)
	if rec.status != http.StatusOK || trn.status != http.StatusOK {
		h.t.Fatalf("a read failed:\nrecord %s\nturns %s", rec, trn)
	}
	return rawReading{rec.body, trn.body}
}

// checkNoProcessLeft fails for every stand-in still running, and stops it.
func checkNoProcessLeft(t *testing.T, pids []int) {
	t.Helper()
	for _, pid := range pids {
		p, err := os.FindProcess(pid)
		if err != nil {
			continue
		}
		if p.Signal(syscall.Signal(0)) == nil {
			t.Errorf("a stand-in engine (process %d) was left running", pid)
			_ = p.Kill()
		}
	}
}
