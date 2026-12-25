package tmux

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// What the runtime answers a switch command (muster #775). The entries below are
// synthetic copies of the shapes measured on the runtime: see switchanswer.go.

// appliedEntries is a command the runtime applied: two "user" entries, the
// answer naming the command entry as its parent.
func appliedEntries(name, value string) []map[string]any {
	said := map[string]string{"model": "Set model to `Synthetic`", "effort": "Set effort level to " + value}[name]
	return []map[string]any{
		{"type": "user", "uuid": "cmd-" + value, "message": map[string]any{"role": "user",
			"content": "<command-name>/" + name + "</command-name>\n<command-message>" + name +
				"</command-message>\n<command-args>" + value + "</command-args>"}},
		{"type": "user", "uuid": "out-" + value, "parentUuid": "cmd-" + value, "message": map[string]any{"role": "user",
			"content": "<local-command-stdout>" + said + " and saved as your default</local-command-stdout>"}},
	}
}

// declinedEntries is a command a person said no to: two "system" entries.
func declinedEntries(name, value string) []map[string]any {
	echo, result := localCommandEcho(name, value), localCommandResult(name, value)
	echo["uuid"] = "cmd-" + value
	result["uuid"], result["parentUuid"] = "out-"+value, "cmd-"+value
	result["content"] = "<local-command-stdout>Kept model as `Synthetic`</local-command-stdout>"
	return []map[string]any{echo, result}
}

func recordApplied(recordOnSubmit func(map[string]any), name, value string) {
	for _, e := range appliedEntries(name, value) {
		recordOnSubmit(e)
	}
}

func appendEntries(t *testing.T, path string, at time.Time, entries []map[string]any) {
	t.Helper()
	for _, e := range entries {
		e["timestamp"] = at.Format(time.RFC3339Nano)
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		appendLine(t, path, string(raw))
	}
}

func TestSwitchDeclinedInsideTheCallIsNotRecorded(t *testing.T) {
	d, _, ref, recordOnSubmit := transcriptSession(t)
	d.buildsClaudeArgv = true
	for _, e := range declinedEntries("model", "sonnet") {
		recordOnSubmit(e)
	}

	got, err := d.SwitchModel(switchCtx(t), testCaller, ref, "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	if got.SwitchedRun != nil || got.TypedSwitch != nil || got.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("receipt = %s (%s), run %v, typed %+v: a declined switch is neither recorded nor waited on",
			got.Outcome, got.Reason, got.SwitchedRun, got.TypedSwitch)
	}
}

// switchDialog is the runtime's own question, as it draws it after a turn.
const switchDialog = `
  Switch model?
  Your next response will be slower and use more tokens
  This conversation is cached for the current model. Switching to Sonnet means the full history gets re-read.
  ❯ 1. Yes, switch to Sonnet
    2. No, go back
  enter to confirm · esc to cancel
`

func TestSwitchThatOpensAPromptIsSettledByTheAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		answer []map[string]any
		want   driver.SwitchVerdict
	}{
		"accepted": {appliedEntries("model", "sonnet"), driver.SwitchApplied},
		"declined": {declinedEntries("model", "sonnet"), driver.SwitchNotApplied},
	} {
		t.Run(name, func(t *testing.T) {
			d, f, ref, _ := transcriptSession(t)
			d.buildsClaudeArgv = true
			run := d.run
			d.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				out, err := run(ctx, name, args...)
				if isSubmitKeystroke(args) {
					f.mu.Lock()
					f.captures["%1"] = switchDialog
					f.mu.Unlock()
				}
				return out, err
			}

			got, err := d.SwitchModel(switchCtx(t), testCaller, ref, "sonnet")
			if err != nil {
				t.Fatal(err)
			}
			if got.Outcome != fleet.OutcomeUnknown || !strings.Contains(got.Reason, "left for a person") {
				t.Fatalf("receipt = %s (%s), want unknown with the prompt left for a person", got.Outcome, got.Reason)
			}
			p := got.TypedSwitch
			if got.SwitchedRun != nil || p == nil || p.Record == "" || p.StartedAt.Unix() != 1785600000 {
				t.Fatalf("SwitchedRun %v, TypedSwitch %+v: want nothing confirmed and the command kept", got.SwitchedRun, p)
			}

			v, waiting := d.SettleSwitch(context.Background(), *p, "", "")
			if v != driver.SwitchUndecided {
				t.Fatalf("with the prompt still open the verdict is %v, want undecided", v)
			}
			appendEntries(t, p.Record, time.Now(), tc.answer)
			if v, _ := d.SettleSwitch(context.Background(), waiting, "", ""); v != tc.want {
				t.Fatalf("after the answer the verdict is %v, want %v", v, tc.want)
			}
		})
	}
}

// Before the first turn the runtime has written no record: the command is kept
// with the place the record will appear, and read from its start.
func TestSwitchBeforeTheRecordExistsIsSettledFromIt(t *testing.T) {
	r := newLinkRig(t)
	r.d.buildsClaudeArgv = true
	r.onSubmit = func(string) {}

	got, err := r.d.SwitchModel(switchCtx(t), testCaller, r.ref, "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	p := got.TypedSwitch
	if got.SwitchedRun != nil || p == nil || p.Record != r.path() || p.Offset != 0 {
		t.Fatalf("SwitchedRun %v, TypedSwitch %+v: want the command kept for %s", got.SwitchedRun, p, r.path())
	}
	if v, _ := r.d.SettleSwitch(context.Background(), *p, "", ""); v != driver.SwitchUndecided {
		t.Fatalf("with no record yet the verdict is %v, want undecided", v)
	}
	if err := os.MkdirAll(filepath.Dir(r.path()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.path(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	appendEntries(t, r.path(), time.Now(), appliedEntries("model", "sonnet"))
	if v, _ := r.d.SettleSwitch(context.Background(), *p, "", ""); v != driver.SwitchApplied {
		t.Fatalf("verdict = %v, want applied", v)
	}
}

// A command whose record could not be named at all is read from the conversation
// the service knows the session to be in.
func TestSettleSwitchUsesTheSessionsConversationWhenNoRecordWasNamed(t *testing.T) {
	root := t.TempDir()
	d := New("testbox", WithRecordRoot(root))
	typedAt := time.Now().Truncate(time.Millisecond)
	p := fleet.TypedSwitch{Kind: "effort", Value: "high", TypedAt: typedAt}
	dir := filepath.Join(root, recordDirFor("/work/alpha"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "conv-1.jsonl")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	appendEntries(t, path, typedAt, appliedEntries("effort", "high"))

	if v, _ := d.SettleSwitch(context.Background(), p, "/work/alpha", ""); v != driver.SwitchUndecided {
		t.Fatalf("with no conversation the verdict is %v", v)
	}
	v, got := d.SettleSwitch(context.Background(), p, "/work/alpha", "conv-1")
	if v != driver.SwitchApplied || got.Record != path {
		t.Fatalf("verdict %v, record %q, want applied from %q", v, got.Record, path)
	}
}

func TestReadSwitchAnswer(t *testing.T) {
	typedAt := time.Now().Truncate(time.Millisecond)
	p := fleet.TypedSwitch{Kind: "model", Value: "sonnet", TypedAt: typedAt}
	record := func(t *testing.T, at time.Time, entries ...map[string]any) string {
		path := filepath.Join(t.TempDir(), "r.jsonl")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		appendEntries(t, path, at, entries)
		return path
	}
	applied := appliedEntries("model", "sonnet")
	orphan := appliedEntries("model", "sonnet")
	orphan[1]["parentUuid"] = "something-else"
	quoted := appliedEntries("model", "sonnet")
	quoted[0]["promptSource"], quoted[1]["promptSource"] = "typed", "typed"
	reworded := appliedEntries("model", "sonnet")
	reworded[1]["message"] = map[string]any{"content": "<local-command-stdout>Model is now x</local-command-stdout>"}

	for name, tc := range map[string]struct {
		at      time.Time
		entries []map[string]any
		want    driver.SwitchVerdict
		known   bool
	}{
		"applied":                        {typedAt, applied, driver.SwitchApplied, true},
		"declined":                       {typedAt, declinedEntries("model", "sonnet"), driver.SwitchNotApplied, true},
		"written before it was typed":    {typedAt.Add(-time.Second), appliedEntries("model", "sonnet"), driver.SwitchUndecided, false},
		"another value":                  {typedAt, appliedEntries("model", "opus"), driver.SwitchUndecided, false},
		"another kind":                   {typedAt, appliedEntries("effort", "sonnet"), driver.SwitchUndecided, false},
		"an answer to something else":    {typedAt, orphan, driver.SwitchUndecided, false},
		"a message that quotes it":       {typedAt, quoted, driver.SwitchUndecided, false},
		"the command alone":              {typedAt, appliedEntries("model", "sonnet")[:1], driver.SwitchUndecided, false},
		"words this does not know":       {typedAt, reworded, driver.SwitchNotApplied, false},
		"after a long unrelated message": {typedAt, append([]map[string]any{{"type": "user", "message": map[string]any{"content": strings.Repeat("x", recordLineLimit+1)}}}, appliedEntries("model", "sonnet")...), driver.SwitchApplied, true},
	} {
		v, _, known := readSwitchAnswer(record(t, tc.at, tc.entries...), p)
		if v != tc.want || known != tc.known {
			t.Errorf("%s: got (%v, known=%v), want (%v, known=%v)", name, v, known, tc.want, tc.known)
		}
	}

	// The command is there and its answer is not: the next look starts at the
	// command, and finds the answer once it is written whole.
	path := record(t, typedAt, map[string]any{"type": "custom-title"}, appliedEntries("model", "sonnet")[0])
	v, next, _ := readSwitchAnswer(path, p)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(strings.Index(string(raw), "\n") + 1); v != driver.SwitchUndecided || next != want {
		t.Fatalf("got (%v, %d), want undecided at the command (%d)", v, next, want)
	}
	waiting := p
	waiting.Offset = next
	answer := appliedEntries("model", "sonnet")[1]
	answer["timestamp"] = typedAt.Format(time.RFC3339Nano)
	line, _ := json.Marshal(answer)
	half := string(line[:len(line)/2])
	if err := os.WriteFile(path, append(raw, half...), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, n, _ := readSwitchAnswer(path, waiting); v != driver.SwitchUndecided || n != next {
		t.Fatalf("half a line: got (%v, %d), want undecided, still at %d", v, n, next)
	}
	appendLine(t, path, string(line[len(half):]))
	if v, _, _ := readSwitchAnswer(path, waiting); v != driver.SwitchApplied {
		t.Fatalf("the whole line: got %v, want applied", v)
	}
}
