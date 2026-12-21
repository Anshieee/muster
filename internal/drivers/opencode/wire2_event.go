package opencode

import (
	"encoding/json"
	"strconv"
	"strings"
)

// The 2.x event stream translated into the 1.x events the driver reads
// (muster #700, docs/adr/575).
//
// The bus is where events enter the driver (bus.go, dispatch), so the bus is
// where a 2.x server's stream is turned back into the names and properties
// subscribe.go already maps — session.status, session.idle, session.error,
// message.updated, message.part.updated, message.part.delta, message.removed,
// permission.*, question.*, session.created/updated/deleted. Everything
// downstream is left unedited: wedge.go's stuck-runtime watch
// (upstreamTrack.observe), statuscache.go's record-moved hints (busEventMovesRecord)
// and the subscription's own handling all read those 1.x events, not 2.x.
//
// The mapping is the one docs/adr/575 measured. Two facts turn it:
//
//   - a 2.x turn is a sequence of STEPS. session.step.started opens a step and
//     session.step.ended closes it with a finish reason; a step that finishes
//     "tool-calls" is followed by another step, so a step ending is not a turn
//     ending. The turn ends only at session.execution.succeeded, .failed or
//     .interrupted.
//   - a 2.x failure is named twice: session.step.failed {error} then
//     session.execution.failed {error}. The 1.x session.error carries the turn's
//     failure and the 1.x idle that ends the turn carries it back (subscribe.go,
//     failure/idle), so the step failure becomes the session.error and the
//     execution failure becomes only the idle. The error's name is carried as
//     the runtime wrote it; nothing here branches on a runtime string name.
//
// An event of a type the driver does not read — the inbox, the usage running
// total, the configuration *.updated events — yields no event. That is not a
// gap: the driver reads none of them on the 1.x line either.

// wire2Event is one event of a 2.x server's bus. This file reads its type and
// the payload its translation needs; the rest of the envelope (id, created,
// location, durable) is 2.x's own bookkeeping.
type wire2Event struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// wire2EventData is the union of the payload fields the translations read. Each
// event type reads only the fields its mapping names; a field it does not carry
// stays zero, and a field this translator does not recognise is left unknown.
type wire2EventData struct {
	SessionID          string           `json:"sessionID"`
	ParentID           string           `json:"parentID"`
	AssistantMessageID string           `json:"assistantMessageID"`
	ID                 string           `json:"id"`
	Ordinal            int              `json:"ordinal"`
	Attempt            int              `json:"attempt"`
	Error              *wire2EventError `json:"error"`
	// Form carries the session id of a form.created, which 2.x nests under the
	// form rather than at the top of the payload (docs/adr/575).
	Form *struct {
		SessionID string `json:"sessionID"`
	} `json:"form"`
}

// wire2EventError is the error object a 2.x session.step.failed and
// session.execution.failed carry.
type wire2EventError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// busEvents decodes one event of a server's bus and translates it into the 1.x
// events the rest of the driver reads. A 1.x server yields the event unchanged; a
// 2.x server yields zero or more. ok is false only when data is not a well-formed
// event (an envelope with no type), which the feed ignores.
func busEvents(wire wireProtocol, data []byte) ([]busEvent, bool) {
	if wire != wire2 {
		ev, ok := parseBusEvent(data)
		if !ok {
			return nil, false
		}
		return []busEvent{ev}, true
	}
	return wire2BusEvents(data)
}

// wire2BusEvents translates one 2.x event. An event of a type the driver does not
// read, and one whose translation changes nothing (a staged revert), yields no
// events; both are still a well-formed event, so ok is true and the feed counts
// the runtime as one that answered.
func wire2BusEvents(data []byte) ([]busEvent, bool) {
	var ev wire2Event
	if json.Unmarshal(data, &ev) != nil || ev.Type == "" {
		return nil, false
	}
	var d wire2EventData
	_ = json.Unmarshal(ev.Data, &d)
	switch ev.Type {
	case "session.execution.started":
		return []busEvent{wire2StatusEvent(d.SessionID, "busy", 0, "")}, true
	case "session.retry.scheduled":
		// 2.x names the provider's refusal on the retry event, under error. The
		// 1.x status carries it as its message, which is what classify puts in the
		// turn's reason and in the evidence line, and what observeStatus keeps as
		// the reason a subscription is refused (state.go, quota.go). An event with
		// no error keeps the empty message the 1.x shape already allows.
		return []busEvent{wire2StatusEvent(d.SessionID, "retry", d.Attempt, wire2ErrorMessage(d.Error))}, true
	case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
		// Any of the three ends the turn. The failure, when there was one, is
		// already this turn's end (session.step.failed below), which the idle
		// carries back out (subscribe.go, idle).
		return []busEvent{wire2SessionEvent("session.idle", d.SessionID)}, true
	case "session.step.failed":
		return []busEvent{wire2FailureEvent(d.SessionID, d.Error)}, true
	case "session.step.started":
		return []busEvent{wire2MessageEvent(d.SessionID, d.AssistantMessageID, 0)}, true
	case "session.step.ended":
		// A non-zero completion closes the message the watch opened; a 2.x step
		// carries no completion time, and the watch reads the field only for
		// zero/non-zero (wedge.go, observe).
		return []busEvent{wire2MessageEvent(d.SessionID, d.AssistantMessageID, wire2StepDone)}, true
	case "session.step.first-token", "session.step.streamed",
		"session.text.delta", "session.reasoning.delta", "session.tool.input.delta":
		return []busEvent{wire2PartEvent("message.part.delta", ev.Type, d)}, true
	case "session.text.started", "session.text.ended",
		"session.reasoning.started", "session.reasoning.ended",
		"session.tool.input.started", "session.tool.input.ended",
		"session.tool.called", "session.tool.progress",
		"session.tool.success", "session.tool.failed":
		return []busEvent{wire2PartEvent("message.part.updated", ev.Type, d)}, true
	case "permission.asked":
		return []busEvent{wire2SessionEvent("permission.asked", d.SessionID)}, true
	case "permission.replied":
		return []busEvent{wire2SessionEvent("permission.replied", d.SessionID)}, true
	case "form.created":
		return []busEvent{wire2SessionEvent("question.asked", wire2FormSession(&d))}, true
	case "form.replied":
		return []busEvent{wire2SessionEvent("question.replied", d.SessionID)}, true
	case "form.cancelled":
		return []busEvent{wire2SessionEvent("question.rejected", d.SessionID)}, true
	case "session.created":
		return []busEvent{wire2CreatedEvent(d.SessionID, d.ParentID)}, true
	case "session.renamed":
		return []busEvent{wire2SessionEvent("session.updated", d.SessionID)}, true
	case "session.deleted":
		return []busEvent{wire2SessionEvent("session.deleted", d.SessionID)}, true
	case "session.revert.committed", "session.revert.cleared":
		// A committed or cleared revert changes the record the driver reads: the
		// 1.x message.removed is the hint to read it again (recordevent.go).
		return []busEvent{wire2SessionEvent("message.removed", d.SessionID)}, true
	case "session.revert.staged":
		// Staging a revert has not yet changed the record the driver reads; the
		// hint is minted when the revert lands (committed) or is cleared.
		return nil, true
	}
	// A well-formed event of a type the driver does not read (session.inbox.*,
	// session.usage.updated, the configuration *.updated events, ...).
	return nil, true
}

// wire2StepDone is the completion stamp a translated session.step.ended carries.
// 2.x stamps no time on a step, and the watch reads message.updated's
// time.completed only for zero/non-zero, so any non-zero value is the whole fact.
const wire2StepDone = 1

// wire2PartType names the 1.x part the 2.x stream event carries.
func wire2PartType(evType string) string {
	switch {
	case strings.HasPrefix(evType, "session.tool."):
		return "tool"
	case strings.HasPrefix(evType, "session.reasoning."):
		return "reasoning"
	}
	return "text"
}

// wire2PartID is the part id a translated stream event carries. 2.x names a tool
// part by its call id and a text or reasoning block by its message and ordinal;
// the driver reads the id only for the step parts the watch pairs, so this is
// bookkeeping, not a fact the driver depends on.
func wire2PartID(d wire2EventData) string {
	if d.ID != "" {
		return d.ID
	}
	if d.AssistantMessageID != "" {
		return d.AssistantMessageID + "-" + strconv.Itoa(d.Ordinal)
	}
	return ""
}

// wire2FormSession is the session a form.created names: 2.x nests it under the
// form, and an answer that already flattened it is honoured the same way.
func wire2FormSession(d *wire2EventData) string {
	if d.SessionID != "" {
		return d.SessionID
	}
	if d.Form != nil {
		return d.Form.SessionID
	}
	return ""
}

// The 1.x property shapes below are built here rather than by copying an existing
// type, so the translated event is exactly what subscribe.go and wedge.go decode.

type wire2StatusProps struct {
	SessionID string `json:"sessionID"`
	Status    struct {
		Type    string `json:"type"`
		Attempt int    `json:"attempt,omitempty"`
		// Message is the provider's own words when the runtime named them (a
		// retry's error.message); empty otherwise.
		Message string `json:"message,omitempty"`
	} `json:"status"`
}

type wire2SessionProps struct {
	SessionID string `json:"sessionID"`
}

type wire2ErrorProps struct {
	SessionID string             `json:"sessionID"`
	Error     wireAssistantError `json:"error"`
}

type wire2MessageProps struct {
	SessionID string           `json:"sessionID"`
	Info      wire2MessageInfo `json:"info"`
}

type wire2MessageInfo struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	SessionID string `json:"sessionID"`
	Time      struct {
		Completed int64 `json:"completed"`
	} `json:"time"`
}

type wire2PartProps struct {
	SessionID string         `json:"sessionID"`
	Part      wire2PartShape `json:"part"`
}

type wire2PartShape struct {
	ID        string `json:"id,omitempty"`
	Type      string `json:"type,omitempty"`
	SessionID string `json:"sessionID"`
	MessageID string `json:"messageID,omitempty"`
}

type wire2CreatedProps struct {
	SessionID string `json:"sessionID"`
	ParentID  string `json:"parentID,omitempty"`
}

func wire2StatusEvent(sid, typ string, attempt int, message string) busEvent {
	var p wire2StatusProps
	p.SessionID = sid
	p.Status.Type = typ
	p.Status.Attempt = attempt
	p.Status.Message = message
	return busEvent{Type: "session.status", Properties: wire2Props(p)}
}

// wire2ErrorMessage is the provider's own words from a 2.x error object, or empty
// for an event that carried no error. It is the message a translated retry hands
// the 1.x status, never a reworded one.
func wire2ErrorMessage(e *wire2EventError) string {
	if e == nil {
		return ""
	}
	return e.Message
}

func wire2SessionEvent(typ, sid string) busEvent {
	return busEvent{Type: typ, Properties: wire2Props(wire2SessionProps{SessionID: sid})}
}

// wire2FailureEvent is a 2.x step failure as the 1.x session.error turnFailure
// reads: the runtime's own type as the name, its message as the data message.
// isRetryable is left false — 2.x names a retry with session.retry.scheduled,
// never with a failed step.
func wire2FailureEvent(sid string, e *wire2EventError) busEvent {
	var p wire2ErrorProps
	p.SessionID = sid
	if e != nil {
		p.Error.Name = e.Type
		p.Error.Data.Message = e.Message
	}
	return busEvent{Type: "session.error", Properties: wire2Props(p)}
}

// wire2MessageEvent is a 2.x step announcement as the 1.x message.updated the
// stuck-runtime watch reads: completed 0 opens the assistant message, a non-zero
// value closes it (wedge.go, observe).
func wire2MessageEvent(sid, msgID string, completed int64) busEvent {
	var p wire2MessageProps
	p.SessionID = sid
	p.Info.ID = msgID
	p.Info.Role = "assistant"
	p.Info.SessionID = sid
	p.Info.Time.Completed = completed
	return busEvent{Type: "message.updated", Properties: wire2Props(p)}
}

// wire2PartEvent is a 2.x stream event as the 1.x message.part.updated or
// message.part.delta the record-moved hint reads (statuscache.go). The part's
// type is the 1.x name for what 2.x announced; it is not a step part, so the
// watch leaves its own message as it was.
func wire2PartEvent(typ, evType string, d wire2EventData) busEvent {
	var p wire2PartProps
	p.SessionID = d.SessionID
	p.Part.ID = wire2PartID(d)
	p.Part.Type = wire2PartType(evType)
	p.Part.SessionID = d.SessionID
	p.Part.MessageID = d.AssistantMessageID
	return busEvent{Type: typ, Properties: wire2Props(p)}
}

// wire2CreatedEvent is a 2.x session.created as the 1.x session.created. The
// parent id rides along when 2.x named one, so the feed can learn a sub-task's
// session is its parent's without a record read (subscribe.go, handle).
func wire2CreatedEvent(sid, parentID string) busEvent {
	var p wire2CreatedProps
	p.SessionID = sid
	p.ParentID = parentID
	return busEvent{Type: "session.created", Properties: wire2Props(p)}
}

// wire2Props marshals a translated event's 1.x properties. The shapes above are
// all marshalable, so an error here would be a programming fault; the result is
// nil rather than a panic, and the event is dropped by its missing properties.
func wire2Props(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
