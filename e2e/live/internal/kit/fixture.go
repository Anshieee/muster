package kit

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Fixture turns a session's record and turns into a shape-only document that
// can leave the machine: every text, id and timestamp is replaced, while the
// structure a reader needs to see (kinds, roles, tool names, statuses, model,
// format) is kept. It is deterministic, so two runs of the same transcript
// normalise equal.
type Fixture struct {
	ids      map[string]string
	timeBase time.Time
	haveBase bool
	counters map[string]int
}

// NewFixture returns a normaliser with an empty identity table.
func NewFixture() *Fixture {
	return &Fixture{ids: map[string]string{}, counters: map[string]int{}}
}

// Normalize walks a decoded JSON value (object, array, string, number, bool or
// nil) and returns its shape-only copy.
func (f *Fixture) Normalize(v any) any { return f.walk(v, "s") }

// NormalizeJSON decodes JSON and normalises it, returning the marshalled
// shape-only document.
func (f *Fixture) NormalizeJSON(raw []byte) ([]byte, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("fixture: decode: %w", err)
	}
	out, err := json.MarshalIndent(f.Normalize(v), "", "  ")
	if err != nil {
		return nil, fmt.Errorf("fixture: encode: %w", err)
	}
	return out, nil
}

func (f *Fixture) walk(v any, ctx string) any {
	switch t := v.(type) {
	case map[string]any:
		return f.object(t, ctx)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = f.walk(e, ctx)
		}
		return out
	case string:
		// A bare string outside a known key carries no shape; hide it.
		return fakeText(t)
	case float64:
		return float64(0)
	case bool, nil:
		return t
	default:
		return "<field>"
	}
}

// object normalises an object's keys by name. An unknown key keeps its shape
// when its value is a container (so structure survives) and is hidden when it
// is a scalar.
func (f *Fixture) object(m map[string]any, ctx string) map[string]any {
	out := make(map[string]any, len(m))
	for _, key := range SortedKeys(m) {
		val := m[key]
		if strings.Contains(key, "/") {
			out["<key>"] = f.walk(val, ctx)
			continue
		}
		switch key {
		case "text", "reasoning", "summary":
			out[key] = fakeTextOf(val)
		case "at":
			out[key] = f.relativeTime(val)
		case "input", "result":
			out[key] = f.toolValue(val)
		case "id", "sessionId", "conversationId":
			out[key] = f.identity(ctx, val)
		case "next", "prev", "cursor", "since":
			out[key] = f.identity("c", val)
		case "toolId":
			out[key] = f.identity("t", val)
		case "tool":
			out[key] = f.walk(val, "t")
		case "error":
			out[key] = val
		case "sender":
			// Who sent an entry names a principal, a session or a person
			// (muster #738): its kind is shape, its name is not.
			shaped := f.walk(val, ctx)
			if s, ok := shaped.(map[string]any); ok {
				if _, named := s["name"]; named {
					s["name"] = "<field>"
				}
			}
			out[key] = shaped
		case "kind", "role", "model", "format", "truncated", "status", "name", "type":
			out[key] = val
		default:
			switch val.(type) {
			case map[string]any, []any:
				out[key] = f.walk(val, ctx)
			default:
				out[key] = "<field>"
			}
		}
	}
	return out
}

// toolValue hides every string inside a tool's input or result while keeping
// the key set, the numbers (zeroed) and the booleans.
func (f *Fixture) toolValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for _, k := range SortedKeys(t) {
			out[k] = f.toolValue(t[k])
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = f.toolValue(e)
		}
		return out
	case string:
		return fakeText(t)
	case float64:
		return float64(0)
	case bool, nil:
		return t
	default:
		return "<field>"
	}
}

// identity maps a value to a stable placeholder like `s1` or `t2`, assigned in
// order of first appearance per prefix.
func (f *Fixture) identity(prefix string, v any) any {
	s, ok := v.(string)
	if !ok || s == "" {
		return v
	}
	if mapped, ok := f.ids[s]; ok {
		return mapped
	}
	f.counters[prefix]++
	mapped := fmt.Sprintf("%s%d", prefix, f.counters[prefix])
	f.ids[s] = mapped
	return mapped
}

// relativeTime turns an RFC3339 instant into `T+<ms>` from the first instant
// seen, so the ordering survives but the wall clock does not.
func (f *Fixture) relativeTime(v any) any {
	s, ok := v.(string)
	if !ok {
		return "T+?"
	}
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return "T+?"
	}
	if !f.haveBase {
		f.timeBase = at
		f.haveBase = true
	}
	ms := at.Sub(f.timeBase).Milliseconds()
	return fmt.Sprintf("T+%d", ms)
}

func fakeTextOf(v any) string {
	s, ok := v.(string)
	if !ok {
		return "<text:0>"
	}
	return fakeText(s)
}

// fakeText renders a string as its length, never its content.
func fakeText(s string) string {
	return fmt.Sprintf("<text:%d>", len([]rune(s)))
}

// FixtureFilename is the report-relative name of a fixture: the runtime and
// version, with anything that could escape the directory replaced.
func FixtureFilename(runtime, version, kind string) string {
	r := safeSegment(runtime)
	v := safeSegment(version)
	if v == "" {
		v = "unknown"
	}
	return fmt.Sprintf("%s-%s.%s.json", r, v, safeSegment(kind))
}

func safeSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unknown"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" || out == ".." {
		return "unknown"
	}
	return out
}

// FixtureGuard returns the first secret found in a normalised document's JSON,
// or "" when it holds none. Every fixture passes through it before it is
// written: a leaked secret in an attachment is the failure mode this whole
// normaliser exists to prevent.
func FixtureGuard(out any, secrets ...string) string {
	raw, err := json.Marshal(out)
	if err != nil {
		return "unmarshalable output"
	}
	text := string(raw)
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			return s
		}
	}
	return ""
}

// SortedKeys is a small helper the report uses to render maps deterministically.
func SortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
