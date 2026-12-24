package remote

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #757: a peer's Retry-After is carried for the relaying service to send
// on, and only a plain, bounded number of seconds.
func TestDecodeErrorReadsRetryAfter(t *testing.T) {
	for header, want := range map[string]time.Duration{
		"7": 7 * time.Second, "": 0, "-1": 0, "soon": 0, "999999999": 0,
	} {
		resp := &http.Response{
			StatusCode: http.StatusGatewayTimeout, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(`{"error":{"kind":"unreachable","message":"x","retryable":true}}`)),
		}
		if header != "" {
			resp.Header.Set("Retry-After", header)
		}
		fe, ok := decodeError(resp, "peer").(*fleet.Error)
		if !ok || fe.RetryAfter != want {
			t.Errorf("Retry-After %q read as %+v, want %v", header, fe, want)
		}
	}
}
