package opencode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// muster #700: the 2.x event stream translated into the 1.x events the driver
// reads. These test the translation itself — one 2.x envelope in, the 1.x events
// out — and the two facts the rest of the driver depends on: the stuck-runtime
// watch (wedge.go) is opened by a step and closed by its end, and nothing the
// driver does not read is invented into something it does.

// wire2Envelope is a 2.x bus event as the runtime writes one: a type and a data
// payload (docs/adr/575). It is what the translation reads.
func wire2Envelope(typ string, data any) []byte {
	raw, err := json.Marshal(map[string]any{"type": typ, "data": data})
	if err != nil {
		panic(err)
	}
	return raw
}

// translateOne runs one 2.x envelope through the translation and returns its
// single 1.x event, failing when it did not yield exactly one.
func translateOne(t *testing.T, typ string, data any) busEvent {
	t.Helper()
	evs, ok := busEvents(wire2, wire2Envelope(typ, data))
	if !ok {
		t.Fatalf("%s: the translation called a well-formed event malformed", typ)
	}
	if len(evs) != 1 {
		t.Fatalf("%s: yielded %d events, want 1", typ, len(evs))
	}
	return evs[0]
}

// translateNone runs one 2.x envelope through the translation and asserts it
// yielded no 1.x event but was still a well-formed event.
func translateNone(t *testing.T, typ string, data any) {
	t.Helper()
	evs, ok := busEvents(wire2, wire2Envelope(typ, data))
	if !ok {
		t.Fatalf("%s: a well-formed event was called malformed", typ)
	}
	if len(evs) != 0 {
		t.Fatalf("%s: yielded %d events, want none: %+v", typ, len(evs), evs)
	}
}

// props decodes a translated event's 1.x properties into a map for inspection.
func props(t *testing.T, ev busEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.Properties, &m); err != nil {
		t.Fatalf("the translated %s properties are not JSON: %v (%s)", ev.Type, err, ev.Properties)
	}
	return m
}

func TestWire2Event_TurnBoundariesMapToStatusAndIdle(t *testing.T) {
	const sid = "ses_1"

	busy := translateOne(t, "session.execution.started", map[string]any{"sessionID": sid})
	if busy.Type != "session.status" {
		t.Fatalf("execution.started -> %s, want session.status", busy.Type)
	}
	if m := props(t, busy); m["sessionID"] != sid {
		t.Errorf("busy carried sessionID %v, want %s", m["sessionID"], sid)
	}
	var sp struct {
		SessionID string `json:"sessionID"`
		Status    struct {
			Type    string `json:"type"`
			Attempt int    `json:"attempt"`
			Message string `json:"message"`
		} `json:"status"`
	}
	_ = json.Unmarshal(busy.Properties, &sp)
	if sp.Status.Type != "busy" {
		t.Errorf("execution.started -> status %q, want busy", sp.Status.Type)
	}
	if sp.Status.Message != "" {
		t.Errorf("execution.started carried message %q, want none", sp.Status.Message)
	}

	// 2.x names the provider's refusal on the retry, under error. It must reach
	// the 1.x status as its message: classify puts it in the turn's reason and
	// observeStatus keeps it as why a subscription is refused (state.go, quota.go).
	retry := translateOne(t, "session.retry.scheduled", map[string]any{
		"sessionID": sid, "attempt": 2,
		"error": map[string]any{"type": "provider.internal", "message": "overloaded", "status": 503},
	})
	_ = json.Unmarshal(retry.Properties, &sp)
	if retry.Type != "session.status" || sp.Status.Type != "retry" || sp.Status.Attempt != 2 {
		t.Errorf("retry.scheduled -> %s %+v, want session.status retry attempt 2", retry.Type, sp.Status)
	}
	if sp.Status.Message != "overloaded" {
		t.Errorf("retry.scheduled -> message %q, want the provider's own words %q", sp.Status.Message, "overloaded")
	}

	// A retry with no error keeps the empty message the 1.x shape already allows:
	// there is nothing to report, and inventing a reason would be a claim the
	// runtime did not make. Read the raw properties, so a message left over from
	// an earlier decode cannot stand in for one the translation did not write.
	noErr := translateOne(t, "session.retry.scheduled", map[string]any{"sessionID": sid, "attempt": 1})
	if st, _ := props(t, noErr)["status"].(map[string]any); st != nil {
		if msg, ok := st["message"]; ok && msg != "" {
			t.Errorf("a retry with no error carried message %v, want none", msg)
		}
	}

	// An unknown extra field on the retry is ignored, not a reason to drop it:
	// 2.x adds fields over time and the translation reads only what it maps.
	extra := translateOne(t, "session.retry.scheduled", map[string]any{
		"sessionID": sid, "attempt": 3,
		"error":       map[string]any{"type": "provider.internal", "message": "slow down", "status": 503, "retryAfter": 9},
		"nextRetryAt": 1797872911339,
	})
	_ = json.Unmarshal(extra.Properties, &sp)
	if sp.Status.Type != "retry" || sp.Status.Attempt != 3 || sp.Status.Message != "slow down" {
		t.Errorf("a retry with unknown fields -> %+v, want retry attempt 3 with its message", sp.Status)
	}

	for _, typ := range []string{"session.execution.succeeded", "session.execution.failed", "session.execution.interrupted"} {
		ev := translateOne(t, typ, map[string]any{"sessionID": sid})
		if ev.Type != "session.idle" {
			t.Errorf("%s -> %s, want session.idle", typ, ev.Type)
		}
		if m := props(t, ev); m["sessionID"] != sid {
			t.Errorf("%s idle carried sessionID %v, want %s", typ, m["sessionID"], sid)
		}
	}
}

func TestWire2Event_StepFailureMapsToSessionError(t *testing.T) {
	ev := translateOne(t, "session.step.failed", map[string]any{
		"sessionID":          "ses_1",
		"assistantMessageID": "msg_1",
		"error":              map[string]any{"type": "provider.invalid-request", "message": "stub refused"},
	})
	if ev.Type != "session.error" {
		t.Fatalf("step.failed -> %s, want session.error", ev.Type)
	}
	var p wire2ErrorProps
	if err := json.Unmarshal(ev.Properties, &p); err != nil {
		t.Fatalf("decode session.error props: %v", err)
	}
	if p.SessionID != "ses_1" || p.Error.Name != "provider.invalid-request" || p.Error.Data.Message != "stub refused" {
		t.Errorf("session.error = %+v, want the runtime's own name and message", p)
	}
	if p.Error.Data.IsRetryable {
		t.Errorf("a failed step was called retryable; 2.x names a retry with session.retry.scheduled")
	}
}

// A step that ends is not a turn that ends: a 2.x turn is a run of steps, and a
// step may finish "tool-calls" and be followed by another. Only the execution
// events end the turn (docs/adr/575). This is the fact that keeps a tool-calling
// turn from being read as over after its first step.
func TestWire2Event_AStepEndIsNotATurnEnd(t *testing.T) {
	ev := translateOne(t, "session.step.ended", map[string]any{"sessionID": "ses_1", "assistantMessageID": "msg_1", "finish": "tool-calls"})
	if ev.Type != "message.updated" {
		t.Fatalf("step.ended -> %s, want message.updated", ev.Type)
	}
}

func TestWire2Event_StepOpensAndClosesTheAnnouncedMessage(t *testing.T) {
	const sid, msg = "ses_1", "msg_1"
	started := translateOne(t, "session.step.started", map[string]any{"sessionID": sid, "assistantMessageID": msg})
	ended := translateOne(t, "session.step.ended", map[string]any{"sessionID": sid, "assistantMessageID": msg})

	var sp, ep wire2MessageProps
	if err := json.Unmarshal(started.Properties, &sp); err != nil {
		t.Fatalf("step.started props: %v", err)
	}
	if err := json.Unmarshal(ended.Properties, &ep); err != nil {
		t.Fatalf("step.ended props: %v", err)
	}
	if sp.SessionID != sid || sp.Info.ID != msg || sp.Info.Role != "assistant" || sp.Info.SessionID != sid {
		t.Errorf("step.started -> %+v, want an assistant message for %s", sp, msg)
	}
	if sp.Info.Time.Completed != 0 {
		t.Errorf("a started step's message was already completed (%d)", sp.Info.Time.Completed)
	}
	if ep.Info.Time.Completed == 0 {
		t.Errorf("an ended step's message was left open")
	}
}

func TestWire2Event_StreamAndToolPartsAreRecordMovesNotSteps(t *testing.T) {
	cases := []struct {
		typ, partType string
		want          string
	}{
		{"session.text.started", "text", "message.part.updated"},
		{"session.text.ended", "text", "message.part.updated"},
		{"session.text.delta", "text", "message.part.delta"},
		{"session.reasoning.started", "reasoning", "message.part.updated"},
		{"session.reasoning.delta", "reasoning", "message.part.delta"},
		{"session.tool.input.started", "tool", "message.part.updated"},
		{"session.tool.input.ended", "tool", "message.part.updated"},
		{"session.tool.called", "tool", "message.part.updated"},
		{"session.tool.progress", "tool", "message.part.updated"},
		{"session.tool.success", "tool", "message.part.updated"},
		{"session.tool.failed", "tool", "message.part.updated"},
		{"session.tool.input.delta", "tool", "message.part.delta"},
		{"session.step.first-token", "text", "message.part.delta"},
		{"session.step.streamed", "text", "message.part.delta"},
	}
	for _, c := range cases {
		ev := translateOne(t, c.typ, map[string]any{"sessionID": "ses_1", "assistantMessageID": "msg_1", "ordinal": 0, "id": "call_1"})
		if ev.Type != c.want {
			t.Errorf("%s -> %s, want %s", c.typ, ev.Type, c.want)
			continue
		}
		if !busEventMovesRecord(ev.Type) {
			t.Errorf("%s mapped to %s, which the driver does not read as a record move", c.typ, ev.Type)
		}
		var p wire2PartProps
		if err := json.Unmarshal(ev.Properties, &p); err != nil {
			t.Fatalf("%s props: %v", c.typ, err)
		}
		if p.SessionID != "ses_1" || p.Part.SessionID != "ses_1" {
			t.Errorf("%s carried session %q/%q, want ses_1", c.typ, p.SessionID, p.Part.SessionID)
		}
		if p.Part.Type != c.partType {
			t.Errorf("%s mapped to part type %q, want %q", c.typ, p.Part.Type, c.partType)
		}
	}
}

// waitForWedge is what the stuck-runtime watch says after a translated event
// (wedge.go, upstreamTrack.waiting): "unknown" when it was told of no message,
// "none" when every message it heard of is closed, "open-message" while one is.
func wedgeState(u *upstreamTrack) string {
	what, _ := u.waiting(time.Now())
	return what
}

// muster #700 over the watch: the translated stream must open the watch at a
// step's start and close it at the same step's end, and the parts of a message
// (text, reasoning, tool I/O) must NOT open it — they are not steps, and a
// translation that made them steps would report every streamed token as a model
// request hanging.
func TestWire2Event_TheWatchOpensOnAStepAndClosesOnItsEndOnly(t *testing.T) {
	const sid, msg = "ses_1", "msg_1"
	var u upstreamTrack

	feed := func(typ string, data any) {
		ev := translateOne(t, typ, data)
		u.observe(ev.Type, ev.Properties, time.Now())
	}

	// A stream part and a tool call arrive first: neither is a step the watch
	// pairs, so the watch stays told of nothing.
	feed("session.text.started", map[string]any{"sessionID": sid, "assistantMessageID": msg, "ordinal": 0})
	feed("session.tool.called", map[string]any{"sessionID": sid, "assistantMessageID": msg, "id": "call_1"})
	feed("session.text.delta", map[string]any{"sessionID": sid, "assistantMessageID": msg, "ordinal": 0})
	if got := wedgeState(&u); got != "unknown" {
		t.Fatalf("after stream parts the watch says %q, want unknown (nothing opened it)", got)
	}

	// The step opens it...
	feed("session.step.started", map[string]any{"sessionID": sid, "assistantMessageID": msg})
	if got := wedgeState(&u); got != "open-message" {
		t.Fatalf("a started step left the watch at %q, want open-message", got)
	}
	// ...and its end closes it.
	feed("session.step.ended", map[string]any{"sessionID": sid, "assistantMessageID": msg})
	if got := wedgeState(&u); got != "none" {
		t.Fatalf("an ended step left the watch at %q, want none", got)
	}
}

func TestWire2Event_PermissionFormsAndSessionLifecycle(t *testing.T) {
	ask := translateOne(t, "permission.asked", map[string]any{"sessionID": "ses_1", "id": "per_1", "action": "shell", "resources": []string{"echo hi"}})
	if ask.Type != "permission.asked" {
		t.Errorf("permission.asked -> %s", ask.Type)
	}
	if !busEventDrops(ask.Type) {
		t.Errorf("permission.asked is not read as a drop by the status cache")
	}

	replied := translateOne(t, "permission.replied", map[string]any{"sessionID": "ses_1", "requestID": "per_1", "reply": "once"})
	if replied.Type != "permission.replied" {
		t.Errorf("permission.replied -> %s", replied.Type)
	}

	// A form.created nests its session under the form (docs/adr/575).
	q := translateOne(t, "form.created", map[string]any{"form": map[string]any{"id": "frm_1", "sessionID": "ses_1", "title": "t"}})
	if q.Type != "question.asked" {
		t.Errorf("form.created -> %s, want question.asked", q.Type)
	}
	if m := props(t, q); m["sessionID"] != "ses_1" {
		t.Errorf("form.created session was read as %v, want ses_1 (it is nested under form)", m["sessionID"])
	}

	if ev := translateOne(t, "form.replied", map[string]any{"sessionID": "ses_1", "id": "frm_1", "answer": map[string]any{}}); ev.Type != "question.replied" {
		t.Errorf("form.replied -> %s, want question.replied", ev.Type)
	}
	if ev := translateOne(t, "form.cancelled", map[string]any{"sessionID": "ses_1", "id": "frm_1"}); ev.Type != "question.rejected" {
		t.Errorf("form.cancelled -> %s, want question.rejected", ev.Type)
	}

	created := translateOne(t, "session.created", map[string]any{"sessionID": "ses_child", "parentID": "ses_parent"})
	if created.Type != "session.created" {
		t.Fatalf("session.created -> %s", created.Type)
	}
	if m := props(t, created); m["parentID"] != "ses_parent" {
		t.Errorf("session.created did not carry the parent id: %v", m)
	}

	if ev := translateOne(t, "session.renamed", map[string]any{"sessionID": "ses_1", "title": "t"}); ev.Type != "session.updated" {
		t.Errorf("session.renamed -> %s, want session.updated", ev.Type)
	}
	if ev := translateOne(t, "session.deleted", map[string]any{"sessionID": "ses_1"}); ev.Type != "session.deleted" {
		t.Errorf("session.deleted -> %s", ev.Type)
	}
}

// A committed or cleared revert changed the record the driver reads, so it is a
// removal to read again. A STAGED revert has not changed it yet, and announcing a
// removal for it would be claiming the wrong thing (muster #700).
func TestWire2Event_RevertsHintTheRecordOnlyWhenTheyLand(t *testing.T) {
	for _, typ := range []string{"session.revert.committed", "session.revert.cleared"} {
		ev := translateOne(t, typ, map[string]any{"sessionID": "ses_1"})
		if ev.Type != "message.removed" {
			t.Errorf("%s -> %s, want message.removed", typ, ev.Type)
		}
		if !busEventMovesRecord(ev.Type) {
			t.Errorf("%s -> %s is not a record move", typ, ev.Type)
		}
	}
	translateNone(t, "session.revert.staged", map[string]any{"sessionID": "ses_1"})
}

// An event of a type the driver does not read yields nothing rather than a
// guessed mapping (session.inbox.*, session.usage.updated, the configuration
// events). It is still a well-formed event: the feed must count it as one the
// runtime answered (muster #583).
func TestWire2Event_WhatTheDriverDoesNotReadYieldsNothing(t *testing.T) {
	for _, typ := range []string{
		"session.inbox.enqueued", "session.inbox.delivered", "session.usage.updated",
		"session.tool.progress.unknown", "config.updated", "some.future.event",
	} {
		translateNone(t, typ, map[string]any{"sessionID": "ses_1"})
	}
}

func TestWire2Event_MalformedEventIsNotAnEvent(t *testing.T) {
	if _, ok := busEvents(wire2, []byte(`{"data":{"sessionID":"ses_1"}}`)); ok {
		t.Errorf("an envelope with no type was read as an event")
	}
	if _, ok := busEvents(wire2, []byte(`not json`)); ok {
		t.Errorf("unparseable data was read as an event")
	}
}

// A 1.x server's bus is untouched: the seam translates only a 2.x one.
func TestWire2Event_Wire1DelegatesUnchanged(t *testing.T) {
	raw := []byte(`{"type":"session.idle","properties":{"sessionID":"ses_1"}}`)
	evs, ok := busEvents(wire1, raw)
	if !ok || len(evs) != 1 {
		t.Fatalf("a 1.x event -> %v ok=%v, want one event", evs, ok)
	}
	if evs[0].Type != "session.idle" || string(evs[0].Properties) != `{"sessionID":"ses_1"}` {
		t.Errorf("a 1.x event was changed: %+v", evs[0])
	}
	if _, ok := busEvents(wire1, []byte(`{}`)); ok {
		t.Errorf("a 1.x envelope with no type was read as an event")
	}
}

// fixtureEvents is one recorded fixture (testdata/v2) parsed to its event list.
type fixtureEvents struct {
	Events []struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	} `json:"events"`
}

func readFixtureEvents(t *testing.T, name string) fixtureEvents {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "v2", name+".json"))
	if err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	var rec fixtureEvents
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("parsing %s: %v", name, err)
	}
	return rec
}

// muster #700 over the real recordings: every event a 2.x server wrote in the
// testdata fixtures is well-formed (translates with ok), and a successful turn's
// translated stream leaves the watch closed — the runtime announced its steps and
// ended them, so a turn that worked is not one the watch calls hanging.
func TestWire2Event_FixtureStreamsAreWellFormedAndCloseTheWatch(t *testing.T) {
	for _, name := range []string{"text-turn", "tool-call", "permission-ask", "permission-reject", "question-form", "abort", "failed-turn"} {
		rec := readFixtureEvents(t, name)
		if len(rec.Events) == 0 {
			t.Fatalf("%s: no events", name)
		}
		var u upstreamTrack
		for i, e := range rec.Events {
			env := wire2Envelope(e.Type, json.RawMessage(e.Data))
			evs, ok := busEvents(wire2, env)
			if !ok {
				t.Fatalf("%s: event %d (%s) was called malformed", name, i, e.Type)
			}
			for _, ev := range evs {
				u.observe(ev.Type, ev.Properties, time.Now())
			}
		}
		if got := wedgeState(&u); got != "none" {
			t.Errorf("%s: the translated stream left the watch at %q, want none (a turn that ended closed it)", name, got)
		}
	}
}
