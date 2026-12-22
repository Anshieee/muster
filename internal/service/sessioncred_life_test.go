package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// muster #637, the end of a credential's life. These tests are about ORDER:
// which of two things that happen at nearly the same moment decides whether a
// credential dies. The four Done-when tests show a credential ends with its
// session; these show it ends with THIS session and not the next one that
// happens to reach the same name first.
//
// They drive the wiring directly (ListSessions, not the HTTP list) so the
// snapshot cache cannot answer a read and skip the reconcile the test is about.

// mintSettledToken mints a credential for id and settles it with Leave: the
// record is no longer open, but it does NOT end an earlier holder of the same
// id. That is the order a test wants when it is the EXIT or the LISTING that
// must end the old credential, not the new session's own arrival. It takes no
// *testing.T so a driver fixture can call it off the test goroutine.
func mintSettledToken(store *sessioncred.Store, rt fleet.RuntimeId, id string) (string, error) {
	p, err := store.Mint(rt)
	if err != nil {
		return "", err
	}
	if err := p.Bind(id); err != nil {
		return "", err
	}
	p.Leave()
	raw, err := os.ReadFile(p.Path())
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// mintSettled is mintSettledToken for the test goroutine.
func mintSettled(t *testing.T, store *sessioncred.Store, rt fleet.RuntimeId, id string) string {
	t.Helper()
	token, err := mintSettledToken(store, rt, id)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// placeSession puts a live session under id in the fixture's runtime, with a
// chosen start time — the way a recycled id, a relaunch, or a create landing
// mid-close would show up in the next listing.
func placeSession(d *labelDriver, id string, started time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ts := started
	d.sessions[id] = fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "test-machine", ID: id},
		StartedAt:  &ts,
		State:      fleet.ObservedState(fleet.StatusIdle, "placed", nil),
	}
}

// listForWiring runs one local listing straight through the service, which is
// where a captured exit ends a credential and a complete listing reconciles
// what remains. The HTTP list can be answered from a snapshot; this cannot.
func listForWiring(t *testing.T, svc *Service, filter driver.ListFilter) {
	t.Helper()
	if _, err := svc.ListSessions(context.Background(), fleet.Request{}, ScopeLocal, filter, 2*time.Second); err != nil {
		t.Fatalf("listing: %v", err)
	}
}

// whoamiOK reports whether a credential still resolves to a live session.
func whoamiOK(t *testing.T, srv *httptest.Server, token string) bool {
	t.Helper()
	code, _ := labelCall(t, http.MethodGet, srv.URL+"/v1/whoami", token, nil, nil)
	return code == http.StatusOK
}

// A captured exit is applied BEFORE the listing's reconcile, so a dead run's
// record is gone before any move could hand it to a live session. The trap: a
// DIFFERENT live session shares the dead run's exact start time, which is
// precisely the shape a reconcile-by-absence moves an orphan onto. If the order
// were reversed, the exit would find nothing at the dead name and its credential
// would live on under the imposter.
func TestSessionCredential_ExitEndsBeforeTheListingMoves(t *testing.T) {
	d := newLabelDriver()
	svc, srv, store := sessionCredServer(t, d)
	sess, rt, token := mintForSession(t, srv, store)

	// The first complete listing teaches the record the run's start time.
	listForWiring(t, svc, driver.ListFilter{})
	if store.PathFor(rt, sess.ID) == "" {
		t.Fatal("the credential is not live after the first listing")
	}
	start := *sess.StartedAt

	// The session exits; a different session with the same start time is live.
	d.exitVia(sess.ID, 0, "")
	placeSession(d, "spare", start)

	listForWiring(t, svc, driver.ListFilter{})

	if _, ok := store.Lookup(token); ok {
		t.Fatal("the dead run's credential survived — the listing reconciled before the exit was applied")
	}
}

// A session that takes the same name AFTER the old one exited must keep its own
// credential: the exit's time is the old run's, and End spares anything that
// claimed the name later.
func TestSessionCredential_LateExitDoesNotEndTheNextSession(t *testing.T) {
	d := newLabelDriver()
	svc, srv, store := sessionCredServer(t, d)
	sess, rt, token := mintForSession(t, srv, store)
	if sess.StartedAt == nil {
		t.Fatal("the created session carries no start time")
	}

	d.exitVia(sess.ID, 0, "")
	time.Sleep(5 * time.Millisecond) // the new run claims the name strictly after the exit

	next := mintSettled(t, store, rt, sess.ID)
	placeSession(d, sess.ID, *sess.StartedAt)

	listForWiring(t, svc, driver.ListFilter{})

	if _, ok := store.Lookup(token); ok {
		t.Fatal("the earlier run's credential outlived its captured exit")
	}
	if !whoamiOK(t, srv, next) {
		t.Fatal("the exit ended the credential of the session that claimed the name afterwards")
	}
}

// Same, through a rename: a new session is renamed ONTO the dead name after the
// exit, and its credential must survive. The exit names the old id, and the
// rename has already re-stamped the new record's claim time, so End at the old
// exit time spares it.
func TestSessionCredential_LateExitDoesNotEndASessionRenamedOntoTheName(t *testing.T) {
	d := newLabelDriver()
	svc, srv, store := sessionCredServer(t, d)
	first, _, token := mintForSession(t, srv, store)

	d.exitVia(first.ID, 0, "")
	time.Sleep(5 * time.Millisecond)

	second, _, next := mintForSession(t, srv, store)
	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/test-machine/sessions/"+second.ID+"/rename", testToken,
		map[string]any{"name": first.ID}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("rename onto the dead name = %d %s", code, raw)
	}

	listForWiring(t, svc, driver.ListFilter{})

	if _, ok := store.Lookup(token); ok {
		t.Fatal("the dead run's credential survived")
	}
	if !whoamiOK(t, srv, next) {
		t.Fatal("the exit ended the credential of the session renamed onto the dead name")
	}
}

// raceCloseDriver deletes a session the way the fixture does, then — before the
// close's own bookkeeping runs — lets a new session take the name with its own
// credential, standing in for a create that lands the instant Close returns.
type raceCloseDriver struct {
	*labelDriver
	onClose func(id string) (string, error)

	mu   sync.Mutex
	next string
	err  error
}

func (d *raceCloseDriver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	ack, err := d.labelDriver.Close(ctx, req, ref)
	if d.onClose != nil {
		next, merr := d.onClose(ref.ID)
		d.mu.Lock()
		d.next, d.err = next, merr
		d.mu.Unlock()
		placeSession(d.labelDriver, ref.ID, time.Now())
	}
	return ack, err
}

func (d *raceCloseDriver) result() (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.next, d.err
}

// The API's close reads the time BEFORE the driver acts, so a session that takes
// the name while the close runs keeps its credential: End is pinned to the
// earlier moment and spares the later claim. Reading the clock after the close —
// or letting End read it itself — would take the new session's credential.
func TestSessionCredential_CloseSparesASessionCreatedDuringIt(t *testing.T) {
	store := credStoreFor(t, t.TempDir())
	d := &raceCloseDriver{labelDriver: newLabelDriver()}
	svc := New("test-machine")
	svc.SetSessionCredentials(store)
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)

	sess, rt, token := mintForSession(t, srv, store)
	d.onClose = func(id string) (string, error) { return mintSettledToken(store, rt, id) }

	code, raw := labelCall(t, http.MethodDelete,
		srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID, testToken, nil, nil)
	if code != http.StatusAccepted {
		t.Fatalf("close = %d %s", code, raw)
	}

	next, err := d.result()
	if err != nil {
		t.Fatalf("the replacement session: %v", err)
	}
	if _, ok := store.Lookup(token); ok {
		t.Fatal("the closed session's credential survived the close")
	}
	if next == "" {
		t.Fatal("the replacement session minted no credential")
	}
	if _, ok := store.Lookup(next); !ok {
		t.Fatal("the close ended the credential of a session that took the name while it ran")
	}
}

// Only a complete, unfiltered listing taken after the reconcile window closes
// may end a credential by absence. A narrowed listing proves nothing about what
// is gone, and a complete one during startup cannot yet prove a session is gone.
func TestSessionCredential_PartialOrReconcilingListingEndsNothing(t *testing.T) {
	d := newLabelDriver()
	svc, srv, store := sessionCredServer(t, d)
	sess, rt, token := mintForSession(t, srv, store)

	// A first complete listing teaches the record the run's start time.
	listForWiring(t, svc, driver.ListFilter{})
	if store.PathFor(rt, sess.ID) == "" {
		t.Fatal("the credential is not live before the session vanishes")
	}
	d.vanish(sess.ID)

	// A narrowed listing proves nothing about which sessions are gone.
	listForWiring(t, svc, driver.ListFilter{Labels: map[string]string{"issue": "637"}})
	if _, ok := store.Lookup(token); !ok {
		t.Fatal("a filtered listing ended the credential of a session that is still live")
	}

	// Neither does a complete listing taken while the service is reconciling.
	svc.SetReconciling(true)
	listForWiring(t, svc, driver.ListFilter{})
	if _, ok := store.Lookup(token); !ok {
		t.Fatal("a listing during the reconcile window ended a credential")
	}
	svc.SetReconciling(false)

	// The first complete listing after the window closes does end it.
	listForWiring(t, svc, driver.ListFilter{})
	if _, ok := store.Lookup(token); ok {
		t.Fatal("the credential outlived a session gone from a complete listing")
	}
}
