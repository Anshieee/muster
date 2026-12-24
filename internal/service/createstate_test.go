package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// createStateDriver creates a session and leaves its State for the service to
// read, which state answers (muster #774).
type createStateDriver struct {
	stub.Driver
	state func(ctx context.Context) (fleet.SessionState, error)
}

func (d *createStateDriver) Create(_ context.Context, _ fleet.Request, _ string, spec fleet.SessionSpec) (fleet.Session, error) {
	return fleet.Session{SessionRef: fleet.SessionRef{Machine: "testbox", ID: "s1"}, Cwd: spec.Cwd}, nil
}

func (d *createStateDriver) State(ctx context.Context, _ fleet.Request, _ fleet.SessionRef) (fleet.SessionState, error) {
	return d.state(ctx)
}

func readWhole(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// A create whose state cannot be read still answers a body that decodes, names
// the session and carries a valid status (muster #774).
func TestCreate_AStateThatCannotBeReadAnswersUnknown(t *testing.T) {
	cases := []struct {
		name  string
		state func(context.Context) (fleet.SessionState, error)
		want  fleet.Status
		why   string
	}{
		{"the read fails", func(context.Context) (fleet.SessionState, error) {
			return fleet.SessionState{}, errors.New("the screen could not be captured")
		}, fleet.StatusUnknown, "the screen could not be captured"},
		{"the read runs out of time", func(ctx context.Context) (fleet.SessionState, error) {
			<-ctx.Done()
			return fleet.SessionState{}, ctx.Err()
		}, fleet.StatusUnknown, context.DeadlineExceeded.Error()},
		// What the terminal runtime answers when the process exited at once and
		// took its server with it: an id it has never observed.
		{"the session died at once", func(context.Context) (fleet.SessionState, error) {
			return fleet.SessionState{}, fleet.ErrNoSuchSession
		}, fleet.StatusUnknown, fleet.ErrNoSuchSession.Error()},
		{"the read names no status", func(context.Context) (fleet.SessionState, error) {
			return fleet.SessionState{}, nil
		}, fleet.StatusUnknown, "named no status"},
		{"the read names no confidence", func(context.Context) (fleet.SessionState, error) {
			return fleet.SessionState{Status: fleet.StatusIdle}, nil
		}, fleet.StatusUnknown, "no confidence"},
		{"the session is seen dead", func(context.Context) (fleet.SessionState, error) {
			return fleet.InferredState(fleet.StatusDead, "it ended", nil), nil
		}, fleet.StatusDead, "it ended"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := createServer(t, &createStateDriver{Driver: stub.Driver{DeadlineMs: 200}, state: c.state})

			req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/testbox/sessions",
				strings.NewReader(`{"cwd":"/tmp","name":"s1"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer tok")
			req.Header.Set("Idempotency-Key", "k-774")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body := readWhole(t, resp)
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("status = %d, want 201; body %q", resp.StatusCode, body)
			}
			var got fleet.Session
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatalf("decode: %v; body %q", err, body)
			}
			if got.ID != "s1" {
				t.Errorf("id = %q, want s1", got.ID)
			}
			if got.State.Status != c.want {
				t.Errorf("status = %q, want %q", got.State.Status, c.want)
			}
			if !strings.Contains(got.State.Evidence, c.why) {
				t.Errorf("evidence = %q, want it to say %q", got.State.Evidence, c.why)
			}
		})
	}
}

// A value that will not encode is an error answer and a log line, never a
// success with no body (muster #774).
func TestWriteJSON_AValueThatWillNotEncodeIsAnErrorAndIsLogged(t *testing.T) {
	logs := captureAuditLog(t)
	rec := httptest.NewRecorder()

	writeJSON(rec, http.StatusCreated, fleet.Session{SessionRef: fleet.SessionRef{Machine: "testbox", ID: "s1"}})

	if rec.Code < 400 {
		t.Fatalf("status = %d, want an error status; body %q", rec.Code, rec.Body)
	}
	var env fleet.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v; body %q", err, rec.Body)
	}
	if env.Error.Kind != fleet.ErrorUnreachable || env.Error.Retryable {
		t.Errorf("error = %+v, want unreachable and not retryable", env.Error)
	}
	if !strings.Contains(logs.String(), "is not a valid Status") {
		t.Errorf("the encoder's error is not logged: %q", logs.String())
	}
}
