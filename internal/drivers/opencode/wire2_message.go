package opencode

import (
	"encoding/json"
	"strconv"
	"strings"
)

// Reading a session's messages from the 2.x wire (muster #699, docs/adr/575).
//
// Every reader in this package — the record (record.go, recordclassify.go), the
// turns (turns.go), the usage (usage.go) and the media read (recordmedia.go) —
// decodes the 1.x message list: an array, OLDEST first, of `{info, parts}`, where
// an `info` carries the runtime's own facts (id, role, modelID, providerID, agent,
// cost, tokens, time, error) and a `parts` carries the conversation (text,
// reasoning, tool calls). opencode 2.x answers a different shape: an object
// `{cursor, data:[…]}` whose `data` is NEWEST first, and whose entries are typed
// messages — `idle`, `assistant {content:[…]}` and `user {text}` — rather than the
// `{info, parts}` envelope. Rather than fork every reader, this file is the one
// translation at the exchange seam (client.go), so the readers keep the shape they
// were written against.
//
// # The list is read whole
//
// The readers take a short answer — `len(raw) < window` — to mean "this is the
// whole record" and stop widening (turns.go, record.go, usage.go). A 2.x `limit`
// would page the list from the tail, and the translator drops `idle` messages
// (below), so a paged answer would look short and older turns would be lost
// silently. So the request for a message list DROPS the caller's `limit` and reads
// the whole list in one answer, and the translator applies the 1.x tail semantics
// itself: it keeps the LAST `limit` messages, and the whole list when the caller
// asked for none. `len(raw)` is then the whole record's length (up to the window),
// which is what the readers' widening needs. Whether 2.x returns the whole record
// in one answer without a `limit` is not measured here (docs/adr/575); the gated
// integration test `TestWire2Message_LongHistoryIsReadWhole_OnARealServer` is where
// a real 2.x server answers it, and a page cap there means the seam must be taught
// to follow the cursor, a change this file cannot make (one request, one answer).
//
// # `idle` is dropped
//
// 2.x appends an `idle` marker — `{type:"idle", outcome}` — as the NEWEST message
// of a session whose turn has ended. The 1.x list has no such message: the newest
// entry after a turn is the assistant reply itself (with its error, if the turn
// failed). The readers depend on that. state.go's turnVerdict and resume.go's
// interruptedTurn read `?limit=1` and take the single newest message, requiring
// `info.role == "assistant"`; an `idle` marker there is a message with no role, so
// the failure would go unseen and a finished turn could read as interrupted. So
// the marker is dropped, and the assistant message that carries the outcome (2.x
// stamps the same error on it — failed-turn.json, abort.json) is the newest entry
// the readers see.
//
// # The subagent record
//
// A sub-task on 1.x is a `task` tool call whose `state.metadata.sessionId` names
// the child session (recordchild.go reads it, and the child's own parentID is
// checked before anything is read). 2.x records the same metadata, so the call
// passes it through unchanged and the record's child-walk works as it does on 1.x.
// What differs is when the call ends: 2.x runs the sub-task in the background, so
// the parent's call can be stamped completed before the child has answered, and
// the child reports its result to the parent as a `<background-result
// kind="subagent">` message (docs/adr/575). A `task` call is therefore held
// `running` until that result message is present, and completed with the result
// when it is. This part of the wire is NOT measured — the probe's stub does not
// start a subagent (docs/adr/575) — so the marker's exact shape is an assumption,
// named in one place below, and the fixture testdata/v2/subagent.json is synthetic
// rather than a recording. Everything else here is over the recorded wire.

// The assumed shape of a sub-task's result message. It is a message of the parent
// whose text carries a `<background-result kind="subagent">` element, and the child
// session id it names is the link back to the call. This is the one unmeasured
// shape in this file (docs/adr/575): a real server's exact attributes are unknown,
// so the id is read as the first `ses_…` token of the opening tag, whichever
// attribute holds it, and a message that does not carry the marker is not one.
const (
	wire2BackgroundResultOpen = "<background-result"
	wire2BackgroundResultEnd  = "</background-result>"
	wire2SubagentKind         = `kind="subagent"`
)

// The message routes this part owns: a session's message list, and one message
// under it (the record media read). Each is registered here so #697–#702 never
// touch this file.
func init() {
	registerWire2Route("GET", "/session/:id/message", wire2Route{
		toRequest:    wire2MessageListRequest,
		fromResponse: wire2MessageListRoute,
	})
	registerWire2Route("GET", "/session/:id/message/:id", wire2Route{
		toRequest:    wire2MessageRequest,
		fromResponse: wire2MessageRoute,
	})
}

// wire2MessageListRequest moves a message-list read under /api and DROPS the
// caller's `limit`, so 2.x cannot page the list: the whole record is read and the
// 1.x tail is taken in the translator (see the file comment). Any other query the
// caller set is kept.
func wire2MessageListRequest(method, path string, body any) (string, any) {
	p, q := splitPath(path)
	q.Del("limit")
	return "/api" + p + querySuffix(q), body
}

// wire2MessageRequest moves a single-message read under /api, its message id kept.
func wire2MessageRequest(method, path string, body any) (string, any) {
	p, _ := splitPath(path)
	return "/api" + p, body
}

// wire2MessageListRoute is a 2.x message list mapped to the 1.x list: unwrapped,
// translated, idle dropped, oldest-first, and cut to the caller's tail.
func wire2MessageListRoute(path string, raw []byte) ([]byte, error) {
	return wire2MessageListReply(raw, wire2MessageLimit(path))
}

// wire2MessageRoute is one 2.x message mapped to the 1.x `{info, parts}` shape.
// A message with no 1.x counterpart — an `idle` marker, or a sub-task's result
// message — is answered as JSON `null`, which the caller's classifier reads as
// nothing to serve.
func wire2MessageRoute(path string, raw []byte) ([]byte, error) {
	body := wire2Unwrap(raw)
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return body, nil
	}
	out, ok := wire2MessageToWire1(m, nil)
	if !ok {
		return []byte("null"), nil
	}
	return json.Marshal(out)
}

// wire2MessageLimit is the tail the caller asked for, 0 for the whole record. A
// `limit` that is not a positive number is read as none, the same "the caller
// said nothing usable" the readers' own widening handles.
func wire2MessageLimit(path string) int {
	_, q := splitPath(path)
	v := q.Get("limit")
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// wire2MessageListReply maps a 2.x message list to the 1.x list. A body that is
// not an array is handed back as it was unwrapped, so the caller's decode fails
// honestly rather than over a guessed shape.
func wire2MessageListReply(raw []byte, limit int) ([]byte, error) {
	body := wire2Unwrap(raw)
	var list []map[string]any
	if err := json.Unmarshal(body, &list); err != nil {
		return body, nil
	}
	// The sub-task results, read first, so a call in the list can be completed by
	// a result message that sits anywhere in it (the child's report arrives after
	// the call, which in 2.x's newest-first order is BEFORE it).
	results := wire2SubagentResults(list)

	out := make([]map[string]any, 0, len(list))
	for _, m := range list {
		if t, ok := wire2MessageToWire1(m, results); ok {
			out = append(out, t)
		}
	}
	// 2.x is newest-first; the 1.x record is oldest-first.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	// The 1.x tail: the last `limit` messages, or the whole list when none was asked.
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return json.Marshal(out)
}

// wire2MessageToWire1 maps one 2.x message to the 1.x `{info, parts}` envelope,
// and reports false for one with no 1.x counterpart: an `idle` marker, and the
// message a backgrounded sub-task reports back as (wire2IsSubagentResult).
// results completes a sub-task call whose child's result message is present.
func wire2MessageToWire1(m map[string]any, results map[string]string) (map[string]any, bool) {
	if wire2IsSubagentResult(m) {
		// 2.x injects a child's result into its parent as this message; 1.x has no
		// such message — the result is the `task` call's output (wire2TaskState).
		// Kept, it would grow the parent's record a spurious user turn.
		return nil, false
	}
	switch typ, _ := m["type"].(string); typ {
	case "assistant":
		return wire2AssistantMessage(m, results), true
	case "user":
		return wire2UserMessage(m), true
	}
	return nil, false
}

// wire2AssistantMessage maps one 2.x assistant message. It reads only the fields
// the driver's readers decode, and leaves a field it does not recognise unknown —
// it is not copied, and nothing is put in its place.
func wire2AssistantMessage(m map[string]any, results map[string]string) map[string]any {
	info := map[string]any{"id": m["id"], "role": "assistant"}
	if t, ok := m["time"].(map[string]any); ok {
		info["time"] = map[string]any{"created": t["created"], "completed": t["completed"]}
	}
	for _, k := range []string{"agent", "cost", "tokens"} {
		if v, ok := m[k]; ok {
			info[k] = v
		}
	}
	// modelID is what makes an assistant message admissible at all (record.go's
	// allow-list requires it); 2.x keeps it under `model`.
	if mod, ok := m["model"].(map[string]any); ok {
		if v, ok := mod["id"]; ok {
			info["modelID"] = v
		}
		if v, ok := mod["providerID"]; ok {
			info["providerID"] = v
		}
	}
	if e, ok := m["error"]; ok && e != nil {
		info["error"] = wire2AssistantError(e)
	}
	return map[string]any{"info": info, "parts": wire2AssistantParts(m["content"], results)}
}

// wire2UserMessage maps one 2.x user message: its text is its one part, so the
// record's user entries read as they do on 1.x.
func wire2UserMessage(m map[string]any) map[string]any {
	info := map[string]any{"id": m["id"], "role": "user"}
	if t, ok := m["time"].(map[string]any); ok {
		info["time"] = map[string]any{"created": t["created"]}
	}
	parts := []map[string]any{}
	if text, _ := m["text"].(string); text != "" {
		parts = append(parts, map[string]any{"type": "text", "text": text})
	}
	return map[string]any{"info": info, "parts": parts}
}

// wire2AssistantError maps a 2.x error — `{message, status, type, response}` — to
// the 1.x `{name, data:{message}}` the readers decode. isRetryable is left unset:
// 2.x does not claim it here, and the driver reads absence as "not claimed", which
// is the honest answer.
func wire2AssistantError(e any) map[string]any {
	m, _ := e.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	out := map[string]any{"data": map[string]any{}}
	if v, ok := m["type"]; ok {
		out["name"] = v
	}
	if v, ok := m["message"]; ok {
		out["data"].(map[string]any)["message"] = v
	}
	return out
}

// wire2AssistantParts maps the 2.x `content` array to 1.x parts. A content item
// of a type this translator does not know contributes nothing, never a guess.
func wire2AssistantParts(content any, results map[string]string) []map[string]any {
	items, _ := content.([]any)
	parts := make([]map[string]any, 0, len(items))
	for _, it := range items {
		item, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if p, ok := wire2ContentToWire1(item, results); ok {
			parts = append(parts, p)
		}
	}
	return parts
}

// wire2ContentToWire1 maps one 2.x content item: text and reasoning carry their
// text, a tool call carries its call, and anything else is left out.
func wire2ContentToWire1(item map[string]any, results map[string]string) (map[string]any, bool) {
	switch typ, _ := item["type"].(string); typ {
	case "text":
		text, _ := item["text"].(string)
		return map[string]any{"type": "text", "text": text}, true
	case "reasoning":
		text, _ := item["text"].(string)
		return map[string]any{"type": "reasoning", "text": text}, true
	case "tool":
		return wire2ToolToWire1(item, results), true
	}
	return nil, false
}

// wire2ToolToWire1 maps one 2.x tool content item to the 1.x tool part. 2.x keeps
// the call's status, input and metadata under `state`, its result as a list of
// text pieces under `state.content`, and the call's own clock on the ITEM (not
// under `state` as 1.x does) — each is put where the 1.x reader looks for it.
func wire2ToolToWire1(item map[string]any, results map[string]string) map[string]any {
	state, _ := item["state"].(map[string]any)
	status, _ := state["status"].(string)
	name, _ := item["name"].(string)

	out := map[string]any{"status": status}
	if v, ok := state["input"]; ok {
		out["input"] = v
	}
	if meta, ok := state["metadata"].(map[string]any); ok {
		out["metadata"] = meta
	}
	if t, ok := item["time"].(map[string]any); ok {
		st := map[string]any{}
		if v, ok := t["created"]; ok {
			st["start"] = v
		}
		if v, ok := t["completed"]; ok {
			st["end"] = v
		}
		out["time"] = st
	}

	// The result text: 2.x streams it as text pieces under `state.content`, which
	// 1.x keeps as one string.
	text := wire2ContentText(state["content"])

	if name == "task" {
		wire2TaskState(out, state, text, status, results)
	} else {
		switch status {
		case "completed":
			out["output"] = text
		case "error":
			out["error"] = wire2ErrorText(state)
		}
	}

	return map[string]any{
		"type":   "tool",
		"callID": item["id"],
		"tool":   name,
		"state":  out,
	}
}

// wire2TaskState decides a sub-task call's 1.x state. 2.x runs the sub-task in the
// background, so a call that already names its child may be stamped completed
// before the child has answered: a completed call with no output of its own is held
// `running` until the child's result message is in the list (wire2SubagentResults),
// and completed with that result when it is. A call 2.x completed WITH its own
// output — the sub-task not backgrounded — is taken as completed. An error is an
// error either way, and any other status is held running rather than guessed.
func wire2TaskState(out, state map[string]any, text, status string, results map[string]string) {
	child := wire2TaskChild(state)
	switch status {
	case "error":
		out["error"] = wire2ErrorText(state)
	case "pending":
		// The call has no input yet; it is not a call until the runtime writes one.
	case "completed":
		// The sub-task ran in the foreground, or its result has already come back:
		// 2.x's own output, else the child's report. A completed call with neither
		// is a background sub-task still running — held running, never a guess at
		// an outcome that has not arrived.
		switch {
		case text != "":
			out["output"] = text
		case child != "" && results[child] != "":
			out["output"] = results[child]
		default:
			out["status"] = "running"
		}
	default:
		// running, or a status this translator does not know: held running.
		out["status"] = "running"
	}
}

// wire2TaskChild is the session a `task` call started, from the metadata 2.x keeps
// where 1.x does. Empty when the call names none.
func wire2TaskChild(state map[string]any) string {
	meta, _ := state["metadata"].(map[string]any)
	if meta == nil {
		return ""
	}
	for _, k := range []string{"sessionId", "sessionID"} {
		if v, ok := meta[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// wire2ErrorText is a failed call's own words: a 2.x `state.error`, a string or an
// object with a message, else the text the runtime put under `state.content`.
func wire2ErrorText(state map[string]any) string {
	switch e := state["error"].(type) {
	case string:
		return e
	case map[string]any:
		if s, ok := e["message"].(string); ok {
			return s
		}
	}
	return wire2ContentText(state["content"])
}

// wire2ContentText joins a 2.x content list's text pieces. The pieces are the
// runtime's own streamed deltas, already contiguous, so they are concatenated with
// nothing between them.
func wire2ContentText(content any) string {
	items, _ := content.([]any)
	var b strings.Builder
	for _, it := range items {
		if item, ok := it.(map[string]any); ok {
			if t, ok := item["text"].(string); ok {
				b.WriteString(t)
			}
		}
	}
	return b.String()
}

// wire2SubagentResults reads the sub-task result messages out of a parent's list,
// keyed by the child session id each names (wire2ParseBackgroundResult). It is
// what lets a backgrounded `task` call in the same list be shown completed rather
// than running forever.
func wire2SubagentResults(list []map[string]any) map[string]string {
	var out map[string]string
	for _, m := range list {
		if !wire2IsSubagentResult(m) {
			continue
		}
		child, body := wire2ParseBackgroundResult(wire2MessageText(m))
		if child == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[child] = body
	}
	return out
}

// wire2IsSubagentResult reports whether m is the message a backgrounded sub-task
// reports back as — the `<background-result kind="subagent">` element 2.x puts
// into the parent (docs/adr/575, the subtask row; the shape is assumed, not
// measured). 1.x has no message for it: the child's result is the `task` call's
// output, so this message is folded into that call (wire2TaskState) and dropped.
func wire2IsSubagentResult(m map[string]any) bool {
	text := wire2MessageText(m)
	return strings.Contains(text, wire2BackgroundResultOpen) && strings.Contains(text, wire2SubagentKind)
}

// wire2MessageText is a message's own text: a user message's `text`, else the
// text pieces of an assistant message's content.
func wire2MessageText(m map[string]any) string {
	if t, ok := m["text"].(string); ok && t != "" {
		return t
	}
	return wire2ContentText(m["content"])
}

// wire2ParseBackgroundResult reads the child session id and the result text out of
// a `<background-result kind="subagent">` element. The id is the first `ses_…`
// token of the opening tag — the assumed shape (see the const block) does not fix
// the attribute's name, so the id is taken wherever it sits. body is what lies
// between the opening tag and its close, trimmed; an element with no close takes
// the rest of the text.
func wire2ParseBackgroundResult(text string) (child, body string) {
	i := strings.Index(text, wire2BackgroundResultOpen)
	if i < 0 {
		return "", ""
	}
	open := text[i:]
	gt := strings.IndexByte(open, '>')
	if gt < 0 {
		return "", ""
	}
	child = wire2FirstSessionID(open[:gt])
	rest := open[gt+1:]
	if end := strings.Index(rest, wire2BackgroundResultEnd); end >= 0 {
		rest = rest[:end]
	}
	return child, strings.TrimSpace(rest)
}

// wire2FirstSessionID is the first `ses_…` token in s, empty when there is none.
func wire2FirstSessionID(s string) string {
	for _, f := range strings.FieldsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_')
	}) {
		if strings.HasPrefix(f, "ses_") {
			return f
		}
	}
	return ""
}
