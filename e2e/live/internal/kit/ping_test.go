package kit

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runPingCommand serves one answer and runs the sender's ping command in a real
// shell the way a session's agent would, returning what the command printed. It
// needs no fleet: a local test server stands in for the service and the
// credential is a temp file.
func runPingCommand(t *testing.T, status int, reply string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()

	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("session-token"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}

	cmd := exec.Command("sh", "-c", PingCommand(srv.URL+"/input", "nonce123"))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), SessionCredEnv + "=" + token}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ping command failed: %v\n%s", err, out)
	}
	return string(out)
}

func TestPingCommandDelivered(t *testing.T) {
	for _, outcome := range []string{"queued", "submitted", "deferred"} {
		t.Run(outcome, func(t *testing.T) {
			out := runPingCommand(t, 200, `{"outcome":"`+outcome+`"}`)
			if !strings.Contains(out, "DELIVERED-nonce123") {
				t.Fatalf("outcome %s printed %q, want DELIVERED-nonce123", outcome, out)
			}
		})
	}
}

// A refused send is a 200 with outcome refused. The old command read any 200 as
// a delivery and the case then waited out the budget for a record that never
// arrived; it must now be reported as a failure carrying the reason.
func TestPingCommandRefused200(t *testing.T) {
	out := runPingCommand(t, 200, `{"outcome":"refused","reason":"session is busy"}`)
	if strings.Contains(out, "DELIVERED") {
		t.Fatalf("a 200 refusal was read as a delivery: %q", out)
	}
	if !strings.Contains(out, "FAILED-nonce123-200-") {
		t.Fatalf("refusal printed %q, want FAILED-nonce123-200-…", out)
	}
	if !strings.Contains(out, "session is busy") {
		t.Fatalf("refusal lost its reason: %q", out)
	}
}

func TestPingCommand403(t *testing.T) {
	out := runPingCommand(t, 403, `{"outcome":"refused","reason":"forbidden"}`)
	if strings.Contains(out, "DELIVERED") {
		t.Fatalf("a 403 was read as a delivery: %q", out)
	}
	if !strings.Contains(out, "FAILED-nonce123-403-") {
		t.Fatalf("a 403 printed %q, want FAILED-nonce123-403-…", out)
	}
}

// A 200 whose outcome is not one of the accepted three (a stalled or ended
// session) is a failure too, not a delivery.
func TestPingCommandUnacceptedOutcome(t *testing.T) {
	out := runPingCommand(t, 200, `{"outcome":"stalled","reason":"no output for the bound"}`)
	if strings.Contains(out, "DELIVERED") {
		t.Fatalf("a stalled 200 was read as a delivery: %q", out)
	}
	if !strings.Contains(out, "FAILED-nonce123-200-") {
		t.Fatalf("stalled printed %q, want FAILED-nonce123-200-…", out)
	}
}
