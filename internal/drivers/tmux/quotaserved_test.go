package tmux

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// #489: the account block cleared only on a session SEEN working, or on the
// record of a session whose own screen showed a notice. A machine whose
// account had been serving again for hours kept every session reading
// quota_blocked, because no screen held a notice (nobody is consulted) and,
// where one did, a refusal nobody ever resumed answered for the whole fleet.
//
// What these tests drive is the measured shape: a block remembered since T0,
// one session whose record still ends in the refusal, another whose record
// shows a real assistant turn after T0, and nothing reading `working`.

const quotaServedRule = "────────────────────"

// refusalScreen is the screen of a session that was refused and never resumed.
const refusalScreen = "transcript\nYou've hit your session limit · resets 9:50pm (Asia/Saigon)\n" +
	quotaServedRule + "\n❯ \n" + quotaServedRule + "\n"

func syntheticEntry(id string, at time.Time) map[string]any {
	e := cleanTurnEntry(id, at)
	e["message"] = map[string]any{
		"model":   "<synthetic>",
		"content": []map[string]any{{"type": "text", "text": "No response requested."}},
	}
	return e
}

// servedFixture lays down the two records and a driver reading them. alpha is
// listed first and its record ends in the refusal at refusedAt; beta served a
// turn BEFORE the refusal only. The clock is a variable the caller may move.
type servedFixture struct {
	f         *fakeMux
	root      string
	d         *Driver
	refusedAt time.Time
}

func newServedFixture(t *testing.T) *servedFixture {
	t.Helper()
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	refusedAt := sessionStart.Add(10 * time.Minute)
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", refusedAt, "9:50pm (Asia/Saigon)"))
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		cleanTurnEntry("conv-beta", sessionStart.Add(5*time.Minute)))
	d := New("testbox", withExec(f.exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }),
		WithRecordRoot(root))
	return &servedFixture{f: f, root: root, d: d, refusedAt: refusedAt}
}

func (s *servedFixture) list(t *testing.T) fleet.Collection[fleet.Session] {
	t.Helper()
	col, err := s.d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	return col
}

func (s *servedFixture) blocked(t *testing.T) bool {
	t.Helper()
	q, _ := s.d.quotaBlockFor(credentialDefault)
	return q != nil
}

// The headline: a session listed first whose record still ends in the refusal
// must not decide for the fleet, and a block must not outlive a real turn that
// another session completed after it began. #622: clearing the ACCOUNT block
// does not clear alpha's own cut-off — its record still ends in the refusal —
// so alpha keeps reading quota_blocked while the block itself is gone.
func TestQuotaBlockClearsWhenAnySessionsRecordShowsATurnAfterIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// The refused session's screen still shows its notice: nobody types
		// into a session that refused them, so it never changes.
		staleNoticeStaysOnScreen bool
	}{
		{"the stale refusal is flagged first and shadows the rest", true},
		{"no screen shows a notice any more", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServedFixture(t)

			col := s.list(t)
			if !s.blocked(t) {
				t.Fatal("fixture never reached a blocked account; the test proves nothing")
			}
			if q := sessionOf(t, col, "beta").State.Quota; q == nil || !q.Since.Equal(s.refusedAt) || q.CutOffAt != nil {
				t.Fatalf("beta's block = %+v, want the account block dated at the refusal %v with no cut-off of its own", q, s.refusedAt)
			}
			if !tc.staleNoticeStaysOnScreen {
				s.f.setCapture("%1", idleFixtureFor("alpha"))
			}

			// Control: a turn BEFORE the refusal is no proof the account serves now.
			s.list(t)
			if !s.blocked(t) {
				t.Fatal("the block cleared with no turn recorded after it began")
			}

			// beta serves a turn after the refusal. Nothing reads `working`.
			appendRecordLine(t, s.root, "/work/beta", "conv-beta",
				cleanTurnEntry("conv-beta", s.refusedAt.Add(20*time.Minute)))
			col = s.list(t)
			if s.blocked(t) {
				t.Fatal("the block outlived a turn another session completed after it began")
			}
			if q := quotaOnlyOf(col); q != nil {
				t.Errorf("the source still reports a block: %+v", q)
			}
			// beta carries no block now the account block is gone.
			if st := sessionOf(t, col, "beta").State; st.Status != fleet.StatusIdle || st.Quota != nil {
				t.Errorf("beta reads %s with quota %+v, want an idle session with no block", st.Status, st.Quota)
			}
			// alpha's own record still ends in the refusal: its cut-off stands.
			if st := sessionOf(t, col, "alpha💬").State; st.Status != fleet.StatusQuotaBlocked ||
				st.Quota == nil || st.Quota.CutOffAt == nil || !st.Quota.CutOffAt.Equal(s.refusedAt) {
				t.Errorf("alpha reads %s with quota %+v, want its own cut-off dated %v", st.Status, st.Quota, s.refusedAt)
			}

			// And the ACCOUNT block stays cleared: the refusal is older than a
			// turn that was served, so it never re-asserts itself. alpha's own
			// cut-off is unaffected — it outlives the account's recovery.
			for i := 0; i < 3; i++ {
				col = s.list(t)
				if s.blocked(t) {
					t.Fatalf("read %d: the account block re-asserted itself from a refusal older than a turn that was served", i+1)
				}
				if st := sessionOf(t, col, "beta").State; st.Status != fleet.StatusIdle || st.Quota != nil {
					t.Fatalf("read %d: beta reads %s with quota %+v, want an idle session with no block", i+1, st.Status, st.Quota)
				}
			}
		})
	}
}

// quotaOnlyOf is the collection's own answer for the ambient credential: the
// same fact the machine.quota event announces, read the way a caller reads the
// listing.
func quotaOnlyOf(col fleet.Collection[fleet.Session]) *fleet.QuotaBlock {
	for _, src := range col.Sources() {
		for i := range src.Quotas {
			if src.Quotas[i].Credential == credentialDefault {
				return &src.Quotas[i]
			}
		}
	}
	return nil
}

// What does NOT prove the account serves again. Each of these leaves the
// block in force; clearing on any of them would send a supervisor back into a
// refusing account.
func TestQuotaBlockStaysWhenNothingProvesTheAccountServes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines func(s *servedFixture) []map[string]any
		// The case that appends a refusal of beta's own leaves beta cut off;
		// every other case leaves beta with no refusal of its own, so it keeps
		// its own status and merely carries the account block.
		betaCutOff bool
	}{
		{"a turn recorded exactly when the refusal was", func(s *servedFixture) []map[string]any {
			return []map[string]any{cleanTurnEntry("conv-beta", s.refusedAt)}
		}, false},
		{"an entry the runtime composed itself rather than a model answer", func(s *servedFixture) []map[string]any {
			return []map[string]any{syntheticEntry("conv-beta", s.refusedAt.Add(20*time.Minute))}
		}, false},
		{"a turn that was followed by a refusal of its own", func(s *servedFixture) []map[string]any {
			return []map[string]any{
				cleanTurnEntry("conv-beta", s.refusedAt.Add(20*time.Minute)),
				rateLimitEntry("conv-beta", s.refusedAt.Add(25*time.Minute), "9:50pm (Asia/Saigon)"),
			}
		}, true},
		{"a turn whose time cannot be read", func(s *servedFixture) []map[string]any {
			e := cleanTurnEntry("conv-beta", s.refusedAt.Add(20*time.Minute))
			e["timestamp"] = "yesterday-ish"
			return []map[string]any{e}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServedFixture(t)
			s.list(t)
			if !s.blocked(t) {
				t.Fatal("fixture never reached a blocked account; the test proves nothing")
			}
			s.f.setCapture("%1", idleFixtureFor("alpha"))
			for _, line := range tc.lines(s) {
				appendRecordLine(t, s.root, "/work/beta", "conv-beta", line)
			}
			col := s.list(t)
			if !s.blocked(t) {
				t.Fatal("the block cleared without proof the account serves")
			}
			// The account block does not decide a session's own status.
			st := sessionOf(t, col, "beta").State
			if tc.betaCutOff {
				if st.Status != fleet.StatusQuotaBlocked || st.Quota == nil || st.Quota.CutOffAt == nil {
					t.Errorf("beta reads %s with quota %+v, want its own cut-off from the refusal it ended on", st.Status, st.Quota)
				}
			} else if st.Status != fleet.StatusIdle || st.Quota == nil || st.Quota.CutOffAt != nil {
				t.Errorf("beta reads %s with quota %+v, want its own idle status carrying the account block", st.Status, st.Quota)
			}
		})
	}
}

// Newest evidence wins across the whole machine: a turn one session served is
// outranked by a later refusal in another, even when that other session's
// screen shows no notice to flag it.
func TestAServedTurnDoesNotOutrankALaterRefusalInAnotherSession(t *testing.T) {
	s := newServedFixture(t)
	s.list(t)
	if !s.blocked(t) {
		t.Fatal("fixture never reached a blocked account; the test proves nothing")
	}
	s.f.setCapture("%1", idleFixtureFor("alpha"))
	appendRecordLine(t, s.root, "/work/beta", "conv-beta",
		cleanTurnEntry("conv-beta", s.refusedAt.Add(20*time.Minute)))
	appendRecordLine(t, s.root, "/work/alpha", "conv-alpha",
		rateLimitEntry("conv-alpha", s.refusedAt.Add(30*time.Minute), "9:50pm (Asia/Saigon)"))
	s.list(t)
	if !s.blocked(t) {
		t.Fatal("the block cleared on a turn that a later refusal elsewhere had already outlived")
	}

	// And a turn after THAT refusal does clear it.
	appendRecordLine(t, s.root, "/work/beta", "conv-beta",
		cleanTurnEntry("conv-beta", s.refusedAt.Add(40*time.Minute)))
	s.list(t)
	if s.blocked(t) {
		t.Fatal("the block outlived a turn served after the newest refusal on the machine")
	}
}

// A listing that shows only some sessions must not forget what an earlier one
// proved: otherwise the stale notice on the one session a filtered read shows
// re-promotes a block the whole fleet had already outlived.
func TestServedProofSurvivesAListingThatOmitsTheSessionThatServed(t *testing.T) {
	s := newServedFixture(t)
	s.list(t)
	appendRecordLine(t, s.root, "/work/beta", "conv-beta",
		cleanTurnEntry("conv-beta", s.refusedAt.Add(20*time.Minute)))
	s.list(t)
	if s.blocked(t) {
		t.Fatal("fixture never cleared the block; the test proves nothing")
	}

	col, err := s.d.List(context.Background(), testCaller, driver.ListFilter{CwdPrefix: "/work/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if len(col.Items()) != 1 {
		t.Fatalf("filtered listing = %d sessions, want only alpha", len(col.Items()))
	}
	if s.blocked(t) {
		t.Fatal("a listing without the session that served re-promoted a block that had been outlived")
	}
}

// A refusal NEWER than the proof is a fresh refusal: the account served, then
// stopped serving. The block must come back, dated at the new refusal.
func TestARefusalAfterTheProofBlocksAgain(t *testing.T) {
	s := newServedFixture(t)
	s.list(t)
	servedAt := s.refusedAt.Add(20 * time.Minute)
	appendRecordLine(t, s.root, "/work/beta", "conv-beta", cleanTurnEntry("conv-beta", servedAt))
	s.list(t)
	if s.blocked(t) {
		t.Fatal("fixture never cleared the block; the test proves nothing")
	}

	again := servedAt.Add(30 * time.Minute)
	appendRecordLine(t, s.root, "/work/alpha", "conv-alpha", rateLimitEntry("conv-alpha", again, "9:50pm (Asia/Saigon)"))
	s.list(t)
	q, _ := s.d.quotaBlockFor(credentialDefault)
	if q == nil {
		t.Fatal("the account refused again after it had served and nothing said so")
	}
	if !q.Since.Equal(again) {
		t.Errorf("since = %v, want the new refusal %v", q.Since, again)
	}
}

// The event a supervisor acts on: told once that the account refuses, and told
// explicitly when it serves again — by a session's record, with nothing
// working.
func TestSubscribeRetractsABlockWhenARecordShowsTheAccountServing(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	r := &ctlRegistry{}
	root := t.TempDir()
	refusedAt := sessionStart.Add(10 * time.Minute)
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", refusedAt, "9:50pm (Asia/Saigon)"))
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		cleanTurnEntry("conv-beta", sessionStart.Add(5*time.Minute)))
	d := New("testbox", withExec(f.exec), withCtlDialer(r.dial), WithRecordRoot(root),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }))

	s, err := d.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	fire(r.contentFor("alpha💬"), "output")
	p, ok := awaitQuota(t, s)
	if !ok || !p.Blocked {
		t.Fatalf("the account was refusing work and the stream never said so (got %+v, %v)", p, ok)
	}

	f.setCapture("%1", idleFixtureFor("alpha"))
	appendRecordLine(t, root, "/work/beta", "conv-beta",
		cleanTurnEntry("conv-beta", refusedAt.Add(20*time.Minute)))
	fire(r.contentFor("alpha💬"), "output")
	p, ok = awaitQuota(t, s)
	if !ok {
		t.Fatal("a session's record showed the account serving again and the stream never retracted the block")
	}
	if p.Blocked || p.Quota != nil {
		t.Errorf("payload = %+v, want an explicit blocked: false", p)
	}
}

// #489, second report: after the block cleared, two idle sessions that had no
// turn since the wall still showed the old notice, and each read promoted the
// block again — 107 of 124 sessions blocked while others completed turns.
// A notice on an idle screen whose own record has no newer turn is history.

// #621: a session seen working is NOT proof the account served. A spinner is a
// turn that only just started — a retry a still-refusing account will fail looks
// exactly the same — so it cannot end a block. Records exist here, so the only
// thing that ends the block is an ANSWER dated after the refusal, and beta's
// record holds none: its last turn predates the refusal. The block stays while
// beta works, and still stays after beta goes idle with no new answer.
func TestAToolRunningThroughABlockDoesNotClearIt(t *testing.T) {
	s := newServedFixture(t)
	s.list(t)
	if !s.blocked(t) {
		t.Fatal("fixture never reached a blocked account; the test proves nothing")
	}

	// beta is caught mid-turn. A spinner is not an answer, so the block stays.
	s.f.setCapture("%2", fixtureWorking)
	col := s.list(t)
	if !s.blocked(t) {
		t.Fatal("a session seen working cleared the block; a spinner is not an answer")
	}
	if st := sessionOf(t, col, "beta").State.Status; st != fleet.StatusWorking {
		t.Errorf("beta reads %s; a working session keeps its own status", st)
	}
	if st := sessionOf(t, col, "alpha💬").State.Status; st != fleet.StatusQuotaBlocked {
		t.Errorf("alpha reads %s on a refusing account, want quota_blocked", st)
	}

	// beta finishes and goes idle. Its record still holds no answer after the
	// refusal (nothing was written to it), so it still proves nothing, and the
	// old notice on alpha's screen is history rather than a fresh refusal.
	s.f.setCapture("%2", idleFixtureFor("beta"))
	for i := 0; i < 3; i++ {
		col := s.list(t)
		if !s.blocked(t) {
			t.Fatalf("read %d: the block cleared with no recorded answer after the refusal", i+1)
		}
		// alpha's own record ends in the refusal: it is cut off and reads
		// quota_blocked. beta never refused: it keeps its own status.
		if st := sessionOf(t, col, "alpha💬").State.Status; st != fleet.StatusQuotaBlocked {
			t.Fatalf("read %d: alpha reads %s, want quota_blocked", i+1, st)
		}
		if st := sessionOf(t, col, "beta").State.Status; st != fleet.StatusIdle {
			t.Fatalf("read %d: beta reads %s, want idle with no refusal of its own", i+1, st)
		}
	}
}

// With no record store at all there is no refusal time to compare; the only
// dating is the screen's own. #621: the only proof the account serves is a turn
// this driver saw run AND end clean — a turn merely seen working proves nothing,
// and its own start is what has to be later than the refusal. A screen that has
// not changed since before that turn ended cannot be a refusal newer than it.
func TestAStaticNoticeOlderThanTheLastServedTurnDoesNotBlockWithoutARecordStore(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	var clock atomic.Int64
	clock.Store(sessionStart.Add(2 * time.Hour).UnixNano())
	d := New("testbox", withExec(f.exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(0, clock.Load()) }))
	list := func() fleet.Collection[fleet.Session] {
		col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		return col
	}
	tick := func() { clock.Add(int64(time.Minute)) }

	list()
	if q, _ := d.quotaBlockFor(credentialDefault); q == nil {
		t.Fatal("fixture never reached a blocked account; the test proves nothing")
	}

	// beta starts a turn after the refusal. Merely seen working, it is not yet
	// proof: the turn may be a retry the account is about to fail.
	tick()
	f.setCapture("%2", fixtureWorking)
	list()
	if q, _ := d.quotaBlockFor(credentialDefault); q == nil {
		t.Fatal("a turn merely seen running cleared the block; only a finished turn is proof")
	}

	// The turn ends clean. Now the account is proved serving, and the block
	// clears.
	tick()
	f.setCapture("%2", idleFixtureFor("beta"))
	list()
	if q, _ := d.quotaBlockFor(credentialDefault); q != nil {
		t.Fatal("a turn that began after the refusal and ended clean did not clear the block")
	}

	for i := 0; i < 3; i++ {
		tick()
		col := list()
		if q, _ := d.quotaBlockFor(credentialDefault); q != nil {
			t.Fatalf("read %d: a notice that predates the served turn re-created the account block", i+1)
		}
		// #622: clearing the account block leaves alpha's own cut-off standing.
		// alpha has no record and its own screen still shows the notice, so
		// alpha is cut off and reads quota_blocked while beta, which serves,
		// keeps its own idle status.
		if st := sessionOf(t, col, "alpha💬").State.Status; st != fleet.StatusQuotaBlocked {
			t.Fatalf("read %d: alpha reads %s; with no record its own notice keeps it cut off", i+1, st)
		}
		if st := sessionOf(t, col, "beta").State.Status; st != fleet.StatusIdle {
			t.Fatalf("read %d: beta reads %s, want idle", i+1, st)
		}
	}

	// A NEW refusal reads differently: the screen changes, so it is newer than
	// the proof, and the block comes back.
	tick()
	f.setCapture("%1", "transcript\nYou've hit your weekly limit · resets Aug 10 at 12am (Asia/Tokyo)\n"+
		quotaServedRule+"\n❯ \n"+quotaServedRule+"\n")
	list()
	if q, _ := d.quotaBlockFor(credentialDefault); q == nil {
		t.Fatal("a refusal that appeared after the account was last seen serving did not block")
	}
}

// quotaRig is a two-session driver on a movable clock with no record store by
// default: the no-record half of #621's proof. tick moves the clock a minute at
// a time so a turn can begin strictly after the refusal a block carries.
type quotaRig struct {
	f     *fakeMux
	d     *Driver
	clock *atomic.Int64
}

func newQuotaRig(t *testing.T, opts ...Option) *quotaRig {
	t.Helper()
	f := twoSessions()
	var clock atomic.Int64
	clock.Store(sessionStart.Add(2 * time.Hour).UnixNano())
	d := New("testbox", append([]Option{
		withExec(f.exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(0, clock.Load()) }),
	}, opts...)...)
	return &quotaRig{f: f, d: d, clock: &clock}
}

func (r *quotaRig) tick() { r.clock.Add(int64(time.Minute)) }

func (r *quotaRig) list(t *testing.T) fleet.Collection[fleet.Session] {
	t.Helper()
	col, err := r.d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	return col
}

func (r *quotaRig) blocked() bool {
	q, _ := r.d.quotaBlockFor(credentialDefault)
	return q != nil
}

// #621 step 6: a working session stops an UNDATED notice from creating a block —
// a turn is running and nothing has said the account is refusing — but a refusal
// a record dates is created regardless, because the record outranks the spinner.
func TestADatedRefusalBlocksWhileAnotherSessionWorks(t *testing.T) {
	s := newServedFixture(t)
	s.f.setCapture("%2", fixtureWorking)

	col := s.list(t)
	q, _ := s.d.quotaBlockFor(credentialDefault)
	if q == nil {
		t.Fatal("a refusal the record dates did not block, though another session was working")
	}
	if !q.Since.Equal(s.refusedAt) {
		t.Errorf("since = %v, want the refusal's own time %v", q.Since, s.refusedAt)
	}
	if st := sessionOf(t, col, "beta").State.Status; st != fleet.StatusWorking {
		t.Errorf("beta reads %s; a working session keeps its own status", st)
	}
}

// #621 step 1: a flagged session whose own record ends in a served answer (or a
// different failure) is showing an OLD notice. It neither promotes a block nor
// dates one. Here alpha's notice is old and its record shows a later answer,
// while beta refused AFTER that answer: the block stands, dated by beta.
func TestAnOldNoticeWithACleanTurnDoesNotClearANewerRefusal(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	// alpha's notice is old: its own record shows a served turn after the refusal.
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", sessionStart.Add(10*time.Minute), "9:50pm (Asia/Saigon)"))
	appendRecordLine(t, root, "/work/alpha", "conv-alpha",
		cleanTurnEntry("conv-alpha", sessionStart.Add(30*time.Minute)))
	// beta refused after alpha served.
	refusedAgain := sessionStart.Add(50 * time.Minute)
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		cleanTurnEntry("conv-beta", sessionStart.Add(5*time.Minute)))
	appendRecordLine(t, root, "/work/beta", "conv-beta",
		rateLimitEntry("conv-beta", refusedAgain, "9:50pm (Asia/Saigon)"))

	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))
	list := func() fleet.Collection[fleet.Session] {
		col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		return col
	}

	list()
	q, _ := d.quotaBlockFor(credentialDefault)
	if q == nil {
		t.Fatal("an old notice next to a later refusal did not block; the test proves nothing")
	}
	if !q.Since.Equal(refusedAgain) {
		t.Errorf("since = %v, want the newer refusal %v", q.Since, refusedAgain)
	}

	// It stays over further reads: alpha's record keeps ending in its answer, and
	// beta's keeps ending in the refusal.
	for i := 0; i < 3; i++ {
		col := list()
		if q, _ := d.quotaBlockFor(credentialDefault); q == nil {
			t.Fatalf("read %d: the block cleared on alpha's old notice and its answer", i+1)
		}
		if st := sessionOf(t, col, "beta").State.Status; st != fleet.StatusQuotaBlocked {
			t.Errorf("read %d: beta reads %s on a refusing account", i+1, st)
		}
	}
}

// #621 test 4: after the block is in force, a real answer dated after the
// refusal — in another session's record — ends it, `sources[].quotas` empties,
// and it stays ended with the old notice still on a screen.
func TestARealRecoveryClearsTheBlock(t *testing.T) {
	s := newServedFixture(t)
	s.list(t)
	if !s.blocked(t) {
		t.Fatal("fixture never reached a blocked account; the test proves nothing")
	}

	// A turn runs and ends with no answer recorded: the block stays.
	s.f.setCapture("%2", fixtureWorking)
	s.list(t)
	s.f.setCapture("%2", idleFixtureFor("beta"))
	s.list(t)
	if !s.blocked(t) {
		t.Fatal("the block cleared without a recorded answer after the refusal")
	}

	// beta's record gains an answer dated after the refusal. The account is
	// proved serving.
	appendRecordLine(t, s.root, "/work/beta", "conv-beta",
		cleanTurnEntry("conv-beta", s.refusedAt.Add(20*time.Minute)))
	col := s.list(t)
	if s.blocked(t) {
		t.Fatal("the block outlived a recorded answer dated after the refusal")
	}
	if q := quotaOnlyOf(col); q != nil {
		t.Errorf("the source still reports a block: %+v", q)
	}
	// beta carries no block now the account block is gone; alpha's own record
	// still ends in the refusal, so its own cut-off stands.
	if st := sessionOf(t, col, "beta").State; st.Status != fleet.StatusIdle || st.Quota != nil {
		t.Errorf("beta reads %s with quota %+v, want an idle session with no block", st.Status, st.Quota)
	}
	if st := sessionOf(t, col, "alpha💬").State; st.Status != fleet.StatusQuotaBlocked ||
		st.Quota == nil || st.Quota.CutOffAt == nil || !st.Quota.CutOffAt.Equal(s.refusedAt) || !st.Quota.Lifted {
		t.Errorf("alpha reads %s with quota %+v, want its own cut-off dated %v over a block that has lifted", st.Status, st.Quota, s.refusedAt)
	}

	// And the ACCOUNT block stays ended: alpha's old notice (its record ends in
	// the refusal that the answer outlived) is history, not a fresh refusal, so
	// the block never re-asserts itself. alpha's own cut-off is unaffected.
	for i := 0; i < 3; i++ {
		col = s.list(t)
		if s.blocked(t) {
			t.Fatalf("read %d: the account block re-asserted itself from a refusal older than the answer", i+1)
		}
		if st := sessionOf(t, col, "beta").State; st.Status != fleet.StatusIdle || st.Quota != nil {
			t.Fatalf("read %d: beta reads %s with quota %+v, want an idle session with no block", i+1, st.Status, st.Quota)
		}
	}
}

// #621 test 5: with no usable record the proof is a turn this driver saw begin
// after the refusal and then END clean. Run both without a record store and with
// a store that resolves no conversation at all.
func TestWithoutARecordAFinishedTurnClearsTheBlock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store bool
	}{
		{"no record store", false},
		{"a record store that matches no conversation", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts []Option
			if tc.store {
				opts = append(opts, WithRecordRoot(t.TempDir()))
			}
			r := newQuotaRig(t, opts...)
			r.f.captures["%1"] = refusalScreen
			r.f.captures["%2"] = idleFixtureFor("beta")

			// T0: the undated notice blocks; no session is working.
			r.list(t)
			if !r.blocked() {
				t.Fatal("fixture never reached a blocked account; the test proves nothing")
			}

			// T1: beta begins a turn after the refusal. Not proof yet.
			r.tick()
			r.f.setCapture("%2", fixtureWorking)
			r.list(t)
			if !r.blocked() {
				t.Fatal("a turn merely seen running cleared the block")
			}

			// T2: the turn ends clean. Now the account is proved serving.
			r.tick()
			r.f.setCapture("%2", idleFixtureFor("beta"))
			col := r.list(t)
			if r.blocked() {
				t.Fatal("a turn that began after the refusal and ended clean did not clear the block")
			}
			if q := quotaOnlyOf(col); q != nil {
				t.Errorf("the source still reports a block: %+v", q)
			}
			// #622: with no record, alpha's own screen still showing the notice
			// keeps alpha cut off; beta, which served, keeps its own status.
			if st := sessionOf(t, col, "alpha💬").State.Status; st != fleet.StatusQuotaBlocked {
				t.Errorf("alpha reads %s; with no record its own notice keeps it cut off", st)
			}
			if st := sessionOf(t, col, "beta").State; st.Status != fleet.StatusIdle || st.Quota != nil {
				t.Errorf("beta reads %s with quota %+v, want an idle session with no block", st.Status, st.Quota)
			}
		})
	}
}

// #621 test 6: what is NOT proof, with no record store. Each leaves the block in
// force.
func TestWithoutARecordThisIsNotProof(t *testing.T) {
	// (a) A turn already running the first time this driver looked has no known
	// start — it may have begun before the refusal — so it proves nothing. The
	// block exists because alpha's record dates the refusal; beta has no record.
	t.Run("a turn already running at first sight", func(t *testing.T) {
		f := twoSessions()
		f.captures["%1"] = refusalScreen
		f.captures["%2"] = fixtureWorking
		root := t.TempDir()
		writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
			rateLimitEntry("conv-alpha", sessionStart.Add(10*time.Minute), "9:50pm (Asia/Saigon)"))
		var clock atomic.Int64
		clock.Store(sessionStart.Add(2 * time.Hour).UnixNano())
		d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
			withClock(func() time.Time { return time.Unix(0, clock.Load()) }), WithRecordRoot(root))
		list := func() {
			if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
				t.Fatal(err)
			}
		}

		list()
		if q, _ := d.quotaBlockFor(credentialDefault); q == nil {
			t.Fatal("fixture never reached a blocked account; the test proves nothing")
		}
		// beta's turn ends. Its start was never seen, so it proves nothing.
		clock.Add(int64(time.Minute))
		f.setCapture("%2", idleFixtureFor("beta"))
		list()
		if q, _ := d.quotaBlockFor(credentialDefault); q == nil {
			t.Fatal("a turn already running at first sight was taken as proof the account serves")
		}
	})

	// (b) A turn that began BEFORE the refusal: the block is created at the
	// refusal, which is later than the turn's known start, so the turn cannot
	// prove the account serves after it.
	t.Run("a turn that began before the refusal", func(t *testing.T) {
		r := newQuotaRig(t)
		r.f.captures["%1"] = idleFixtureFor("alpha")
		r.f.captures["%2"] = idleFixtureFor("beta")

		// T0: nothing refused yet.
		r.list(t)
		if r.blocked() {
			t.Fatal("fixture blocked with no notice anywhere; the test proves nothing")
		}

		// T1: beta starts a turn.
		r.tick()
		r.f.setCapture("%2", fixtureWorking)
		r.list(t)

		// T2: the notice appears as beta's turn ends. The block is created NOW,
		// so beta's turn began before it and proves nothing.
		r.tick()
		r.f.setCapture("%1", refusalScreen)
		r.f.setCapture("%2", idleFixtureFor("beta"))
		r.list(t)
		if !r.blocked() {
			t.Fatal("a notice that appeared while a turn was ending did not block; the test proves nothing")
		}
		for i := 0; i < 3; i++ {
			r.tick()
			r.list(t)
			if !r.blocked() {
				t.Fatalf("read %d: a turn that began before the refusal cleared the block", i+1)
			}
		}
	})

	// (c) A turn still running is never proof.
	t.Run("a turn still running", func(t *testing.T) {
		r := newQuotaRig(t)
		r.f.captures["%1"] = refusalScreen
		r.f.captures["%2"] = idleFixtureFor("beta")
		r.list(t)
		if !r.blocked() {
			t.Fatal("fixture never reached a blocked account; the test proves nothing")
		}
		r.tick()
		r.f.setCapture("%2", fixtureWorking)
		r.list(t)
		for i := 0; i < 3; i++ {
			r.tick()
			r.list(t) // still working
			if !r.blocked() {
				t.Fatalf("read %d: a turn still running cleared the block", i+1)
			}
		}
	})

	// (d) A turn that ended on a notice is no clean answer.
	t.Run("a turn that ended on a notice", func(t *testing.T) {
		r := newQuotaRig(t)
		r.f.captures["%1"] = refusalScreen
		r.f.captures["%2"] = idleFixtureFor("beta")
		r.list(t)
		if !r.blocked() {
			t.Fatal("fixture never reached a blocked account; the test proves nothing")
		}
		r.tick()
		r.f.setCapture("%2", fixtureWorking)
		r.list(t)
		r.tick()
		r.f.setCapture("%2", refusalScreen)
		for i := 0; i < 3; i++ {
			r.list(t)
			if !r.blocked() {
				t.Fatalf("read %d: a turn that ended on a notice cleared the block", i+1)
			}
		}
	})
}

// #621 test 7, the trap in step 1: a notice on screen whose own record shows a
// later answer is history. A fresh driver creates no block, and that session
// stops reading quota_blocked — the clean answer is the verdict.
func TestAnOldNoticeWithACleanRecordCreatesNoBlockAfterARestart(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", sessionStart.Add(10*time.Minute), "9:50pm (Asia/Saigon)"))
	appendRecordLine(t, root, "/work/alpha", "conv-alpha",
		cleanTurnEntry("conv-alpha", sessionStart.Add(30*time.Minute)))

	// A fresh driver with no block carried in, two hours on: the record's answer
	// is the newest thing this session says.
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))
	col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if q, _ := d.quotaBlockFor(credentialDefault); q != nil {
		t.Fatalf("an old notice whose record shows a later answer created a block: %+v", q)
	}
	if st := sessionOf(t, col, "alpha💬").State.Status; st != fleet.StatusIdle {
		t.Errorf("alpha reads %s; a notice outlived by its own record's answer must read idle", st)
	}
}

// #621 step 2: the newest record-dated refusal is remembered in memory, so a
// later listing that omits the session that dated it cannot read the account as
// unblocked when an older answer is the only thing left.
func TestAFilteredListingKeepsTheNewestRefusal(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = idleFixtureFor("alpha")
	f.captures["%2"] = refusalScreen
	root := t.TempDir()
	servedAt := sessionStart.Add(30 * time.Minute)
	refusedAt := sessionStart.Add(50 * time.Minute)
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		cleanTurnEntry("conv-alpha", servedAt))
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", refusedAt, "9:50pm (Asia/Saigon)"))

	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))
	if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	q, _ := d.quotaBlockFor(credentialDefault)
	if q == nil || !q.Since.Equal(refusedAt) {
		t.Fatalf("after the full listing the block is %+v, want one dated at beta's refusal %v", q, refusedAt)
	}

	// The refused session drops out of the listing. alpha's OLDER answer must
	// not clear the block.
	col, err := d.List(context.Background(), testCaller, driver.ListFilter{CwdPrefix: "/work/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if len(col.Items()) != 1 {
		t.Fatalf("filtered listing = %d sessions, want only alpha", len(col.Items()))
	}
	q, _ = d.quotaBlockFor(credentialDefault)
	if q == nil {
		t.Fatal("a listing without the refused session cleared the block")
	}
	if !q.Since.Equal(refusedAt) {
		t.Errorf("since = %v, want the remembered refusal %v", q.Since, refusedAt)
	}
}

// #621 test 9: a record that opens but holds no answer yet is not proof the
// account serves, and it does NOT fall back to the screen. beta's record
// resolves but has no assistant entry; beta runs and finishes a turn on screen,
// yet the block another session's refusal created stays.
func TestAnUnansweredRecordIsNotProofTheAccountServes(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", sessionStart.Add(10*time.Minute), "9:50pm (Asia/Saigon)"))
	// beta's record resolves (title + a dated line) but holds no assistant entry.
	writeRecord(t, root, "/work/beta", "conv-beta", "beta", sessionStart)

	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))
	list := func() {
		if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
			t.Fatal(err)
		}
	}

	list()
	if q, _ := d.quotaBlockFor(credentialDefault); q == nil {
		t.Fatal("fixture never reached a blocked account; the test proves nothing")
	}

	// beta runs a turn and finishes cleanly on screen. If the empty record fell
	// back to the screen, this would clear the block.
	f.setCapture("%2", fixtureWorking)
	list()
	f.setCapture("%2", idleFixtureFor("beta"))
	list()

	if q, _ := d.quotaBlockFor(credentialDefault); q == nil {
		t.Fatal("an unanswered record was taken as proof the account serves")
	}
}

// #621 step 8 / test 10: a refusal keeps its own recorded time, so an answer on
// the credential dated after it outranks it for the ACCOUNT. A notice repainted
// by a session resumed later creates no account block, and the source stays
// empty. #622: alpha's own record still ends in the refusal, so alpha stays cut
// off and reads quota_blocked with its own cut-off even though the account is
// serving.
func TestARepaintedNoticeAfterTheAccountServesCreatesNoBlock(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", sessionStart.Add(10*time.Minute), "9:50pm (Asia/Saigon)"))
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		cleanTurnEntry("conv-beta", sessionStart.Add(time.Hour)))

	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))
	list := func() fleet.Collection[fleet.Session] {
		col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		return col
	}

	for i := 0; i < 4; i++ {
		col := list()
		if q, _ := d.quotaBlockFor(credentialDefault); q != nil {
			t.Fatalf("read %d: a repainted notice on a credential that has served created a block: %+v", i+1, q)
		}
		if q := quotaOnlyOf(col); q != nil {
			t.Fatalf("read %d: the source reports a block: %+v", i+1, q)
		}
		// The account served, but alpha's own record still ends in the refusal:
		// alpha is cut off, carrying its own cut-off over a lifted block.
		if st := sessionOf(t, col, "alpha💬").State; st.Status != fleet.StatusQuotaBlocked ||
			st.Quota == nil || st.Quota.CutOffAt == nil || !st.Quota.Lifted {
			t.Errorf("read %d: alpha reads %s with quota %+v, want its own cut-off over a lifted account block", i+1, st.Status, st.Quota)
		}
	}
}

// A rework finding (#621 ship grade): a NEW undated refusal must not inherit the
// time of an OLDER record-dated one. beta's record shows a refusal at +0:10 and
// then an answer at +1:00, so the block clears. At +2:00 alpha, which has no
// record, paints a fresh limit notice. That block is alpha's own sighting (+2:00,
// undated), not beta's outlived +0:10 refusal: the branch used to date it at
// +0:10 and a later read then ended it against beta's +1:00 answer.
func TestANewUndatedRefusalKeepsItsOwnTime(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = idleFixtureFor("alpha")
	f.captures["%2"] = refusalScreen
	root := t.TempDir()
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", sessionStart.Add(10*time.Minute), "9:50pm (Asia/Saigon)"))
	var clock atomic.Int64
	clock.Store(int64(20 * time.Minute))
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(time.Duration(clock.Load())) }), WithRecordRoot(root))
	list := func(step string) {
		if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
			t.Fatal(err)
		}
		q, obs := d.quotaBlockFor(credentialDefault)
		if q == nil {
			t.Logf("%s: no block", step)
		} else {
			t.Logf("%s: block since +%v observed=%v", step, q.Since.Sub(sessionStart), obs)
		}
	}
	list("beta refused")
	clock.Store(int64(70 * time.Minute))
	appendRecordLine(t, root, "/work/beta", "conv-beta", cleanTurnEntry("conv-beta", sessionStart.Add(time.Hour)))
	f.setCapture("%2", idleFixtureFor("beta"))
	list("beta answered at +1h")
	if q, _ := d.quotaBlockFor(credentialDefault); q != nil {
		t.Fatal("setup: not cleared")
	}
	clock.Store(int64(120 * time.Minute))
	f.setCapture("%1", refusalScreen)
	list("alpha new undated notice at +2h")
	q, _ := d.quotaBlockFor(credentialDefault)
	if q == nil {
		t.Fatal("setup: no block")
	}
	if q.Since.Before(sessionStart.Add(time.Hour)) {
		t.Errorf("new block dated at the OLD refusal +%v", q.Since.Sub(sessionStart))
	}
	clock.Store(int64(121 * time.Minute))
	f.setCapture("%1", idleFixtureFor("alpha"))
	list("notice left the screen, no new answer")
	if q, _ := d.quotaBlockFor(credentialDefault); q == nil {
		t.Error("block cleared by an answer OLDER than the newest refusal")
	}
}

// A rework finding (#621 ship grade): a notice on a session whose record opens
// but holds no answer yet must still block the account. alpha's record resolves
// (title + dated user line) but has no assistant entry, so it says nothing about
// either fact; its own screen showing the notice is direct evidence it was cut
// off, and the block must be created. beta, with no record, keeps its own status.
func TestANoticeOverAnUnansweredRecordBlocks(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart)
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))
	col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range col.Items() {
		t.Logf("%s %s quota=%+v", s.ID, s.State.Status, s.State.Quota)
	}
	if q, _ := d.quotaBlockFor(credentialDefault); q == nil {
		t.Error("a notice whose record holds no answer created no block")
	}
}

// undatedAfterAnswer is the shared opening of the tests below: beta is refused
// at +10m (recorded) with its notice on screen, gamma answers at +60m so the
// block ends, and alpha — which has no record — shows a new notice at +2h. The
// block that results is undated: nothing but alpha's screen says when.
type undatedAfterAnswer struct {
	f    *fakeMux
	root string
}

func newUndatedAfterAnswer(t *testing.T) *undatedAfterAnswer {
	t.Helper()
	f := twoSessions()
	f.sessions = append(f.sessions, fakeSession{name: "gamma", paneID: "%3", cwd: "/work/gamma", pid: 300, created: 1785600002, title: "2_1_220"})
	f.captures["%1"] = idleFixtureFor("alpha")
	f.captures["%2"] = refusalScreen
	f.captures["%3"] = idleFixtureFor("gamma")
	root := t.TempDir()
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", sessionStart.Add(10*time.Minute), "9:50pm (Asia/Saigon)"))
	writeConversationWithAPIError(t, root, "/work/gamma", "conv-gamma", "gamma", sessionStart,
		cleanTurnEntry("conv-gamma", sessionStart.Add(5*time.Minute)))
	return &undatedAfterAnswer{f: f, root: root}
}

// driverAt builds a driver over the fixture whose clock reads clock.
func (u *undatedAfterAnswer) driverAt(clock *atomic.Int64, opts ...Option) *Driver {
	all := append([]Option{withExec(u.f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(time.Duration(clock.Load())) }),
		WithRecordRoot(u.root)}, opts...)
	return New("testbox", all...)
}

func listAt(t *testing.T, d *Driver, clock *atomic.Int64, at time.Duration) {
	t.Helper()
	clock.Store(int64(at))
	if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
}

// answerThenNewNotice runs the opening on d and checks each step held.
func (u *undatedAfterAnswer) answerThenNewNotice(t *testing.T, d *Driver, clock *atomic.Int64) {
	t.Helper()
	listAt(t, d, clock, 20*time.Minute)
	appendRecordLine(t, u.root, "/work/gamma", "conv-gamma", cleanTurnEntry("conv-gamma", sessionStart.Add(time.Hour)))
	listAt(t, d, clock, 70*time.Minute)
	if q, _ := d.quotaBlockFor(credentialDefault); q != nil {
		t.Fatalf("setup: gamma's answer did not end the block: %+v", q)
	}
}

// wantUndatedBlockSince fails when the block alpha's notice raised at +2h is
// gone or has been moved back to a refusal an answer already outranked.
func wantUndatedBlockSince(t *testing.T, d *Driver, at time.Time) {
	t.Helper()
	q, _ := d.quotaBlockFor(credentialDefault)
	if q == nil {
		t.Fatal("block cleared by an answer OLDER than the newest refusal")
	}
	if !q.Since.Equal(at) {
		t.Errorf("since = %v, want %v: the block moved back to an old refusal", q.Since, at)
	}
}

// An old notice that stays on another session's screen must not pull a new,
// undated block back to the old refusal: the answer between them would then end
// a block nothing has answered (#621).
func TestUndatedBlockNotPulledBackByAnotherSessionsOldNotice(t *testing.T) {
	u := newUndatedAfterAnswer(t)
	var clock atomic.Int64
	d := u.driverAt(&clock)
	u.answerThenNewNotice(t, d, &clock)

	u.f.setCapture("%1", refusalScreen)
	listAt(t, d, &clock, 120*time.Minute)
	listAt(t, d, &clock, 121*time.Minute)
	u.f.setCapture("%1", idleFixtureFor("alpha"))
	listAt(t, d, &clock, 122*time.Minute)

	wantUndatedBlockSince(t, d, sessionStart.Add(2*time.Hour))
}

// The same after a restart, which forgets every answer this driver had seen:
// only beta's remembered cut-off says its refusal is an old one.
func TestARestartDoesNotPullAnUndatedBlockBackToARememberedCutOff(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u := newUndatedAfterAnswer(t)
	var clock atomic.Int64
	d1 := u.driverAt(&clock, WithState(store))
	u.answerThenNewNotice(t, d1, &clock)
	u.f.setCapture("%1", refusalScreen)
	listAt(t, d1, &clock, 120*time.Minute)
	u.f.setCapture("%1", idleFixtureFor("alpha"))

	d2 := u.driverAt(&clock, WithState(store))
	listAt(t, d2, &clock, 125*time.Minute)

	wantUndatedBlockSince(t, d2, sessionStart.Add(2*time.Hour))
}

// A session resumed after the answer repaints its old notice and holds no
// cut-off yet. The answer this driver already saw outranks that refusal, so it
// is not the one behind the new block either.
func TestAResumedSessionsOldNoticeDoesNotPullAnUndatedBlockBack(t *testing.T) {
	u := newUndatedAfterAnswer(t)
	var clock atomic.Int64
	d := u.driverAt(&clock)
	u.answerThenNewNotice(t, d, &clock)

	beta := u.f.sessions[1]
	u.f.sessions = []fakeSession{u.f.sessions[0], u.f.sessions[2]}
	u.f.setCapture("%1", refusalScreen)
	listAt(t, d, &clock, 120*time.Minute)
	if c := d.cutOffFor("beta"); c != nil {
		t.Fatalf("setup: beta's cut-off survived its session: %+v", c)
	}

	beta.created++
	u.f.sessions = append(u.f.sessions, beta)
	u.f.setCapture("%1", idleFixtureFor("alpha"))
	listAt(t, d, &clock, 121*time.Minute)

	wantUndatedBlockSince(t, d, sessionStart.Add(2*time.Hour))
	if c := d.cutOffFor("beta"); c == nil || !c.observed {
		t.Fatalf("setup: the resumed beta did not read its own record: %+v", c)
	}
}

// The restart path (#715). beta is refused and gamma answers, alpha's notice
// raises an undated block, and the service restarts, forgetting every answer it
// had seen. alpha's notice leaves the screen and beta, resumed as a new process
// with no cut-off, repaints its old notice. Only alpha's own record may move
// alpha's block, so the block stays until an answer dated after it.
func TestARestartDoesNotPullAnUndatedBlockBackForAResumedSession(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u := newUndatedAfterAnswer(t)
	var clock atomic.Int64
	d1 := u.driverAt(&clock, WithState(store))
	u.answerThenNewNotice(t, d1, &clock)

	beta := u.f.sessions[1]
	u.f.sessions = []fakeSession{u.f.sessions[0], u.f.sessions[2]}
	u.f.setCapture("%1", refusalScreen)
	listAt(t, d1, &clock, 120*time.Minute)
	wantUndatedBlockSince(t, d1, sessionStart.Add(2*time.Hour))

	d2 := u.driverAt(&clock, WithState(store))
	u.f.setCapture("%1", idleFixtureFor("alpha"))
	beta.created++
	u.f.sessions = append(u.f.sessions, beta)
	listAt(t, d2, &clock, 125*time.Minute)
	listAt(t, d2, &clock, 126*time.Minute)
	wantUndatedBlockSince(t, d2, sessionStart.Add(2*time.Hour))

	appendRecordLine(t, u.root, "/work/gamma", "conv-gamma",
		cleanTurnEntry("conv-gamma", sessionStart.Add(127*time.Minute)))
	listAt(t, d2, &clock, 130*time.Minute)
	if q, _ := d2.quotaBlockFor(credentialDefault); q != nil {
		t.Errorf("an answer dated after the block did not end it: %+v", q)
	}
}

// raisedByAlpha is the opening of the tests below: alpha's notice, which no
// record dates, raises an undated block at +2h with state saved in store.
func raisedByAlpha(t *testing.T, clock *atomic.Int64) (*undatedAfterAnswer, *state.Store, *Driver) {
	t.Helper()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u := newUndatedAfterAnswer(t)
	d := u.driverAt(clock, WithState(store))
	u.answerThenNewNotice(t, d, clock)
	u.f.setCapture("%1", refusalScreen)
	listAt(t, d, clock, 120*time.Minute)
	wantUndatedBlockSince(t, d, sessionStart.Add(2*time.Hour))
	return u, store, d
}

// alphasRecord gives alpha, under the name title, a record that dates its
// refusal one minute before its notice was first seen.
func (u *undatedAfterAnswer) alphasRecord(t *testing.T, title string) time.Time {
	t.Helper()
	at := sessionStart.Add(119 * time.Minute)
	writeConversationWithAPIError(t, u.root, "/work/alpha", "conv-alpha", title, sessionStart,
		rateLimitEntry("conv-alpha", at, "9:50pm (Asia/Saigon)"))
	return at
}

func wantDatedBlockSince(t *testing.T, d *Driver, at time.Time) {
	t.Helper()
	q, observed := d.quotaBlockFor(credentialDefault)
	if q == nil || !observed || !q.Since.Equal(at) {
		t.Errorf("block = %+v observed=%v, want one the record dates at %v", q, observed, at)
	}
}

// The session whose notice raised the block is saved with it, so its own record
// still dates the block after a restart.
func TestTheRaisingSessionsRecordStillDatesItsBlockAfterARestart(t *testing.T) {
	var clock atomic.Int64
	u, store, _ := raisedByAlpha(t, &clock)
	d2 := u.driverAt(&clock, WithState(store))
	at := u.alphasRecord(t, "alpha💬")
	listAt(t, d2, &clock, 125*time.Minute)
	wantDatedBlockSince(t, d2, at)
}

// A rename is the same process: the block's raiser follows it, as the cut-offs
// do, and the new name is what is saved.
func TestTheRaisingSessionFollowsARename(t *testing.T) {
	var clock atomic.Int64
	u, store, d := raisedByAlpha(t, &clock)
	d.rekeySessionState("alpha💬", "omega")
	u.f.sessions[0].name = "omega"
	d2 := u.driverAt(&clock, WithState(store))
	at := u.alphasRecord(t, "omega")
	listAt(t, d2, &clock, 125*time.Minute)
	wantDatedBlockSince(t, d2, at)
}

// A later session that reuses the raiser's name is a different process: its
// record may not move the block.
func TestALaterSessionReusingTheNameDoesNotPullTheBlockBack(t *testing.T) {
	var clock atomic.Int64
	u, store, _ := raisedByAlpha(t, &clock)
	d2 := u.driverAt(&clock, WithState(store))
	u.f.sessions[0].created++
	writeConversationWithAPIError(t, u.root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", sessionStart.Add(10*time.Minute), "9:50pm (Asia/Saigon)"))
	listAt(t, d2, &clock, 125*time.Minute)
	listAt(t, d2, &clock, 126*time.Minute)
	if c := d2.cutOffFor("alpha💬"); c == nil || !c.observed {
		t.Fatalf("setup: the new process's record was not read: %+v", c)
	}
	wantUndatedBlockSince(t, d2, sessionStart.Add(2*time.Hour))
}

// A resumed session whose record is not readable yet counts as a newer undated
// notice and moves the block forward. The block then rests on two sessions'
// notices, so neither record may move it back once it is read.
func TestASecondSessionsUndatedNoticeDoesNotTakeOverTheBlock(t *testing.T) {
	var clock atomic.Int64
	u, store, _ := raisedByAlpha(t, &clock)
	d2 := u.driverAt(&clock, WithState(store))
	u.f.setCapture("%1", idleFixtureFor("alpha"))
	u.f.sessions[1].created++
	record := filepath.Join(u.root, recordDirFor("/work/beta"), "conv-beta.jsonl")
	if err := os.Rename(record, record+".away"); err != nil {
		t.Fatal(err)
	}
	listAt(t, d2, &clock, 125*time.Minute)
	wantUndatedBlockSince(t, d2, sessionStart.Add(125*time.Minute))

	if err := os.Rename(record+".away", record); err != nil {
		t.Fatal(err)
	}
	listAt(t, d2, &clock, 126*time.Minute)
	listAt(t, d2, &clock, 127*time.Minute)
	wantUndatedBlockSince(t, d2, sessionStart.Add(125*time.Minute))
}

// Two notices first seen on the same read gave the block its time together, so
// one of them alone may not move it, even after the other has left the screen.
func TestABlockTwoNoticesRaisedTogetherIsNotMovedByOneRecord(t *testing.T) {
	u := newUndatedAfterAnswer(t)
	u.f.sessions = append(u.f.sessions, fakeSession{name: "delta", paneID: "%4", cwd: "/work/delta", pid: 400, created: 1785600003, title: "2_1_220"})
	u.f.captures["%4"] = idleFixtureFor("delta")
	var clock atomic.Int64
	d := u.driverAt(&clock)
	u.answerThenNewNotice(t, d, &clock)
	u.f.setCapture("%1", refusalScreen)
	u.f.setCapture("%4", refusalScreen)
	listAt(t, d, &clock, 120*time.Minute)
	u.alphasRecord(t, "alpha💬")
	u.f.setCapture("%4", idleFixtureFor("delta"))
	listAt(t, d, &clock, 121*time.Minute)
	if c := d.cutOffFor("alpha💬"); c == nil || !c.observed {
		t.Fatalf("setup: alpha's record was not read: %+v", c)
	}
	wantUndatedBlockSince(t, d, sessionStart.Add(2*time.Hour))
}

// An undated block saved by an older build names no session, so no record may
// move it back: an answer dated after it is what ends it.
func TestAnUndatedBlockSavedWithoutASessionIsNotMovedBack(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	since := sessionStart.Add(2 * time.Hour)
	if err := store.Save("quota", map[string]any{"credentials": map[string]any{
		credentialDefault: map[string]any{"since": since},
	}}); err != nil {
		t.Fatal(err)
	}
	u := newUndatedAfterAnswer(t)
	u.f.setCapture("%1", refusalScreen)
	u.alphasRecord(t, "alpha💬")
	var clock atomic.Int64
	d := u.driverAt(&clock, WithState(store))
	listAt(t, d, &clock, 125*time.Minute)
	wantUndatedBlockSince(t, d, since)
}

// A record may move an undated time back, but never past a newer refusal this
// driver still remembers from a session the listing no longer holds.
func TestABackdatedBlockIsNeverOlderThanARememberedRefusal(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart)
	newer := sessionStart.Add(2*time.Hour - 30*time.Second)
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", newer, "9:50pm (Asia/Saigon)"))
	var clock atomic.Int64
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(time.Duration(clock.Load())) }), WithRecordRoot(root))
	listAt(t, d, &clock, 2*time.Hour)

	f.sessions = f.sessions[:1]
	appendRecordLine(t, root, "/work/alpha", "conv-alpha",
		rateLimitEntry("conv-alpha", sessionStart.Add(2*time.Hour-time.Minute), "9:50pm (Asia/Saigon)"))
	listAt(t, d, &clock, 121*time.Minute)

	q, observed := d.quotaBlockFor(credentialDefault)
	if q == nil || !q.Since.Equal(newer) || !observed {
		t.Errorf("block %+v observed=%v, want since the newer refusal %v", q, observed, newer)
	}
}

// A record-dated block carries the reset words of the refusal that dates it,
// not those of whichever old notice was listed last.
func TestRecordDatedBlockUsesTheRecordsResetWords(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = refusalScreen
	root := t.TempDir()
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", sessionStart.Add(90*time.Minute), "Friday 9am"))
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", sessionStart.Add(10*time.Minute), "9:50pm (Asia/Saigon)"))
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))
	if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	q, observed := d.quotaBlockFor(credentialDefault)
	if q == nil || q.ResetHint != "friday 9am" {
		t.Errorf("block %+v observed=%v, want the record's own reset words \"friday 9am\"", q, observed)
	}
}

// The reset words are remembered with the refusal they belong to: an undated
// block that is later corrected to a refusal from a session no longer listed
// keeps that refusal's words.
func TestARememberedRefusalKeepsItsResetWords(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart)
	newer := sessionStart.Add(2*time.Hour - 30*time.Second)
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", newer, "Friday 9am"))
	var clock atomic.Int64
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(time.Duration(clock.Load())) }), WithRecordRoot(root))
	listAt(t, d, &clock, 2*time.Hour)

	f.sessions = f.sessions[:1]
	appendRecordLine(t, root, "/work/alpha", "conv-alpha",
		rateLimitEntry("conv-alpha", sessionStart.Add(2*time.Hour-time.Minute), "9:50pm (Asia/Saigon)"))
	listAt(t, d, &clock, 121*time.Minute)

	q, _ := d.quotaBlockFor(credentialDefault)
	if q == nil || q.ResetHint != "friday 9am" {
		t.Errorf("block %+v, want the newer refusal's reset words \"friday 9am\"", q)
	}
}
