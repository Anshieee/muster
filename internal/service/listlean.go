package service

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// # The lean list (muster #574)
//
// A client that draws a list of sessions does not read the prose a row carries
// to justify its state, and does not run the argv a row carries to attach a
// terminal to it. Measured on a live list, those two were the weight of the
// answer: the `evidence` sentences (one in the state, one in each record a row
// holds about a pin, an identity, a delivery lane, …) and `attach`, which
// repeats two argv arrays per session.
//
// GET /v1/sessions?detail=summary answers the same rows without them. It is
// opt-in rather than the default because a client that reads `evidence` or
// `attach` out of the list today would silently lose them; the single-session
// read keeps the whole record either way.
//
// # detail=list (muster #608)
//
// `list` leaves out what `summary` does and `state.usage.lastTurn` too, so the
// usage block is a row's totals and context. It is a value of its own because
// `summary` has shipped promising every other field: a caller that attributes
// spend to turns reads that block there, and an absent `lastTurn` already means
// "no turn has completed", so removing it would lose figures silently.
//
// The block is dropped by PATH. `state.lastTurn` (how the last turn ended) has
// the same key and stays, so it must never join leanDropAnywhere.
//
// # Why it is applied to the encoded body
//
// `evidence` is a plain string in a dozen records, each of which refuses to
// encode when it is empty (an empty evidence is an incoherent record, §5.7), and
// none of them is the place to learn that one caller wants it gone. So the
// answer is encoded exactly as before and the projection is applied to the
// JSON, which keeps the full record's types the only authority on what a row
// is. The projection leaves every other key, and its value, untouched; only
// the order of an item's keys changes (alphabetical), which JSON does not
// promise anyone.

// listDetail is how much of each row a list answer carries.
type listDetail string

const (
	// DetailFull is every field of every row. The default.
	DetailFull listDetail = ""
	// DetailSummary leaves out the prose and the attach argv; see leanDropItem
	// and leanDropAnywhere.
	DetailSummary listDetail = "summary"
	// DetailList is DetailSummary without the last turn's spend figures
	// (leanDropLastTurnUsage).
	DetailList listDetail = "list"
)

// ParseListDetail reads the `detail` query parameter. An unknown value is an
// error rather than a silent full answer: a caller that asked for the lean
// list and was handed the heavy one would not notice until it was paying for it.
func ParseListDetail(raw string) (listDetail, error) {
	switch listDetail(raw) {
	case DetailFull, "full":
		return DetailFull, nil
	case DetailSummary:
		return DetailSummary, nil
	case DetailList:
		return DetailList, nil
	}
	return DetailFull, fmt.Errorf("detail must be 'summary', 'list' or 'full'")
}

// leanDropItem names the keys a lean shape leaves out of each item itself.
var leanDropItem = map[string]bool{"attach": true}

// leanDropAnywhere names the keys a lean shape leaves out wherever they occur
// in an item, except inside the caller's own `labels`, whose keys are the
// caller's and not ours.
var leanDropAnywhere = map[string]bool{"evidence": true}

// leanBody applies a lean detail level (not DetailFull) to an encoded
// Collection[Session]. Everything that is not an item (sources, complete, feed)
// is passed through byte for byte.
func leanBody(body []byte, detail listDetail) ([]byte, error) {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, err
	}
	raw, ok := env["items"]
	if !ok {
		return body, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	for i, it := range items {
		dec := json.NewDecoder(bytes.NewReader(it))
		dec.UseNumber() // a figure is not turned into a float and back
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			return nil, err
		}
		for k := range leanDropItem {
			delete(m, k)
		}
		leanStrip(m)
		if detail == DetailList {
			leanDropLastTurnUsage(m)
		}
		out, err := marshalNoEscape(m)
		if err != nil {
			return nil, err
		}
		items[i] = out
	}
	out, err := marshalNoEscape(items)
	if err != nil {
		return nil, err
	}
	env["items"] = out
	return marshalNoEscape(env)
}

// leanDropLastTurnUsage removes state.usage.lastTurn from one item. It creates
// neither object: a row with no usage gains none.
func leanDropLastTurnUsage(item map[string]any) {
	state, _ := item["state"].(map[string]any)
	if usage, ok := state["usage"].(map[string]any); ok {
		delete(usage, "lastTurn")
	}
}

// leanStrip removes leanDropAnywhere keys from every object under v.
func leanStrip(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			switch {
			case leanDropAnywhere[k]:
				delete(x, k)
			case k == "labels":
				// the caller's keys; a label named "evidence" is theirs
			default:
				leanStrip(child)
			}
		}
	case []any:
		for _, child := range x {
			leanStrip(child)
		}
	}
}

// marshalNoEscape encodes v as one line, with no trailing newline and without
// HTML escaping, so a path or an argv is not made longer than it was.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
