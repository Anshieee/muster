package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/state"
	"github.com/futurelastic/muster/internal/telemetry"
)

// muster #728: finding which runtime holds a session must not capture panes.

func betaRef() fleet.SessionRef { return fleet.SessionRef{Machine: "testbox", ID: "beta"} }

func TestProbeSessionHitIsOneTargetedListingAndNoCapture(t *testing.T) {
	f := threeSessions()
	d := countedDriver(f, telemetry.New())

	if !d.ProbeSession(context.Background(), testCaller, betaRef()) {
		t.Fatal("ProbeSession = false for a live session")
	}
	calls := f.callsSnapshot()
	if len(calls) != 1 || calls[0][0] != "list-panes" || calls[0][1] != "-t" || calls[0][2] != "=beta:" {
		t.Errorf("calls = %v, want one listing targeted at =beta:", calls)
	}
	if got := panesRead(calls); len(got) != 0 {
		t.Errorf("read panes %v, want none", got)
	}
}

// Every answer but "held" is left to State, and leaves nothing behind.
func TestProbeSessionAnswersOnlyHeld(t *testing.T) {
	for name, c := range map[string]struct {
		id       string
		failList bool
	}{
		"never had it":                   {id: "nobody"},
		"a prefix of a name":             {id: "bet"},
		"multiplexer unreadable":         {id: "beta", failList: true},
		"an id that is not a name":       {id: "beta:0"},
		"the reserved sign-in namespace": {id: reservedSignInPrefix + "x"},
		"empty":                          {id: ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := twoSessions()
			f.failList = c.failList
			d := countedDriver(f, telemetry.New())
			ref := fleet.SessionRef{Machine: "testbox", ID: c.id}
			if d.ProbeSession(context.Background(), testCaller, ref) {
				t.Errorf("ProbeSession(%q) = true", c.id)
			}
			if _, seen := d.observed[c.id]; seen {
				t.Errorf("a miss recorded a sighting of %q", c.id)
			}
		})
	}
}

// A session only ever seen through the probe still reads `dead` once it ends,
// not "no such session".
func TestASessionSeenOnlyByTheProbeReadsDeadWhenItEnds(t *testing.T) {
	f := twoSessions()
	d := countedDriver(f, telemetry.New())
	ctx := context.Background()
	if !d.ProbeSession(ctx, testCaller, betaRef()) {
		t.Fatal("ProbeSession = false for a live session")
	}

	f.mu.Lock()
	f.sessions = f.sessions[:1]
	f.mu.Unlock()

	if d.ProbeSession(ctx, testCaller, betaRef()) {
		t.Error("ProbeSession = true for a session that has ended")
	}
	st, err := d.State(ctx, testCaller, betaRef())
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if st.Status != fleet.StatusDead || !strings.Contains(st.Evidence, "/work/beta") {
		t.Errorf("state = %+v, want dead, naming where it was last seen", st)
	}
}

// Close and Rename with no start time corroborate against this driver's own
// sighting, which the State probe used to leave behind.
func TestTheProbeSightingCorroboratesCloseAndRename(t *testing.T) {
	for name, act := range map[string]func(d *Driver) error{
		"close": func(d *Driver) error {
			_, err := d.Close(context.Background(), testCaller, betaRef())
			return err
		},
		"rename": func(d *Driver) error {
			_, err := d.Rename(context.Background(), testCaller, betaRef(), "gamma")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := countedDriver(twoSessions(), telemetry.New())
			if err := act(d); !errors.Is(err, ErrAmbiguousTarget) {
				t.Fatalf("unseen: err = %v, want ErrAmbiguousTarget", err)
			}
			d.ProbeSession(context.Background(), testCaller, betaRef())
			if err := act(d); err != nil {
				t.Errorf("after the probe: %v", err)
			}
		})
	}
}

// The sighting keeps what a screen read saw of the same session, and starts
// again for a different session under the same name.
func TestTheProbeSightingKeepsAnObservationOfTheSameSession(t *testing.T) {
	f := twoSessions()
	d := countedDriver(f, telemetry.New())
	ctx := context.Background()
	if _, err := d.State(ctx, testCaller, betaRef()); err != nil {
		t.Fatalf("State: %v", err)
	}
	before := d.observed["beta"]

	d.ProbeSession(ctx, testCaller, betaRef())
	if got := d.observed["beta"]; got.status != before.status || got.digest != before.digest {
		t.Errorf("observation after the probe = %+v, want %+v kept", got, before)
	}

	f.mu.Lock()
	f.sessions[1].created += 60
	f.mu.Unlock()
	d.ProbeSession(ctx, testCaller, betaRef())
	if got := d.observed["beta"]; got.status != "" || got.digest != "" || got.created.Equal(before.created) {
		t.Errorf("a new session under the name kept the old one's observation: %+v", got)
	}
}

// A sighting read no screen, so nothing that reads a screen or a status may
// take it for an observation.
func TestAProbeSightingIsNotAnObservation(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := countedDriver(twoSessions(), telemetry.New(), WithState(st))
	ctx := context.Background()
	d.ProbeSession(ctx, testCaller, betaRef())

	if got := d.screenSince("beta"); !got.IsZero() {
		t.Errorf("screenSince = %v, want zero: no screen was read", got)
	}
	if idle, _ := d.idleBeforeSend("beta"); idle {
		t.Error("idleBeforeSend = true on a sighting")
	}
	working := observation{status: fleet.StatusWorking, at: time.Unix(1785760000, 0)}
	if start, clean := turnTracking(d.observed["beta"], true, working); !start.IsZero() || !clean.IsZero() {
		t.Errorf("turnTracking after a sighting = %v, %v; want no turn start", start, clean)
	}

	since := time.Unix(1785700000, 0).UTC()
	d.saveRecords(map[string]sessionRecord{"beta": {Status: string(fleet.StatusIdle), StatusSince: since}})
	d.noteStatuses(map[string]observation{"beta": d.observed["beta"]})
	if rec := d.loadRecords()["beta"]; rec.Status != string(fleet.StatusIdle) || !rec.StatusSince.Equal(since) {
		t.Errorf("record after a sighting = %+v, want the kept status and since", rec)
	}
}

// A targeted "=name:" is routed to the server that holds the name.
func TestAWindowTargetIsRoutedByItsSessionName(t *testing.T) {
	d := countedDriver(twoSessions(), telemetry.New(), WithServer("muster-test"))
	d.def.setNames(map[string]bool{"beta": true})
	toDefault, _, err := d.routeArgs(context.Background(), []string{"list-panes", "-t", "=beta:"})
	if err != nil || !toDefault {
		t.Errorf("routeArgs = %v, %v; want the default server", toDefault, err)
	}
}

// The whole bare read: with two local runtimes it costs one targeted listing
// more than naming the runtime, and no extra capture.
func TestABareReadCostsOneTargetedListingMoreThanANamedOne(t *testing.T) {
	f := threeSessions()
	d := countedDriver(f, telemetry.New())
	svc := service.New("testbox")
	if err := svc.RegisterLocalDriver("tmux", d); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterLocalDriver("other", &stub.Driver{DeadlineMs: 200}); err != nil {
		t.Fatal(err)
	}
	const token = "test-token"
	srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: token}))
	t.Cleanup(srv.Close)

	read := func(query string) [][]string {
		t.Helper()
		before := len(f.callsSnapshot())
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/machines/testbox/sessions/beta"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var s fleet.Session
		if err := json.NewDecoder(resp.Body).Decode(&s); err != nil || resp.StatusCode != http.StatusOK || s.ID != "beta" {
			t.Fatalf("GET%s = %d %+v (%v)", query, resp.StatusCode, s, err)
		}
		return f.callsSnapshot()[before:]
	}

	// The first read warms what a later one reuses (the conversation lookup).
	read("?runtime=tmux")
	named := read("?runtime=tmux")
	bare := read("")

	if listings(bare) != listings(named)+1 {
		t.Errorf("listings: bare %d, named %d; want one more (the probe)", listings(bare), listings(named))
	}
	if got, want := len(panesRead(bare)), len(panesRead(named)); got != want {
		t.Errorf("panes read: bare %d, named %d; want the same", got, want)
	}
	if len(bare) == 0 || bare[0][1] != "-t" {
		t.Errorf("the probe was not the targeted listing: %v", bare)
	}
}

var _ driver.SessionProber = (*Driver)(nil)
