package tmux

import (
	"context"
	"strings"
	"sync/atomic"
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

// probeRef names the fixture's first session, alpha💬.
func probeRef() fleet.SessionRef {
	return fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
}

// TestProbeRecordCorrectsAScreenDatedBlock is the #621 review's own probe, the
// block half: a refusal first seen on the screen dates the block "now", which
// is only an upper bound. When the session's own record then dates the same
// refusal earlier, the block must take the recorded time and become observed.
func TestProbeRecordCorrectsAScreenDatedBlock(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart, map[string]any{"type": "mode", "mode": "normal", "sessionId": "conv-alpha"})
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))
	if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	at := sessionStart.Add(2*time.Hour - time.Minute)
	appendRecordLine(t, root, "/work/alpha", "conv-alpha", rateLimitEntry("conv-alpha", at, "9:50pm (Asia/Saigon)"))
	if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	q, obs := d.quotaBlockFor(credentialDefault)
	if q == nil || !q.Since.Equal(at) || !obs {
		t.Errorf("block %+v observed=%v, want since %v observed", q, obs, at)
	}
}

// TestProbeRecordCorrectsAScreenDatedCutOff is the review's cut-off probe: a
// notice seen before its record line, where cutOffAt must be corrected to the
// record's time and the entry marked observed so it survives a restart.
func TestProbeRecordCorrectsAScreenDatedCutOff(t *testing.T) {
	f := twoSessions()
	f.captures["%1"] = refusalScreen
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	writeRecord(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart)
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))
	if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	at := sessionStart.Add(2*time.Hour - time.Minute)
	appendRecordLine(t, root, "/work/alpha", "conv-alpha", rateLimitEntry("conv-alpha", at, "9:50pm (Asia/Saigon)"))
	col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	q := sessionOf(t, col, "alpha💬").State.Quota
	if q == nil || q.CutOffAt == nil || !q.CutOffAt.Equal(at) {
		t.Errorf("quota = %+v (cutOffAt %v), want cutOffAt %v", q, q.CutOffAt, at)
	}
	if c := d.cutOffFor("alpha💬"); !c.observed {
		t.Error("still not observed: it will not be persisted")
	}
	if q != nil && !q.Since.Equal(at) {
		t.Errorf("since %v want %v", q.Since, at)
	}
}

// TestProbeWorkingAfterLiftCarriesNoQuota is the review's probe for finding 2:
// a refused session seen working after the account recovered carries no quota
// when no block is in force.
func TestProbeWorkingAfterLiftCarriesNoQuota(t *testing.T) {
	s := newServedFixture(t)
	s.list(t)
	appendRecordLine(t, s.root, "/work/beta", "conv-beta", cleanTurnEntry("conv-beta", s.refusedAt.Add(20*time.Minute)))
	s.list(t)
	s.f.setCapture("%1", fixtureWorking)
	st := sessionOf(t, s.list(t), "alpha💬").State
	if st.Status != fleet.StatusWorking {
		t.Fatalf("setup: %s", st.Status)
	}
	if st.Quota != nil {
		t.Errorf("List: working, no block in force, quota = %+v, want absent", st.Quota)
	}
	got, err := s.d.State(context.Background(), testCaller, probeRef())
	if err != nil {
		t.Fatal(err)
	}
	if got.Quota != nil {
		t.Errorf("State: quota = %+v, want absent", got.Quota)
	}
}

// TestProbeCutOffKeepsTheBlocksCause is the review's probe for finding 3: a
// cut-off session on a refused credential keeps the block's own cause.
func TestProbeCutOffKeepsTheBlocksCause(t *testing.T) {
	at := sessionStart
	block := &fleet.QuotaBlock{Credential: "c", Since: at.Add(time.Hour), Cause: fleet.QuotaCauseCredentialRefused}
	st := applyQuotaFacts(fleet.SessionState{Status: fleet.StatusIdle}, "c", block, false,
		&quotaCutOff{credential: "c", refusal: at, observed: true, hint: "9pm"})
	if st.Quota == nil || st.Quota.Cause != fleet.QuotaCauseCredentialRefused {
		t.Errorf("quota = %+v, want cause credential-refused", st.Quota)
	}
}

// draftOverStaleNotice is a screen holding a human's draft above a notice that
// is history now.
const draftOverStaleNotice = "transcript\nYou've hit your weekly limit · resets Thu 9:00\n" +
	quotaServedRule + "\n❯ a draft I typed\n" + quotaServedRule + "\n"

// TestACommandRelayedToACutOffSessionLeavesItCutOff is oracle item 4: a command
// meant for the runtime is not an ordinary message, so relaying it (or having
// the remote-control grant) must not end a cut-off. A shell line is refused even
// for a relay, so nothing is typed; the rest are delivered but leave the entry
// standing and the next listing still shows the cut-off.
func TestACommandRelayedToACutOffSessionLeavesItCutOff(t *testing.T) {
	ctx := context.Background()
	s := newServedFixture(t)
	s.list(t)
	if !s.liveCutOff("alpha💬") {
		t.Fatal("setup: alpha is not cut off")
	}
	send := func(t *testing.T, text string) fleet.DeliveryReceipt {
		t.Helper()
		got, err := s.d.Send(ctx, testCaller, probeRef(), text, driver.SendOptions{Submit: true, HumanRelay: true})
		if err != nil {
			t.Fatalf("Send(%q): %v", text, err)
		}
		return got
	}

	// A shell line is runtime syntax, refused in any hands: nothing is typed.
	if got := send(t, "!ls"); got.Outcome != fleet.OutcomeRefused {
		t.Errorf("a relayed !ls = %s (%s), want refused: runtime syntax is not a message even from a relay",
			got.Outcome, got.Reason)
	}
	// Everything else is delivered — a relay means it — but asks the runtime for
	// no turn, so it cannot end the cut-off.
	for _, text := range []string{"/clear", "/model sonnet", "/effort high", "/remote-control"} {
		got := send(t, text)
		if got.Outcome == fleet.OutcomeRefused {
			t.Errorf("a relayed %q was refused: %s", text, got.Reason)
		}
		if !s.liveCutOff("alpha💬") {
			t.Fatalf("the relayed command %q ended the cut-off; only an ordinary message may", text)
		}
	}
	col := s.list(t)
	st := sessionOf(t, col, "alpha💬").State
	if st.Status != fleet.StatusQuotaBlocked || st.Quota == nil || st.Quota.CutOffAt == nil {
		t.Errorf("alpha reads %s with quota %+v after relayed commands, want it still cut off", st.Status, st.Quota)
	}
}

// TestADraftOverAnOldNoticeLosesItsQuotaWhenTheAccountServes is oracle item 8:
// a session holding a draft over an old notice is not cut off once its own
// record shows it served; it carries the account block while the account is
// blocked and loses it when the account serves again.
func TestADraftOverAnOldNoticeLosesItsQuotaWhenTheAccountServes(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	f.captures["%1"] = draftOverStaleNotice
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	t1 := sessionStart.Add(5 * time.Minute)
	t2 := sessionStart.Add(10 * time.Minute)
	t3 := sessionStart.Add(20 * time.Minute)
	// alpha's own record served a turn; the account was refused later, on
	// beta's record.
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		cleanTurnEntry("conv-alpha", t1))
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", t2, "9:50pm (Asia/Saigon)"))
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))

	col, err := d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	st := sessionOf(t, col, "alpha💬").State
	if st.Status != fleet.StatusWaitingInput {
		t.Fatalf("alpha reads %s, want waiting_input on its draft", st.Status)
	}
	if st.Quota == nil {
		t.Fatalf("alpha carried no block, want the account block while the account is blocked")
	}
	if st.Quota.CutOffAt != nil || st.Quota.Lifted {
		t.Fatalf("alpha's block = %+v, want the account block with no cut-off of its own", st.Quota)
	}

	// beta serves a turn after the refusal: the account block ends.
	appendRecordLine(t, root, "/work/beta", "conv-beta", cleanTurnEntry("conv-beta", t3))
	col, err = d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if st := sessionOf(t, col, "alpha💬").State; st.Status != fleet.StatusWaitingInput || st.Quota != nil {
		t.Errorf("alpha reads %s with quota %+v, want its draft and no block once the account serves", st.Status, st.Quota)
	}
}

// TestStateAndListAgreeOnACutOff is oracle item 9: a one-session read and a
// listing must report the same cut-off (#10).
func TestStateAndListAgreeOnACutOff(t *testing.T) {
	ctx := context.Background()
	s := newServedFixture(t)
	col := s.list(t)
	want := sessionOf(t, col, "alpha💬").State
	if want.Status != fleet.StatusQuotaBlocked || want.Quota == nil || want.Quota.CutOffAt == nil {
		t.Fatalf("setup: alpha = %s with quota %+v, want a cut-off", want.Status, want.Quota)
	}
	got, err := s.d.State(ctx, testCaller, probeRef())
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != want.Status {
		t.Errorf("State status = %s, List status = %s", got.Status, want.Status)
	}
	if got.Quota == nil || got.Quota.CutOffAt == nil || !got.Quota.CutOffAt.Equal(*want.Quota.CutOffAt) {
		t.Errorf("State quota = %+v, List quota = %+v; the two must agree on the cut-off", got.Quota, want.Quota)
	}
}

// TestARenameKeepsTheCutOff is oracle item 10: the cut-off follows the session
// to its new id, does not follow a recycled id, and is not dropped by a
// filtered listing.
func TestARenameKeepsTheCutOff(t *testing.T) {
	ctx := context.Background()

	t.Run("the entry follows the session to its new id", func(t *testing.T) {
		s := newServedFixture(t)
		s.list(t)
		if !s.liveCutOff("alpha💬") {
			t.Fatal("setup: alpha is not cut off")
		}
		req := testCaller
		req.Expect.StartedAt = &sessionStart
		if _, err := s.d.Rename(ctx, req, probeRef(), "alpha-2"); err != nil {
			t.Fatalf("Rename: %v", err)
		}
		if s.d.cutOffFor("alpha💬") != nil {
			t.Error("the cut-off stayed under the old id after the rename")
		}
		c := s.d.cutOffFor("alpha-2")
		if c == nil || !c.live() {
			t.Fatalf("cut-off = %+v, want it to follow the session to its new id", c)
		}
		if !c.refusal.Equal(s.refusedAt) {
			t.Errorf("the moved cut-off holds refusal %v, want %v", c.refusal, s.refusedAt)
		}
	})

	t.Run("a recycled id does not inherit the entry", func(t *testing.T) {
		d := newTestDriver(twoSessions())
		d.setCutOff("alpha💬", &quotaCutOff{
			credential: credentialDefault, created: sessionStart,
			refusal: refusedAtOf(), observed: true,
		})
		// The same id now holds a session that started an hour later.
		d.pruneCutOffs([]paneRow{{session: "alpha💬", created: sessionStart.Add(time.Hour)}})
		if d.cutOffFor("alpha💬") != nil {
			t.Error("a cut-off survived onto a session that recycled the id")
		}
		// Control: the same process keeps it.
		kept := sessionStart.Add(time.Hour)
		d.setCutOff("beta", &quotaCutOff{
			credential: credentialDefault, created: kept,
			refusal: refusedAtOf(), observed: true,
		})
		d.pruneCutOffs([]paneRow{{session: "beta", created: kept}})
		if d.cutOffFor("beta") == nil {
			t.Error("prune dropped a cut-off whose session is still live")
		}
	})

	t.Run("a filtered listing drops no entry", func(t *testing.T) {
		s := newServedFixture(t)
		s.list(t)
		if !s.liveCutOff("alpha💬") {
			t.Fatal("setup: alpha is not cut off")
		}
		if _, err := s.d.List(ctx, testCaller, driver.ListFilter{ID: "beta"}); err != nil {
			t.Fatal(err)
		}
		if !s.liveCutOff("alpha💬") {
			t.Error("a listing filtered to another session dropped alpha's cut-off")
		}
	})
}

// TestACutOffSessionHoldingADraftStillRefusesTheVerbs is oracle item 11: a
// session cut off while holding a draft reads waiting_input, not quota_blocked,
// so the verbs that type into a session are still refused — and nothing is
// written.
func TestACutOffSessionHoldingADraftStillRefusesTheVerbs(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	f.captures["%1"] = draftOverStaleNotice
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		rateLimitEntry("conv-beta", refusedAtOf(), "9:50pm (Asia/Saigon)"))
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))

	if st, err := d.State(ctx, testCaller, probeRef()); err != nil || st.Status != fleet.StatusWaitingInput ||
		st.Quota == nil || st.Quota.CutOffAt == nil {
		t.Fatalf("setup: state = %+v, err = %v; want waiting_input under a live cut-off", st, err)
	}

	got, err := d.SwitchModel(ctx, testCaller, probeRef(), "opus")
	if err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "not idle") {
		t.Errorf("SwitchModel = %s (%s), want a not-idle refusal", got.Outcome, got.Reason)
	}
	if pastesIn(f.callsSnapshot()) != 0 {
		t.Error("a refused model switch still typed into the session")
	}

	p := &rcQuotaPort{state: fleet.InferredState(fleet.StatusWaitingInput, "draft", nil)}
	p.state.ControlChannel = &fleet.ControlChannel{State: fleet.ControlChannelOff}
	if _, err := (rcToggler{p: p, window: 60 * time.Millisecond, interval: 5 * time.Millisecond}).
		set(ctx, testCaller, probeRef(), true); err == nil || !strings.Contains(err.Error(), "not idle") {
		t.Errorf("the toggle = %v, want a not-idle conflict", err)
	}
	if len(p.sends) != 0 {
		t.Errorf("a refused toggle sent %v", p.sends)
	}
}

// TestAQuietListingOpensNoRecord is oracle item 13: a listing with no block in
// force, no notice on any screen and no remembered cut-off has nothing to read,
// so it must not open a single record — the same discipline the credential's own
// settlement keeps.
func TestAQuietListingOpensNoRecord(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	f.captures["%1"] = idleFixtureFor("alpha")
	f.captures["%2"] = idleFixtureFor("beta")
	root := t.TempDir()
	// Both sessions have a record, one ending in a refusal — but no screen holds
	// a notice and no block is in force, so nothing should look.
	writeConversationWithAPIError(t, root, "/work/alpha", "conv-alpha", "alpha💬", sessionStart,
		rateLimitEntry("conv-alpha", refusedAtOf(), "9:50pm (Asia/Saigon)"))
	writeConversationWithAPIError(t, root, "/work/beta", "conv-beta", "beta", sessionStart,
		cleanTurnEntry("conv-beta", sessionStart.Add(5*time.Minute)))
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return sessionStart.Add(2 * time.Hour) }), WithRecordRoot(root))

	var reads atomic.Int64
	d.quotaProbe.read = func(path string) (apiErrorFact, recordVerdict) {
		reads.Add(1)
		return latestServedEntry(path)
	}

	col, err := d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if n := reads.Load(); n != 0 {
		t.Errorf("the listing opened a record %d time(s); with no block, no notice and no remembered cut-off there is nothing to read", n)
	}
	if q := quotaOnlyOf(col); q != nil {
		t.Errorf("the quiet listing reported a block: %+v", q)
	}
	if st := sessionOf(t, col, "alpha💬").State; st.Quota != nil {
		t.Errorf("alpha carried quota %+v on a quiet listing", st.Quota)
	}
}

// While a block is in force its since and reset words are the account's; a
// session's own older words must not appear beside them. They stand in only
// where the block has none of its own, or once it has lifted (#622).
func TestBlocksOwnResetHintWins(t *testing.T) {
	at := sessionStart
	cut := &quotaCutOff{credential: "c", refusal: at, observed: true, hint: "9pm Monday"}
	for _, tc := range []struct {
		name  string
		block *fleet.QuotaBlock
		want  string
	}{
		{"block with its own words", &fleet.QuotaBlock{Credential: "c", Since: at.Add(48 * time.Hour), ResetHint: "Friday 9am"}, "Friday 9am"},
		{"block with none", &fleet.QuotaBlock{Credential: "c", Since: at.Add(48 * time.Hour)}, "9pm Monday"},
		{"lifted", nil, "9pm Monday"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := applyQuotaFacts(fleet.SessionState{Status: fleet.StatusIdle}, "c", tc.block, true, cut)
			if st.Quota == nil || st.Quota.ResetHint != tc.want {
				t.Errorf("quota = %+v, want reset words %q", st.Quota, tc.want)
			}
		})
	}
}
