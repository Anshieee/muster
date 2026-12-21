package tmux

import (
	"context"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// #622: a block is a CREDENTIAL's; a refusal is a SESSION's. This file is the
// oracle for the difference. A session reads quota_blocked only while it holds
// a live cut-off of its own — a refusal its own record dates, or (with no
// usable record) a notice on its own screen. Every other session on a blocked
// credential keeps the status its own screen shows and carries the block as an
// annotation. A cut-off ends on its own later served answer, or on a send that
// starts after it, and on nothing else.

// refusedAtOf is the record refusal timestamp every fixture here uses.
func refusedAtOf() time.Time { return sessionStart.Add(10 * time.Minute) }

// TestOnlyTheCutOffSessionsReadQuotaBlocked is oracle 1: ten sessions share one
// credential, two of them were refused (their records end in the refusal), and
// the account is blocked. Only the two read quota_blocked with a cut-off; every
// session carries state.quota; and one of the others is working and stays so.
func TestOnlyTheCutOffSessionsReadQuotaBlocked(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	// The two the runtime refused: the notice is on their own screens.
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = refusalScreen
	// Eight more sessions on the same ambient credential; one of them is busy.
	const workingName = "s5"
	for i := 3; i <= 10; i++ {
		id := "%" + intToStr(i)
		name := "s" + intToStr(i)
		capture := idleFixtureFor(name)
		if name == workingName {
			capture = fixtureWorking
		}
		f.addSession(fakeSession{name: name, paneID: id, cwd: "/work/" + name,
			pid: 100 + i, created: 1785600000 + int64(i), title: "2_1_220"}, capture)
	}

	root := t.TempDir()
	refusedAt := refusedAtOf()
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", refusedAt, "9:50pm (Asia/Saigon)"))
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", refusedAt, "9:50pm (Asia/Saigon)"))

	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))

	col, err := d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(col.Items()) != 10 {
		t.Fatalf("listed %d sessions, want 10", len(col.Items()))
	}
	for _, s := range col.Items() {
		if s.State.Quota == nil {
			t.Errorf("%s: no state.quota although the credential is refusing work", s.ID)
			continue
		}
		refused := s.ID == "alpha💬" || s.ID == "beta"
		if refused {
			if s.State.Status != fleet.StatusQuotaBlocked || s.State.Quota.CutOffAt == nil {
				t.Errorf("%s reads %s with quota %+v, want quota_blocked with its own cut-off",
					s.ID, s.State.Status, s.State.Quota)
			}
			if s.State.Quota.CutOffAt != nil && !s.State.Quota.CutOffAt.Equal(refusedAt) {
				t.Errorf("%s cutOffAt = %v, want the record's own refusal %v", s.ID, s.State.Quota.CutOffAt, refusedAt)
			}
			continue
		}
		if s.State.Status == fleet.StatusQuotaBlocked {
			t.Errorf("%s reads quota_blocked; nothing refused it", s.ID)
		}
		if s.State.Quota.CutOffAt != nil {
			t.Errorf("%s carries cutOffAt %v; nothing refused it", s.ID, s.State.Quota.CutOffAt)
		}
	}
	if st := sessionOf(t, col, workingName).State; st.Status != fleet.StatusWorking {
		t.Errorf("%s reads %s, want working — a session doing its work is not refused", workingName, st.Status)
	}
}

// TestACutOutlivesTheAccountBlock is oracle 2: after another session serves the
// account again the credential's block ends, but the refused session's own
// cut-off stands — its record still dates the refusal — and reads as lifted.
// The notice scrolling away changes nothing.
func TestACutOutlivesTheAccountBlock(t *testing.T) {
	s := newServedFixture(t)
	col := s.list(t)
	if !s.blocked(t) {
		t.Fatal("fixture never reached a blocked account; the test proves nothing")
	}
	if st := sessionOf(t, col, "alpha💬").State; st.Status != fleet.StatusQuotaBlocked ||
		st.Quota == nil || st.Quota.CutOffAt == nil || st.Quota.Lifted {
		t.Fatalf("alpha reads %s with quota %+v, want its own live cut-off", st.Status, st.Quota)
	}

	// beta (same credential, no refusal of its own) carries the block, no cut-off.
	if st := sessionOf(t, col, "beta").State; st.Quota == nil || st.Quota.CutOffAt != nil {
		t.Fatalf("beta quota = %+v, want the account block with no cut-off of its own", st.Quota)
	}

	// beta serves a turn after the refusal: the account block ends.
	appendRecordLine(t, s.root, "/work/beta", "conv-beta",
		cleanTurnEntry("conv-beta", s.refusedAt.Add(20*time.Minute)))
	col = s.list(t)
	if s.blocked(t) {
		t.Fatal("the account block outlived a turn another session completed after it began")
	}
	if q := quotaOnlyOf(col); q != nil {
		t.Errorf("the source still reports a block: %+v", q)
	}
	// alpha is untouched: still quota_blocked, now with the block lifted.
	if st := sessionOf(t, col, "alpha💬").State; st.Status != fleet.StatusQuotaBlocked ||
		st.Quota == nil || st.Quota.CutOffAt == nil || !st.Quota.CutOffAt.Equal(s.refusedAt) || !st.Quota.Lifted {
		t.Errorf("alpha reads %s with quota %+v, want its own cut-off %v with lifted=true", st.Status, st.Quota, s.refusedAt)
	}
	// beta carries no stale block now the account's is gone.
	if st := sessionOf(t, col, "beta").State; st.Quota != nil {
		t.Errorf("beta carries a stale block: %+v", st.Quota)
	}

	// The notice scrolling away never ends a record-dated cut-off.
	s.f.setCapture("%1", idleFixtureFor("alpha"))
	col = s.list(t)
	if st := sessionOf(t, col, "alpha💬").State; st.Status != fleet.StatusQuotaBlocked ||
		st.Quota == nil || st.Quota.CutOffAt == nil {
		t.Errorf("alpha reads %s with quota %+v after its notice scrolled away; its record still dates the refusal",
			st.Status, st.Quota)
	}
}

// TestACutOffSurvivesARestart: only a record-dated cut-off is durable. A
// restarted driver that never re-reads the record still holds the session cut
// off, because the entry is persisted.
func TestACutOffSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	refusedAt := refusedAtOf()
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", refusedAt, "9:50pm (Asia/Saigon)"))

	d1 := New("testbox", withExec(f.exec), WithState(store), WithRecordRoot(root),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }))
	if _, err := d1.List(ctx, testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	if c := d1.cutOffFor("alpha💬"); !c.live() {
		t.Fatal("setup: alpha is not cut off before the restart")
	}

	// A NEW driver instance: same store, NO record root. It cannot re-read the
	// record, so only the persisted cut-off can hold alpha.
	d2 := New("testbox", withExec(f.exec), WithState(store),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(20 * time.Hour) }))
	col, err := d2.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	st := sessionOf(t, col, "alpha💬").State
	if st.Status != fleet.StatusQuotaBlocked || st.Quota == nil || st.Quota.CutOffAt == nil ||
		!st.Quota.CutOffAt.Equal(refusedAt) {
		t.Errorf("alpha reads %s with quota %+v after the restart, want its own cut-off %v to survive",
			st.Status, st.Quota, refusedAt)
	}
}

// TestACutOffEndsOnItsOwnLaterAnswer is oracle 3's own-record half: a served
// answer the account wrote after the refusal ends this session's cut-off.
func TestACutOffEndsOnItsOwnLaterAnswer(t *testing.T) {
	s := newServedFixture(t)
	if _, live := s.list(t), s.liveCutOff("alpha💬"); !live {
		t.Fatal("setup: alpha is not cut off before its answer")
	}
	appendRecordLine(t, s.root, "/work/alpha", "conv-alpha",
		cleanTurnEntry("conv-alpha", s.refusedAt.Add(30*time.Minute)))

	col := s.list(t)
	if st := sessionOf(t, col, "alpha💬").State; st.Status == fleet.StatusQuotaBlocked {
		t.Errorf("alpha reads quota_blocked after its own record shows it served: %+v", st.Quota)
	}
	if s.liveCutOff("alpha💬") {
		t.Error("alpha's cut-off outlived a served answer its own record dates after the refusal")
	}
}

// liveCutOff reports whether the driver still holds a record of id as stopped.
func (s *servedFixture) liveCutOff(id string) bool { return s.d.cutOffFor(id).live() }

// TestACutOffEndsWhenATurnIsSentToIt is oracle 3's send half, on the terminal
// path: a send the caller submitted with ordinary text ends the entry, whether
// the runtime confirmed it or merely queued it. An unknown outcome, an
// unsubmitted paste, and a session command all leave it standing; a refusal of
// the new turn dates a fresh cut-off.
func TestACutOffEndsWhenATurnIsSentToIt(t *testing.T) {
	ctx := context.Background()
	send := func(t *testing.T, s *servedFixture, text string, opts driver.SendOptions) fleet.DeliveryReceipt {
		t.Helper()
		got, err := s.d.Send(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, text, opts)
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
		return got
	}

	t.Run("a submitted ordinary message ends it", func(t *testing.T) {
		s := newServedFixture(t)
		if _, live := s.list(t), s.liveCutOff("alpha💬"); !live {
			t.Fatal("setup: alpha is not cut off")
		}
		got := send(t, s, "continue where you stopped", driver.SendOptions{Submit: true})
		if got.Outcome != fleet.OutcomeQueued && got.Outcome != fleet.OutcomeSubmitted {
			t.Fatalf("send = %s (%s), want a confirmed send", got.Outcome, got.Reason)
		}
		if s.liveCutOff("alpha💬") {
			t.Error("the cut-off stood after a submitted message the runtime accepted")
		}
		if _, err := s.d.State(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an unknown outcome leaves it standing", func(t *testing.T) {
		s := newServedFixture(t)
		s.f.noEcho = true // the pane never renders the paste, so confirmation times out
		s.list(t)
		got := send(t, s, "continue where you stopped", driver.SendOptions{Submit: true})
		if got.Outcome != fleet.OutcomeUnknown {
			t.Fatalf("send = %s (%s), want unknown", got.Outcome, got.Reason)
		}
		if !s.liveCutOff("alpha💬") {
			t.Error("an unconfirmed send ended the cut-off; only an accepted one may")
		}
	})

	t.Run("an unsubmitted paste leaves it standing", func(t *testing.T) {
		s := newServedFixture(t)
		s.list(t)
		send(t, s, "a draft nobody submitted", driver.SendOptions{Submit: false})
		if !s.liveCutOff("alpha💬") {
			t.Error("a paste that was never submitted ended the cut-off")
		}
	})

	t.Run("a session command leaves it standing", func(t *testing.T) {
		s := newServedFixture(t)
		s.list(t)
		// /rename is a session command: it manages the session and asks the
		// runtime for no turn, so it cannot be an attempt at the account.
		send(t, s, "/rename beta", driver.SendOptions{Submit: true})
		if !s.liveCutOff("alpha💬") {
			t.Error("a session command ended the cut-off")
		}
	})

	t.Run("a refusal of the new turn dates a fresh cut-off", func(t *testing.T) {
		s := newServedFixture(t)
		s.list(t)
		send(t, s, "continue where you stopped", driver.SendOptions{Submit: true})
		if s.liveCutOff("alpha💬") {
			t.Fatal("setup: the send did not end the old cut-off")
		}
		// A refusal dated AFTER the send started (the send used the driver's
		// clock, two hours after sessionStart) is a genuine new refusal.
		newRefusal := sessionStart.Add(3 * time.Hour)
		appendRecordLine(t, s.root, "/work/alpha", "conv-alpha",
			rateLimitEntry("conv-alpha", newRefusal, "9:50pm (Asia/Saigon)"))
		col := s.list(t)
		st := sessionOf(t, col, "alpha💬").State
		if st.Status != fleet.StatusQuotaBlocked || st.Quota == nil || st.Quota.CutOffAt == nil ||
			!st.Quota.CutOffAt.Equal(newRefusal) {
			t.Errorf("alpha reads %s with quota %+v, want a fresh cut-off at %v", st.Status, st.Quota, newRefusal)
		}
	})

	t.Run("the module lane ends it too", func(t *testing.T) {
		// The same send through a delivery module: the default scripted
		// behaviour confirms, so the module lane maps it to queued, and the
		// cut-off ends exactly as it does on the terminal path.
		r := newModRig(t, rigOptions{})
		sess := r.create("lane1", nil)
		r.waitLive(sess.ID)
		r.mux.setCapture("%5001", refusalScreen)
		ref := fleet.SessionRef{Machine: "testbox", ID: sess.ID}
		if _, err := r.d.List(ctx, testCaller, driver.ListFilter{}); err != nil {
			t.Fatal(err)
		}
		if st, err := r.d.State(ctx, testCaller, ref); err != nil || st.Status != fleet.StatusQuotaBlocked {
			t.Fatalf("setup: state = %+v, err = %v; the pane must read quota_blocked", st, err)
		}
		got := r.send(sess.ID, "continue where you stopped", driver.SendOptions{})
		if got.Outcome != fleet.OutcomeQueued {
			t.Fatalf("module-lane send = %s (%s), want queued", got.Outcome, got.Reason)
		}
		st, err := r.d.State(ctx, testCaller, ref)
		if err != nil {
			t.Fatal(err)
		}
		if st.Status == fleet.StatusQuotaBlocked {
			t.Errorf("the session still reads quota_blocked after a confirmed module-lane send: %+v", st.Quota)
		}
	})
}

// TestSendEndsCutOffOnlyForASubmittedOrdinaryMessage pins the predicate itself
// (#622 review round 1, finding 1), so neither lane's outcome can quietly widen
// it. The test is the union of the two ways text is not an ordinary message: a
// session command (/rename, /rc, /remote-control — NOT refused as runtime
// syntax, yet no turn) and runtime syntax (any other slash command, or a !
// shell line).
func TestSendEndsCutOffOnlyForASubmittedOrdinaryMessage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		text    string
		submit  bool
		outcome fleet.Outcome
		ends    bool
	}{
		{"a queued ordinary message", "hello", true, fleet.OutcomeQueued, true},
		{"a submitted ordinary message", "hello", true, fleet.OutcomeSubmitted, true},
		{"an unknown outcome", "hello", true, fleet.OutcomeUnknown, false},
		{"a refused send", "hello", true, fleet.OutcomeRefused, false},
		{"a paste that was never submitted", "hello", false, fleet.OutcomeQueued, false},
		{"a session command the guard does not refuse", "/rename beta", true, fleet.OutcomeQueued, false},
		{"remote control relayed", "/remote-control", true, fleet.OutcomeQueued, false},
		{"the short remote control form", "/rc", true, fleet.OutcomeQueued, false},
		{"runtime syntax", "/model sonnet", true, fleet.OutcomeQueued, false},
		{"a shell line", "!ls", true, fleet.OutcomeQueued, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sendEndsCutOff(tc.text, tc.submit, tc.outcome); got != tc.ends {
				t.Errorf("sendEndsCutOff(%q, submit=%v, %s) = %v, want %v",
					tc.text, tc.submit, tc.outcome, got, tc.ends)
			}
		})
	}
}

// TestADraftOverANoticePromotesTheBlock is oracle 5: the only pane showing the
// notice also holds a human's draft. The draft wins the STATUS (waiting_input),
// the notice still rides on Quota, and the session is still cut off. The
// credential serving again later changes neither.
func TestADraftOverANoticePromotesTheBlock(t *testing.T) {
	ctx := context.Background()
	const draftOverNotice = "transcript\nYou've hit your weekly limit · resets Thu 9:00\n" +
		quotaServedRule + "\n❯ a draft I typed\n" + quotaServedRule + "\n"

	f := twoSessions()
	f.captures["%1"] = draftOverNotice
	f.captures["%2"] = idleFixtureFor("beta")
	// The refusal that blocks the account is beta's, on record. alpha has no
	// record at all — the notice on its own screen, under a draft, is its only
	// evidence, so the draft's status must win and the notice must still cut it
	// off.
	root := t.TempDir()
	refusedAt := refusedAtOf()
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", refusedAt, "9:50pm (Asia/Saigon)"))
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))

	col, err := d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	st := sessionOf(t, col, "alpha💬").State
	if st.Status != fleet.StatusWaitingInput || st.WaitingOn != fleet.WaitingUnsentInput {
		t.Errorf("alpha reads %s waiting-on %q, want waiting_input for its unsent draft", st.Status, st.WaitingOn)
	}
	if st.Quota == nil || st.Quota.CutOffAt == nil {
		t.Fatalf("alpha quota = %+v, want the notice's block with its own cut-off", st.Quota)
	}

	// The credential serves again (beta completes a turn after the refusal):
	// alpha's notice still shows on its screen and no record contradicts it, so
	// the cut-off stands and the draft keeps its status.
	appendRecordLine(t, root, "/work/beta", "conv-beta",
		cleanTurnEntry("conv-beta", refusedAt.Add(20*time.Minute)))
	col, err = d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	st = sessionOf(t, col, "alpha💬").State
	if st.Status != fleet.StatusWaitingInput {
		t.Errorf("alpha reads %s after the credential served, want it to stay waiting_input on its draft", st.Status)
	}
	if st.Quota == nil || st.Quota.CutOffAt == nil {
		t.Errorf("alpha quota = %+v, want the notice's cut-off to outlive the credential's recovery", st.Quota)
	}
}

// TestANoRecordSessionHoldingTheNoticeIsCutOff is oracle 7: a session whose own
// record cannot date anything is cut off while its own screen shows the notice
// — and only then. Three reasons a record cannot date anything: no record store
// at all, a store with no matching conversation, and a record that opens but
// holds no answer or refusal yet.
func TestANoRecordSessionHoldingTheNoticeIsCutOff(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(t *testing.T) string{
		"no record store": func(t *testing.T) string { return "" },
		"no matching conversation": func(t *testing.T) string {
			root := t.TempDir()
			writeConversationWithAPIError(t, root, "/work/somewhere-else", "conv-x", "x", sessionStart,
				cleanTurnEntry("conv-x", sessionStart))
			return root
		},
		"a record holding no answer yet": func(t *testing.T) string {
			root := t.TempDir()
			writeRecord(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart)
			return root
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			f := twoSessions()
			f.captures["%1"] = refusalScreen
			f.captures["%2"] = idleFixtureFor("beta")
			opts := []Option{withExec(f.exec), withNonce(func() string { return testNonce }),
				withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) })}
			if root := mk(t); root != "" {
				opts = append(opts, WithRecordRoot(root))
			}
			d := New("testbox", opts...)

			col, err := d.List(ctx, testCaller, driver.ListFilter{})
			if err != nil {
				t.Fatal(err)
			}
			st := sessionOf(t, col, "alpha💬").State
			if st.Status != fleet.StatusQuotaBlocked || st.Quota == nil || st.Quota.CutOffAt == nil {
				t.Fatalf("alpha reads %s with quota %+v, want quota_blocked from its own screen's notice", st.Status, st.Quota)
			}

			// The notice goes and no record ever dated a refusal: nothing holds it.
			f.setCapture("%1", idleFixtureFor("alpha"))
			col, err = d.List(ctx, testCaller, driver.ListFilter{})
			if err != nil {
				t.Fatal(err)
			}
			st = sessionOf(t, col, "alpha💬").State
			if st.Status == fleet.StatusQuotaBlocked || (st.Quota != nil && st.Quota.CutOffAt != nil) {
				t.Errorf("alpha reads %s with quota %+v after its screen-only notice went; a screen the record never "+
					"backed is not a cut-off once it is gone", st.Status, st.Quota)
			}
		})
	}
}

// TestARefusedSessionReadingWorkingShowsNoCutOff is the working case: a session
// whose own record was refused but whose screen shows it working reads working,
// with the block if in force and NO cutOffAt — its work of the moment is the
// truth, and working never shows a cut-off.
func TestARefusedSessionReadingWorkingShowsNoCutOff(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	f.captures["%1"] = fixtureWorking
	// beta stands on the notice and its record dates the refusal, so the
	// credential's block is established from beta — a working screen never
	// establishes one on its own.
	f.captures["%2"] = refusalScreen
	root := t.TempDir()
	refusedAt := refusedAtOf()
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", refusedAt, "9:50pm (Asia/Saigon)"))
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", refusedAt, "9:50pm (Asia/Saigon)"))
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))

	col, err := d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if !d.blockInForce(credentialDefault) {
		t.Fatal("setup: the account is not blocked; the test proves nothing")
	}
	st := sessionOf(t, col, "alpha💬").State
	if st.Status != fleet.StatusWorking {
		t.Errorf("alpha reads %s, want working — its own screen shows it working", st.Status)
	}
	if st.Quota == nil {
		t.Error("alpha carries no block although the account is refusing work")
	}
	if st.Quota != nil && st.Quota.CutOffAt != nil {
		t.Errorf("a working session showed cutOffAt %v; working never shows a cut-off", st.Quota.CutOffAt)
	}
}

// TestAQuotaBlockedSessionTakesTheCommand is the verbs half: a cut-off session
// is as ready for a typed command as an idle one, so the model and effort
// switches and the remote-control toggle all proceed rather than refusing "not
// idle". The prompt guard above them still wins (covered where it lives).
func TestAQuotaBlockedSessionTakesTheCommand(t *testing.T) {
	t.Run("the model switch is typed", func(t *testing.T) {
		f := twoSessions()
		f.captures["%1"] = refusalScreen
		d := newTestDriver(f)
		d.buildsClaudeArgv = true

		got, err := d.SwitchModel(context.Background(), testCaller,
			fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, "opus")
		if err != nil {
			t.Fatal(err)
		}
		if got.Outcome == fleet.OutcomeRefused && strings.Contains(got.Reason, "not idle") {
			t.Fatalf("the switch refused a cut-off session as not idle: %s", got.Reason)
		}
		if n := pastesIn(f.callsSnapshot()); n == 0 {
			t.Error("the command was never typed into the cut-off session")
		}
	})

	t.Run("the effort switch is typed", func(t *testing.T) {
		f := twoSessions()
		f.captures["%1"] = refusalScreen
		d := newTestDriver(f)
		d.buildsClaudeArgv = true
		WithEfforts([]string{"low", "high"})(d)

		got, err := d.SwitchEffort(context.Background(), testCaller,
			fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, "high")
		if err != nil {
			t.Fatal(err)
		}
		if got.Outcome == fleet.OutcomeRefused && strings.Contains(got.Reason, "not idle") {
			t.Fatalf("the switch refused a cut-off session as not idle: %s", got.Reason)
		}
		if n := pastesIn(f.callsSnapshot()); n == 0 {
			t.Error("the command was never typed into the cut-off session")
		}
	})

	t.Run("the remote-control toggle is sent", func(t *testing.T) {
		p := &rcQuotaPort{state: fleet.InferredState(fleet.StatusQuotaBlocked, "blocked", nil)}
		p.state.ControlChannel = &fleet.ControlChannel{State: fleet.ControlChannelOff}
		ack, err := rcToggler{p: p, window: 60 * time.Millisecond, interval: 5 * time.Millisecond}.
			set(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, true)
		if err != nil {
			t.Fatalf("the toggle refused a cut-off session: %v", err)
		}
		if !ack.Accepted {
			t.Errorf("ack = %+v, want accepted", ack)
		}
		if len(p.sends) != 1 || p.sends[0] != "/remote-control" {
			t.Errorf("sends = %v, want the one command", p.sends)
		}
	})
}

// rcQuotaPort is rcPort over a fixed state: enough to prove rcToggler's own
// "not idle" guard lets a cut-off session through.
type rcQuotaPort struct {
	state fleet.SessionState
	sends []string
}

func (p *rcQuotaPort) State(context.Context, fleet.Request, fleet.SessionRef) (fleet.SessionState, error) {
	return p.state, nil
}

func (p *rcQuotaPort) Send(_ context.Context, _ fleet.Request, _ fleet.SessionRef, text string, _ driver.SendOptions) (fleet.DeliveryReceipt, error) {
	p.sends = append(p.sends, text)
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (p *rcQuotaPort) Respond(context.Context, fleet.Request, fleet.SessionRef, fleet.Response) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted}, nil
}
