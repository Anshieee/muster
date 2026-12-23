package service

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// A registered driver whose runtime binary is a version the service does not
// support is not an available runtime (muster #667). Like the agent-program
// check (#342), this is asked of the driver on every list, health read and
// create, so installing a supported build makes the runtime available again
// without a restart. The driver here is the opencode one's shape: it registers,
// it can create, and it can say whether its binary is a version this service
// supports.

// versionDriver is a stub whose runtime version the test makes unsupported.
type versionDriver struct {
	idDriver
	refused atomic.Bool
	asked   atomic.Int32
}

func (v *versionDriver) RuntimeRefusal(context.Context) (fleet.UnavailableCause, string, bool) {
	v.asked.Add(1)
	if !v.refused.Load() {
		return "", "", false
	}
	return fleet.CauseUnsupportedVersion,
		"the opencode runtime on this machine is version 2.6.5, and this service supports 1.19.4 or newer, but older than 2.0.0, or exactly 2.6.6", true
}

func newVersionService(t *testing.T) (*Service, *versionDriver, *idDriver) {
	t.Helper()
	svc := New("test-machine")
	ok := &idDriver{Driver: stub.Driver{DeadlineMs: 200}}
	bad := &versionDriver{idDriver: idDriver{Driver: stub.Driver{DeadlineMs: 200}}}
	if err := svc.RegisterLocalDriver("rt-ok", ok); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterLocalDriver("rt-bad", bad); err != nil {
		t.Fatal(err)
	}
	return svc, bad, ok
}

func TestRuntimeVersion_RowIsUnavailableUnsupportedVersion(t *testing.T) {
	svc, bad, _ := newVersionService(t)
	bad.refused.Store(true)

	rows := runtimeRows(t, svc)
	row, idx := findRow(rows, "rt-bad")
	if idx < 0 {
		t.Fatalf("rows = %+v, want rt-bad listed", rows)
	}
	if row.Status != fleet.RuntimeUnavailable || row.Cause != fleet.CauseUnsupportedVersion {
		t.Errorf("rt-bad = %+v, want unavailable / unsupported-version", row)
	}
	if !strings.Contains(row.Reason, "2.6.5") || strings.Contains(row.Reason, "/") {
		t.Errorf("reason = %q, want a sentence naming the version and no path", row.Reason)
	}
	if okRow, i := findRow(rows, "rt-ok"); i < 0 || !okRow.Available() || i > idx {
		t.Errorf("rt-ok = %+v at %d; want it available and listed before the unavailable row at %d", okRow, i, idx)
	}
}

func TestRuntimeVersion_BecomesAvailableWithoutARestart(t *testing.T) {
	svc, bad, _ := newVersionService(t)
	bad.refused.Store(true)
	if row, _ := findRow(runtimeRows(t, svc), "rt-bad"); row.Available() {
		t.Fatalf("rt-bad = %+v, want unavailable while the version is unsupported", row)
	}
	bad.refused.Store(false)
	row, _ := findRow(runtimeRows(t, svc), "rt-bad")
	if !row.Available() || row.Cause != "" || row.Reason != "" {
		t.Errorf("rt-bad = %+v, want available with no cause once a supported version is installed", row)
	}
}

func TestRuntimeVersion_CreateIsRefusedBeforeTheDriverIsAsked(t *testing.T) {
	svc, bad, _ := newVersionService(t)
	bad.refused.Store(true)
	srv := newServer(svc, t)

	resp, env := createOn(t, srv, "rt-bad")
	if resp.StatusCode != http.StatusNotImplemented || env.Error.Kind != fleet.ErrorUnsupported ||
		env.Error.Retryable || env.Error.Reason != fleet.ReasonRuntimeUnavailable {
		t.Errorf("create: status %d, %+v; want 501 unsupported, not retryable, runtime-unavailable", resp.StatusCode, env.Error)
	}
	if !strings.Contains(env.Error.Message, "2.6.5") {
		t.Errorf("message = %q, want it to name the unsupported version", env.Error.Message)
	}
	if bad.created != 0 {
		t.Errorf("the driver was asked to create %d sessions it could not run", bad.created)
	}

	bad.refused.Store(false)
	req := authedRequest(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", []byte(`{"cwd":"/tmp","runtime":"rt-bad"}`))
	req.Header.Set("Idempotency-Key", "k-after-supported-version")
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	if r2.StatusCode >= 400 || bad.created != 1 {
		t.Errorf("after a supported version: status %d, created %d; want the create served", r2.StatusCode, bad.created)
	}
}

func TestRuntimeVersion_HealthSaysSo(t *testing.T) {
	svc, bad, _ := newVersionService(t)
	bad.refused.Store(true)
	srv := newServer(svc, t)

	var body struct {
		Drivers []struct {
			Runtime fleet.RuntimeId        `json:"runtime"`
			Status  fleet.RuntimeStatus    `json:"status"`
			Cause   fleet.UnavailableCause `json:"cause"`
		} `json:"drivers"`
	}
	getJSON(t, srv, "/v1/health", &body)
	if len(body.Drivers) != 2 || body.Drivers[0].Runtime != "rt-ok" ||
		body.Drivers[1].Runtime != "rt-bad" || body.Drivers[1].Status != fleet.RuntimeUnavailable ||
		body.Drivers[1].Cause != fleet.CauseUnsupportedVersion {
		t.Errorf("drivers = %+v, want rt-ok then rt-bad unavailable / unsupported-version", body.Drivers)
	}
}

// versionReviveDriver is a revivable driver whose runtime is unsupported, so
// the same refusal a create gets must reach a revive (muster #667).
type versionReviveDriver struct {
	*reviveDriver
	refused atomic.Bool
}

func (v *versionReviveDriver) RuntimeRefusal(context.Context) (fleet.UnavailableCause, string, bool) {
	if !v.refused.Load() {
		return "", "", false
	}
	return fleet.CauseUnsupportedVersion,
		"the opencode runtime on this machine is version 2.6.5, and this service supports 1.19.4 or newer, but older than 2.0.0, or exactly 2.6.6", true
}

func TestRuntimeVersion_ReviveIsRefused(t *testing.T) {
	d := &versionReviveDriver{reviveDriver: newReviveDriver()}
	d.refused.Store(true)
	srv := rcServer(t, d, Config{Token: testToken, AllowLocalMutations: true})

	code, body := reviveRequest(t, srv, testToken, "testbox", `{"env":{"A":"b"}}`)
	if code != http.StatusNotImplemented {
		t.Fatalf("revive → %d %s; want 501", code, body)
	}
	for _, want := range []string{`"kind":"unsupported"`, `"reason":"runtime-unavailable"`, "2.6.5"} {
		if !strings.Contains(body, want) {
			t.Errorf("revive body %s lacks %s", body, want)
		}
	}
	if len(d.calls) != 0 {
		t.Errorf("the driver's Revive ran %d times despite the refusal", len(d.calls))
	}
}
