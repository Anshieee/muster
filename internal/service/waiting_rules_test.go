package service

// muster #749: the rules a waiting message keeps that the first tests did not
// hold, and the ones the review of them added.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// asleep stops the loop's own passes until something kicks it, so that a test
// can put a result in place that only the call under test may read.
func (m *chatMachine) asleep() {
	m.svc.setHoldPoll(time.Hour)
	time.Sleep(50 * time.Millisecond)
}

// cannotSee makes every look at a session fail, so that nothing is staged.
func (d *chatDriver) cannotSee(on bool) {
	d.turns.set(func() {
		d.turns.pollErr = nil
		if on {
			d.turns.pollErr = errors.New("the listing failed")
		}
	})
}

func stateIs(t *testing.T, m *chatMachine, session, id, want string) {
	t.Helper()
	holdWait(t, id+" to read "+want, func() bool { return m.holdState(t, "op-token", m, session, id) == want })
}

// A caller that may speak as a person does not lend that to a message that joins
// somebody else's turn: it is labelled like any other.
func TestNextTurn_HumanRelayIsNotLentToAWaitingMessage(t *testing.T) {
	one, _ := chatPair(t, false, func(o, _ *Config) {
		o.Principals = append(o.Principals, Principal{Name: "desk", Token: "desk-token",
			Grants: []Grant{GrantSend, GrantHumanRelay}})
	})
	one.d.takeTurns(t)
	one.join(t, "bob")
	one.waitFor(t, "desk-token", one, "bob", "from the desk")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	texts := one.d.turn(t, "bob")
	if len(texts) != 1 || !strings.HasPrefix(texts[0], "[from") {
		t.Fatalf("the turn read %q, with no line naming its sender", texts)
	}
}

func TestNextTurn_AListShowsOnlyTheCallersOwnAndNumbersThemAmongThemselves(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	carol := one.join(t, "carol")
	one.join(t, "bob")
	one.waitFor(t, alice, one, "bob", "a1")
	mine := one.waitFor(t, carol, one, "bob", "c1")
	list := one.holdList(t, carol, one, "bob")
	if len(list) != 1 || list[0].HoldID != mine.HoldID || list[0].Position != 1 {
		t.Fatalf("carol reads %+v", list)
	}
}

func TestNextTurn_TheQueueIsBounded(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.join(t, "carl")
	one.join(t, "dora")
	refused := func(r fleet.DeliveryReceipt, limit int) {
		t.Helper()
		if r.Outcome != fleet.OutcomeRefused || r.HoldID != "" || !strings.Contains(r.Reason, fmt.Sprint(limit)) {
			t.Fatalf("receipt = %+v, want a refusal naming %d", r, limit)
		}
	}

	// Per receiving session, in messages.
	for i := range waitingMaxPerSession {
		if r := one.waitFor(t, "op-token", one, "bob", fmt.Sprintf("n%d", i)); r.Outcome != fleet.OutcomeDeferred {
			t.Fatalf("message %d: %+v", i, r)
		}
	}
	refused(one.waitFor(t, "op-token", one, "bob", "one too many"), waitingMaxPerSession)
	// Per sender, across sessions.
	for i := range waitingMaxPerSender - waitingMaxPerSession {
		if r := one.waitFor(t, "op-token", one, "carl", fmt.Sprintf("m%d", i)); r.Outcome != fleet.OutcomeDeferred {
			t.Fatalf("message %d: %+v", i, r)
		}
	}
	refused(one.waitFor(t, "op-token", one, "dora", "one too many"), waitingMaxPerSender)

	// Per receiving session, in bytes.
	alice := one.join(t, "alice")
	big := strings.Repeat("x", 30000)
	n := waitingMaxBytesPerSession / len(big)
	for i := range n {
		if r := one.waitFor(t, alice, one, "dora", fmt.Sprintf("%d%s", i, big)); r.Outcome != fleet.OutcomeDeferred {
			t.Fatalf("big message %d: %+v", i, r)
		}
	}
	refused(one.waitFor(t, alice, one, "dora", "last"+big), waitingMaxBytesPerSession)
}

func TestNextTurn_AFailedStagingKeepsTheOrder(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.d.turns.set(func() {
		one.d.turns.stageErr = func(text string) error {
			if strings.HasSuffix(text, "first") {
				return errors.New("the disk is full")
			}
			return nil
		}
	})
	one.waitFor(t, "op-token", one, "bob", "first")
	one.waitFor(t, "op-token", one, "bob", "second")
	time.Sleep(50 * time.Millisecond)
	if n := one.d.spool("bob").Waiting(); n != 0 {
		t.Fatalf("%d staged ahead of the message that could not be", n)
	}
	one.d.turns.set(func() { one.d.turns.stageErr = nil })
	holdWait(t, "both staged", staged(one.d, "bob", 2))
}

// A waiting message starts nothing, so it does not clear `done` when accepted;
// its delivery, which is a turn reading it, does.
func TestNextTurn_DoneIsClearedOnDeliveryAndNotOnAcceptance(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.op(t, http.MethodPost, "/v1/machines/one/sessions/bob/labels", map[string]any{"labels": map[string]any{"done": ""}})
	done := func() bool {
		_, ok := one.svc.labels.get("fake", "bob", nil)[fleet.LabelDone]
		return ok
	}
	if !done() {
		t.Fatal("the label was not set")
	}
	r := one.waitFor(t, "op-token", one, "bob", "news")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	if !done() {
		t.Fatal("accepting a waiting message cleared done")
	}
	one.d.turn(t, "bob")
	stateIs(t, one, "bob", r.HoldID, fleet.HoldReleased+"/delivered")
	if done() {
		t.Fatal("done survived the delivery")
	}
}

func TestNextTurn_ACloseReportsWhatItFindsAlreadyHappened(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.join(t, "carl")

	// Delivered since the last pass: reported as delivered, not as ended.
	read := one.waitFor(t, "op-token", one, "bob", "read")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	one.asleep()
	one.d.turn(t, "bob")
	one.close(t, "bob")
	stateIs(t, one, "bob", read.HoldID, fleet.HoldReleased+"/delivered")

	// Taken and not yet proven: it may have been read, so it is not "never".
	one.svc.setHoldPoll(5 * time.Millisecond)
	one.svc.kickHolds()
	maybe := one.waitFor(t, "op-token", one, "carl", "maybe")
	holdWait(t, "staged", staged(one.d, "carl", 1))
	one.asleep()
	one.d.claim("carl")
	left := one.waitFor(t, "op-token", one, "carl", "left")
	one.close(t, "carl")
	stateIs(t, one, "carl", maybe.HoldID, fleet.HoldReleased+"/unknown")
	stateIs(t, one, "carl", left.HoldID, fleet.HoldEnded+"/")
}

// A later session under the same name is not the one a message was kept for.
func TestNextTurn_ANewSessionUnderTheNameIsGivenNothing(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.d.cannotSee(true)
	old := one.waitFor(t, "op-token", one, "bob", "for the first bob")
	one.d.turns.set(func() { one.d.turns.runs["bob"] = "second" })
	// The same text is a new send to the new session, not a repeat.
	fresh := one.waitFor(t, "op-token", one, "bob", "for the first bob")
	if fresh.HoldID == old.HoldID {
		t.Fatalf("answered with the earlier session's message: %+v", fresh)
	}
	one.d.cannotSee(false)
	stateIs(t, one, "bob", old.HoldID, fleet.HoldEnded+"/")
	holdWait(t, "only the new one staged", staged(one.d, "bob", 1))
	if texts := one.d.turn(t, "bob"); len(texts) != 1 {
		t.Fatalf("the new session read %q", texts)
	}
}

func TestNextTurn_APacedRelaunchsMarkStagesNothing(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.d.cannotSee(true)
	one.waitFor(t, "op-token", one, "bob", "later")
	one.svc.relaunch.mark("fake", "bob")
	one.d.cannotSee(false)
	time.Sleep(50 * time.Millisecond)
	if n := one.d.spool("bob").Waiting(); n != 0 {
		t.Fatalf("%d staged into a session a relaunch holds", n)
	}
	one.svc.relaunch.unmark("fake", "bob")
	holdWait(t, "staged once the mark is gone", staged(one.d, "bob", 1))
}

// A numbered message stays with the session it was addressed to, also when that
// session is renamed outside the service.
func TestNextTurn_ANumberedOneFollowsItsSession(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	one.d.cannotSee(true)
	a := one.tool(t, alice, "send_message", map[string]any{"session": "bob", "text": "ping", "turn": "next"})
	if a.Reply == nil || a.Reply.Number == 0 {
		t.Fatalf("send = %+v", a)
	}
	if _, err := one.d.Rename(context.Background(), fleet.Request{}, fleet.SessionRef{ID: "bob"}, "bob2"); err != nil {
		t.Fatal(err)
	}
	one.d.cannotSee(false)
	holdWait(t, "staged under the new name", staged(one.d, "bob2", 1))
}

// A session reads its sends on a peer only from a peer that keeps the list to
// the session's own: an older one would hand it everybody's.
func TestNextTurn_ASessionsListIsNotRelayedToAnOlderPeer(t *testing.T) {
	one, two := waitingRig(t)
	alice := one.join(t, "alice")
	two.join(t, "bob")
	asked := 0
	two.intercept(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if strings.HasSuffix(r.URL.Path, "/holds") {
			asked++
		}
		if r.URL.Path != "/v1/health" {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(strings.Replace(rec.Body.String(), `"supportsNextTurn":true`, `"supportsNextTurn":false`, 1)))
	})
	code, raw := labelCall(t, http.MethodGet, one.srv.URL+"/v1/machines/two/sessions/bob/holds", alice, nil, nil)
	if code != http.StatusNotImplemented || asked != 0 {
		t.Fatalf("a session's list = %d %s, the peer was asked %d times", code, raw, asked)
	}
}

// A relay this machine does not trust has every session behind it under one
// name, so a session there is shown none.
func TestNextTurn_ASessionBehindAnUntrustedRelayIsShownNone(t *testing.T) {
	one, _ := chatPair(t, false, func(o, _ *Config) {
		o.Principals = append(o.Principals, Principal{Name: "stranger", Token: "stranger-token",
			Grants: []Grant{GrantRead, GrantSend, GrantRelay}})
	})
	one.d.takeTurns(t)
	one.join(t, "bob")
	one.waitFor(t, "stranger-token", one, "bob", "theirs")
	code, raw := labelCall(t, http.MethodGet, one.srv.URL+"/v1/machines/one/sessions/bob/holds", "stranger-token", nil,
		map[string]string{onBehalfOfHeader: sessionPrincipalPrefix + "far/x"})
	if code != http.StatusOK || !strings.Contains(string(raw), `"holds":[]`) {
		t.Fatalf("list = %d %s", code, raw)
	}
}

// A waiting message counts against what one session takes from other sessions
// within an hour (muster #639): once, when it is kept, and not again when it is
// handed over. A refused one and a repeat of a waiting one are not counted.
func TestNextTurn_CountsOnceAgainstTheHourlyBound(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	accepted := func(text string) fleet.DeliveryReceipt {
		t.Helper()
		r := one.waitFor(t, alice, one, "bob", text)
		if r.Outcome != fleet.OutcomeDeferred {
			t.Fatalf("%s: %+v", text, r)
		}
		return r
	}

	one.d.turns.set(func() { one.d.turns.refusal = "not now" })
	for i := range sessionMessagesPerHour {
		if r := one.waitFor(t, alice, one, "bob", fmt.Sprintf("refused %d", i)); r.Outcome != fleet.OutcomeRefused {
			t.Fatalf("%+v", r)
		}
	}
	one.d.turns.set(func() { one.d.turns.refusal = "" })

	half := sessionMessagesPerHour / 2
	for i := range half {
		accepted(fmt.Sprintf("a%d", i))
	}
	holdWait(t, "staged", staged(one.d, "bob", half))
	one.d.turn(t, "bob")
	holdWait(t, "all reported", func() bool { return !one.svc.openWaiting() })

	var first fleet.DeliveryReceipt
	for i := range sessionMessagesPerHour - half {
		if r := accepted(fmt.Sprintf("b%d", i)); i == 0 {
			first = r
		}
	}
	over := one.waitFor(t, alice, one, "bob", "one too many")
	if over.Outcome != fleet.OutcomeRefused || over.Reason != sessionRateRefusal() {
		t.Fatalf("over the bound = %+v", over)
	}
	if again := accepted("b0"); again.HoldID != first.HoldID {
		t.Fatalf("a repeat at the bound = %+v", again)
	}
}
