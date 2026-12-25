package tmux

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Switching a running session's model and effort (muster #526).

func switchCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestSwitchModelIsConfirmedByTheTranscriptAndRemembered(t *testing.T) {
	d, _, ref, recordOnSubmit := transcriptSession(t)
	d.buildsClaudeArgv = true
	recordApplied(recordOnSubmit, "model", "sonnet")

	got, err := d.SwitchModel(switchCtx(t), testCaller, ref, "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeQueued || !strings.Contains(got.Reason, transcriptRecordedText) {
		t.Fatalf("receipt = %s (%s), want the command recorded by the transcript", got.Outcome, got.Reason)
	}
	// muster #611: the receipt names the run the value was confirmed on; the
	// service keeps the value, the driver does not.
	if got.SwitchedRun == nil || got.SwitchedRun.Unix() != 1785600000 {
		t.Fatalf("SwitchedRun = %v, want alpha's own start", got.SwitchedRun)
	}
}

// muster #611: a session replaced under the same name while the command ran
// confirms nothing, so no service records the value against either run.
func TestSwitch_RunChangedMeanwhileIsNotConfirmed(t *testing.T) {
	d, f, ref, recordOnSubmit := transcriptSession(t)
	d.buildsClaudeArgv = true
	recordApplied(recordOnSubmit, "model", "sonnet")
	run := d.run
	d.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := run(ctx, name, args...)
		if isSubmitKeystroke(args) {
			f.mu.Lock()
			f.sessions[0].created = 1785699999
			f.mu.Unlock()
		}
		return out, err
	}

	got, err := d.SwitchModel(switchCtx(t), testCaller, ref, "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Reason, transcriptRecordedText) {
		t.Fatalf("receipt = %s (%s), want the command recorded: the run change is what is under test", got.Outcome, got.Reason)
	}
	if got.SwitchedRun != nil {
		t.Fatalf("SwitchedRun = %v for a session replaced while the command ran", got.SwitchedRun)
	}
	// muster #775: nor is it kept, to be recorded later.
	if got.TypedSwitch != nil {
		t.Fatalf("TypedSwitch = %+v for a session replaced while the command ran", got.TypedSwitch)
	}
}

func TestSwitchEffortNeedsADeclaredSetAndIsRemembered(t *testing.T) {
	d, _, ref, recordOnSubmit := transcriptSession(t)
	d.buildsClaudeArgv = true

	// No declaration: no effort switch is advertised, and the verb is unsupported.
	if sup := d.switchSupport(); sup == nil || sup.Effort != nil {
		t.Fatalf("switch support = %+v, want models only", sup)
	}
	_, err := d.SwitchEffort(switchCtx(t), testCaller, ref, "high")
	if fe, ok := err.(*fleet.Error); !ok || fe.Kind != fleet.ErrorUnsupported || fe.Reason != fleet.ReasonSwitchUnsupported {
		t.Fatalf("undeclared effort → %v, want unsupported %s", err, fleet.ReasonSwitchUnsupported)
	}

	WithEfforts([]string{"low", "high"})(d)
	recordApplied(recordOnSubmit, "effort", "high")
	got, err := d.SwitchEffort(switchCtx(t), testCaller, ref, "high")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Reason, transcriptRecordedText) {
		t.Fatalf("receipt = %s (%s), want confirmed", got.Outcome, got.Reason)
	}
	if got.SwitchedRun == nil {
		t.Fatal("a confirmed effort switch names no run")
	}
}

// A value the driver does not advertise — or one that could add a second
// command — is refused before anything is pasted.
func TestSwitchRefusesValuesOutsideTheSetBeforeTyping(t *testing.T) {
	f := twoSessions()
	d := newTestDriver(f)
	d.buildsClaudeArgv = true
	WithEfforts([]string{"low", "high"})(d)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}

	for _, v := range []string{"gpt", "Opus", "opus\n/clear", "opus /exit", "/clear", "-x", "", "opus;"} {
		_, err := d.SwitchModel(context.Background(), testCaller, ref, v)
		if fe, ok := err.(*fleet.Error); !ok || fe.Kind != fleet.ErrorInvalid || fe.Reason != fleet.ReasonSwitchValueNotOffered {
			t.Errorf("model %q → %v, want invalid %s", v, err, fleet.ReasonSwitchValueNotOffered)
		}
	}
	if _, err := d.SwitchEffort(context.Background(), testCaller, ref, "opus"); err == nil {
		t.Error("a model name was accepted as an effort level")
	}
	if n := pastesIn(f.callsSnapshot()); n != 0 {
		t.Fatalf("a refused value was pasted %d time(s)", n)
	}
}

func TestSwitchOnADriverRunningSomeOtherProgramIsUnsupported(t *testing.T) {
	d := newTestDriver(twoSessions())
	d.buildsClaudeArgv = false // a replaced command builder: some other program
	if d.switchSupport() != nil || d.Capabilities().Switch != nil {
		t.Fatal("a driver that does not build the CLI's argv advertised a switch")
	}
	_, err := d.SwitchModel(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, "opus")
	if fe, ok := err.(*fleet.Error); !ok || fe.Kind != fleet.ErrorUnsupported {
		t.Fatalf("→ %v, want unsupported", err)
	}
}

// A busy session is refused with nothing typed: the command is typed into it.
func TestSwitchRefusesASessionThatIsNotIdle(t *testing.T) {
	f := twoSessions() // beta holds unsent composer text
	d := newTestDriver(f)
	d.buildsClaudeArgv = true
	got, err := d.SwitchModel(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "beta"}, "opus")
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "nothing was typed") {
		t.Fatalf("receipt = %s (%s), want refused, nothing typed", got.Outcome, got.Reason)
	}
	if n := pastesIn(f.callsSnapshot()); n != 0 {
		t.Fatalf("a refused switch pasted %d time(s)", n)
	}
	if got.SwitchedRun != nil {
		t.Fatalf("a refused switch names a run: %v", got.SwitchedRun)
	}
}

// The exemption that lets a switch type its slash command is for that exact
// text: `input` (Send) still refuses every slash command without human-relay,
// including the switch's own, and the exemption does not stretch to a
// different command.
func TestSwitchExemptionIsExactAndNotReachableThroughSend(t *testing.T) {
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	for _, tc := range []struct {
		name    string
		allow   string
		text    string
		viaSend bool
	}{
		{"send of the switch's own text", "", "/model opus", true},
		{"a different command than the one allowed", "/model opus", "/model opus\n/clear", false},
		{"another command entirely", "/model opus", "/exit", false},
		{"the allowed text with a different value", "/model opus", "/model sonnet", false},
	} {
		f := twoSessions()
		d := newTestDriver(f)
		var got fleet.DeliveryReceipt
		var err error
		if tc.viaSend {
			got, err = d.Send(context.Background(), testCaller, ref, tc.text, driver.SendOptions{Submit: true})
		} else {
			got, err = d.sendAllowing(context.Background(), testCaller, ref, tc.text, driver.SendOptions{Submit: true}, tc.allow)
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.Outcome != fleet.OutcomeRefused || !strings.Contains(got.Reason, "as a command") {
			t.Errorf("%s: receipt = %s (%s), want refused as a slash command", tc.name, got.Outcome, got.Reason)
		}
		if n := pastesIn(f.callsSnapshot()); n != 0 {
			t.Errorf("%s: a refused command was pasted", tc.name)
		}
	}
}

func TestSwitchSupportListsOnlyPlainTokenValues(t *testing.T) {
	d := newTestDriver(twoSessions())
	d.buildsClaudeArgv = true
	WithModels([]string{"opus", "my model", "x/y", "claude-opus-4-5", "-z"})(d)
	WithEfforts([]string{"low", "bad value"})(d)
	sup := d.switchSupport()
	if sup == nil || sup.Model == nil || sup.Effort == nil {
		t.Fatalf("support = %+v", sup)
	}
	if got := strings.Join(sup.Model.Values, ","); got != "opus,claude-opus-4-5" {
		t.Errorf("model values = %q, want only the plain tokens", got)
	}
	if got := strings.Join(sup.Effort.Values, ","); got != "low" {
		t.Errorf("effort values = %q", got)
	}
}

// muster #611: the observed model is this run's own answer, or nothing. A
// resumed or relaunched conversation already names the model an earlier session
// ran on.
func TestList_ObservedModelIgnoresAnEarlierRun(t *testing.T) {
	d, _, ref, _ := transcriptSession(t)
	conv := filepath.Join(d.conversations.root, recordDirFor("/work/alpha"), "conv-1.jsonl")
	// The listed session started at 1785600000.
	started := time.Unix(1785600000, 0).UTC()
	answer := func(id, model string, at time.Time) {
		appendLine(t, conv, jsonLine(t, map[string]any{
			"type": "assistant", "timestamp": at.Format(time.RFC3339Nano), "sessionId": "conv-1",
			"message": map[string]any{"id": id, "role": "assistant", "model": model,
				"content": []map[string]any{textBlock("x")},
				"usage":   map[string]any{"input_tokens": 1, "output_tokens": 1}},
		}))
	}
	listed := func() string {
		col, err := d.List(t.Context(), testCaller, driver.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range col.Items() {
			if s.ID == ref.ID {
				if s.Model != "" {
					t.Errorf("the driver set Model = %q", s.Model)
				}
				return s.ModelObserved
			}
		}
		t.Fatal("alpha is not listed")
		return ""
	}

	answer("m1", "vendor/earlier", started.Add(-time.Hour))
	if got := listed(); got != "" {
		t.Errorf("an earlier session's answer: observed %q", got)
	}
	answer("m2", "vendor/same-second", started.Add(900*time.Millisecond))
	if got := listed(); got != "" {
		t.Errorf("an answer in the start's own second: observed %q", got)
	}
	answer("m3", "vendor/ran", started.Add(2*time.Second))
	if got := listed(); got != "vendor/ran" {
		t.Errorf("its own answer: observed %q, want vendor/ran", got)
	}
}
