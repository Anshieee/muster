package remote

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/service"
)

// muster #744: a peer says "I have no such route" either with a bare 404 or 405,
// as a build that predates the envelope does, or with a marked envelope. Both are
// read the same way, and no ordinary refusal is.

const (
	markedNotFound = `{"error":{"kind":"not_found","reason":"no-such-route","message":"m","retryable":false}}`
	markedMethod   = `{"error":{"kind":"invalid","reason":"method-not-allowed","message":"m","retryable":false}}`
	noSuchSession  = `{"error":{"kind":"not_found","message":"no session","retryable":false}}`
)

func peerAnswer(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestRouteMissing_BareAndMarked(t *testing.T) {
	for _, one := range []struct {
		name    string
		status  int
		body    string
		missing bool
	}{
		{"bare 404", 404, "404 page not found\n", true},
		{"bare 405", 405, "Method Not Allowed\n", true},
		{"marked 404", 404, markedNotFound, true},
		{"marked 405", 405, markedMethod, true},
		{"an unknown session", 404, noSuchSession, false},
	} {
		if got := routeMissing(decodeError(peerAnswer(one.status, one.body), "peerbox")); got != one.missing {
			t.Errorf("%s: routeMissing = %v, want %v", one.name, got, one.missing)
		}
	}
}

// What this build really answers for a route it does not have is read as one.
func TestRouteMissing_ReadsThisBuildsOwnRefusal(t *testing.T) {
	mux := service.NewMux(service.New("peerbox"), service.Config{Token: "t"})
	for _, one := range []struct{ method, path string }{
		{http.MethodGet, "/v1/machines/peerbox/sessions/s1/a-route-added-later"},
		{http.MethodPatch, "/v1/machines/peerbox/sessions/s1"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(one.method, one.path, nil))
		if err := decodeError(rec.Result(), "peerbox"); !routeMissing(err) {
			t.Errorf("%s %s: %v is not read as a missing route", one.method, one.path, err)
		}
	}
}

func TestAPeerWithoutTheRouteIsUnsupported_BothForms(t *testing.T) {
	calls := map[string]func(*Driver, fleet.SessionRef) error{
		"turns": func(d *Driver, ref fleet.SessionRef) error {
			_, err := d.Turns(context.Background(), caller, ref, fleet.TurnsQuery{})
			return err
		},
		"composer": func(d *Driver, ref fleet.SessionRef) error {
			_, err := d.Composer(context.Background(), caller, ref)
			return err
		},
		"holds": func(d *Driver, ref fleet.SessionRef) error {
			_, err := d.Holds(context.Background(), caller, ref)
			return err
		},
	}
	for name, call := range calls {
		for form, body := range map[string]string{"bare": "404 page not found\n", "marked": markedNotFound} {
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, body)
			}))
			err := call(New("peerbox", peer.URL), fleet.SessionRef{Machine: "peerbox", ID: "s1"})
			peer.Close()
			var fe *fleet.Error
			unsupported := errors.Is(err, driver.ErrUnsupported) ||
				(errors.As(err, &fe) && fe.Kind == fleet.ErrorUnsupported)
			if !unsupported {
				t.Errorf("%s, %s form: %v, want unsupported", name, form, err)
			}
		}
	}
}
