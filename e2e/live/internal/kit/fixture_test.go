package kit

import (
	"encoding/json"
	"strings"
	"testing"
)

func fixtureRecord() string {
	return `{
		"kind": "assistant",
		"role": "assistant",
		"model": "claude-haiku",
		"format": 2,
		"at": "2026-12-22T05:00:00Z",
		"sessionId": "sess-secret-123",
		"conversationId": "conv-secret-456",
		"text": "the secret sauce is here",
		"input": {"command": "rm secret", "path": "/home/op/private"},
		"result": {"status": "ok", "output": "top secret"},
		"tool": {"name": "Bash", "status": "done", "toolId": "t-abc"}
	}`
}

func TestFixtureHidesTextAndIds(t *testing.T) {
	f := NewFixture()
	out, err := f.NormalizeJSON([]byte(fixtureRecord()))
	if err != nil {
		t.Fatalf("NormalizeJSON: %v", err)
	}
	text := string(out)
	for _, secret := range []string{"secret sauce", "sess-secret-123", "conv-secret-456",
		"rm secret", "/home/op/private", "t-abc", "2026-12-22T05:00:00Z"} {
		if strings.Contains(text, secret) {
			t.Fatalf("fixture leaks %q:\n%s", secret, text)
		}
	}
	// Structure is kept.
	for _, keep := range []string{`"kind": "assistant"`, `"model": "claude-haiku"`,
		`"name": "Bash"`, `"status": "done"`, `"format": 2`} {
		if !strings.Contains(text, keep) {
			t.Fatalf("fixture dropped %q:\n%s", keep, text)
		}
	}
}

func TestFixtureTextBecomesLength(t *testing.T) {
	f := NewFixture()
	var v any
	_ = json.Unmarshal([]byte(`{"text":"abcde"}`), &v)
	out := f.Normalize(v).(map[string]any)
	if out["text"] != "<text:5>" {
		t.Fatalf("text = %v", out["text"])
	}
}

func TestFixtureIdentityIsStable(t *testing.T) {
	f := NewFixture()
	doc := map[string]any{
		"a": map[string]any{"id": "x"},
		"b": map[string]any{"id": "x"},
		"c": map[string]any{"id": "y"},
	}
	out := f.Normalize(doc).(map[string]any)
	first := out["a"].(map[string]any)["id"]
	second := out["b"].(map[string]any)["id"]
	third := out["c"].(map[string]any)["id"]
	if first != second {
		t.Fatalf("same id normalised differently: %v vs %v", first, second)
	}
	if first == third {
		t.Fatalf("different ids collapsed: %v", first)
	}
}

func TestFixtureRelativeTime(t *testing.T) {
	f := NewFixture()
	doc := map[string]any{"a": map[string]any{"at": "2026-12-22T05:00:00Z"},
		"b": map[string]any{"at": "2026-12-22T05:00:01.500Z"}}
	out := f.Normalize(doc).(map[string]any)
	if got := out["a"].(map[string]any)["at"]; got != "T+0" {
		t.Fatalf("first at = %v", got)
	}
	if got := out["b"].(map[string]any)["at"]; got != "T+1500" {
		t.Fatalf("second at = %v", got)
	}
}

func TestFixtureDeterministic(t *testing.T) {
	a, _ := NewFixture().NormalizeJSON([]byte(fixtureRecord()))
	b, _ := NewFixture().NormalizeJSON([]byte(fixtureRecord()))
	if string(a) != string(b) {
		t.Fatalf("normalisation is not deterministic:\n%s\n---\n%s", a, b)
	}
}

func TestFixtureGuard(t *testing.T) {
	f := NewFixture()
	out, _ := f.NormalizeJSON([]byte(fixtureRecord()))
	if leak := FixtureGuard(decode(t, out), "the-secret"); leak != "" {
		t.Fatalf("guard found a false positive: %q", leak)
	}
	// A secret smuggled through a kept field is still caught.
	if leak := FixtureGuard(map[string]any{"name": "claude-haiku"}, "claude-haiku"); leak == "" {
		t.Fatalf("guard missed a real leak")
	}
}

func TestFixtureFilename(t *testing.T) {
	if got := FixtureFilename("claude-code", "2.0.1", "record"); got != "claude-code-2.0.1.record.json" {
		t.Fatalf("filename = %q", got)
	}
	if got := FixtureFilename("../../evil", "", "record"); strings.ContainsAny(got, `/\`) {
		t.Fatalf("filename escaped its directory: %q", got)
	}
}

func decode(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return v
}

// muster #738: a record entry's sender names who sent it; a fixture keeps only
// its kind.
func TestFixture_ASenderKeepsItsKindAndNoName(t *testing.T) {
	out, err := NewFixture().NormalizeJSON([]byte(`{"messages":[{"kind":"text","labelLine":"[from: Ada · s-1 · box]",` +
		`"sender":{"kind":"person","name":"Ada Lovelace","machine":"box","session":"s-1","person":"u-1","claimsRelay":true}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"Ada", "Lovelace", "box", "s-1", "u-1"} {
		if strings.Contains(string(out), secret) {
			t.Errorf("fixture keeps %q: %s", secret, out)
		}
	}
	if !strings.Contains(string(out), `"kind": "person"`) {
		t.Errorf("fixture lost the sender's kind: %s", out)
	}
}
