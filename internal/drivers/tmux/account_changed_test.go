package tmux

import (
	"context"
	"fmt"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #629: the dialog a resumed conversation stops on when the runtime's
// signed-in account changed. The fixture is written from the options described
// on the issue (runtime 2.1.353, rendered client card and binary strings); it
// is not a raw pane capture.
const fixtureAccountChanged = `
  This session belongs to another account

  Started as old@example.test
  Logged in as new@example.test

  ❯ 1. Exit Claude Code
    2. Change login
    3. Copy to new@example.test and continue
    4. Continue, and don't ask again for old@example.test → new@example.test

  Enter to select · ↑/↓ to navigate · Esc to cancel
`

// The fourth option wraps its tail onto a row indented to the label column,
// which the parser otherwise reads as an option description.
const fixtureAccountChangedWrapped = `
  This session belongs to another account

  Started as old@example.test
  Logged in as new@example.test

  ❯ 1. Exit Claude Code
    2. Change login
    3. Copy to new@example.test and continue
    4. Continue, and don't ask again for old@example.test →
       new@example.test

  Enter to select · ↑/↓ to navigate · Esc to cancel
`

// muster #741: the same dialog with a long organisation name at a width
// narrow enough that options 3 and 4 both wrap. Option 3's label carries the
// organisation in parentheses, so its wrapped row indented to the label column
// was read as its description and the label cut at "Copy to …(…" — the client
// on the issue drew one numbered button per wrapped row (7, not 4). Both
// wrapped rows must join back into their labels.
const fixtureAccountChangedWrappedLongOrg = `
  This session belongs to another account

  Started as old@example.test
  Logged in as new@example.test

  ❯ 1. Exit Claude Code
    2. Change login
    3. Copy to new@example.test (Another Organisation With A
       Very Long Name) and continue
    4. Continue, and don't ask again for old@example.test →
       new@example.test

  Enter to select · ↑/↓ to navigate · Esc to cancel
`

// TestAccountChangedWrappedOptionsAreJoinedWhole pins #741: with two wrapped
// options the prompt is still exactly four whole options and the whole
// question, never one button per row.
func TestAccountChangedWrappedOptionsAreJoinedWhole(t *testing.T) {
	p, _ := readPrompt(newScreen(fixtureAccountChangedWrappedLongOrg))
	if p == nil {
		t.Fatal("the screen is not read as a prompt")
	}
	if p.Kind != fleet.PromptAccountChanged {
		t.Fatalf("kind = %q, want %q", p.Kind, fleet.PromptAccountChanged)
	}
	want := []string{
		"Exit Claude Code",
		"Change login",
		"Copy to new@example.test (Another Organisation With A Very Long Name) and continue",
		"Continue, and don't ask again for old@example.test → new@example.test",
	}
	if len(p.Options) != len(want) {
		t.Fatalf("options = %q, want exactly %d whole options", p.Options, len(want))
	}
	for i := range want {
		if p.Options[i] != want[i] {
			t.Errorf("option %d = %q, want %q", i+1, p.Options[i], want[i])
		}
	}
	if p.OptionDetails != nil {
		t.Errorf("optionDetails = %+v, want none: both wrapped rows are parts of options 3 and 4", p.OptionDetails)
	}
	if p.QuestionPartial {
		t.Error("question marked partial, want the whole question read")
	}
	const wantQuestion = "This session belongs to another account Started as old@example.test Logged in as new@example.test"
	if p.Question != wantQuestion {
		t.Errorf("question = %q, want %q", p.Question, wantQuestion)
	}
}

// The redactor keeps the dialog's fixed wording and masks the account names it
// is about, including the organisation in option 3's parentheses.
func TestAccountChangedWrappedOptionIsRedacted(t *testing.T) {
	red := RedactCapture(fixtureAccountChangedWrappedLongOrg)
	p, _ := readPrompt(newScreen(red))
	if p == nil {
		t.Fatal("the redacted screen is not read as a prompt")
	}
	want := []string{
		"Exit Claude Code",
		"Change login",
		"Copy to [redacted] [redacted]",
		"Continue, and don't ask again for [redacted] [redacted]",
	}
	if len(p.Options) != len(want) {
		t.Fatalf("options = %q, want %q", p.Options, want)
	}
	for i := range want {
		if p.Options[i] != want[i] {
			t.Errorf("option %d = %q, want %q", i+1, p.Options[i], want[i])
		}
	}
	if again := RedactCapture(red); again != red {
		t.Errorf("the redacted screen is not a fixed point:\n%s\n---\n%s", red, again)
	}
}

func TestAccountChangedScreenIsClassified(t *testing.T) {
	for name, fixture := range map[string]string{
		"unwrapped": fixtureAccountChanged,
		"wrapped":   fixtureAccountChangedWrapped,
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := readPrompt(newScreen(fixture))
			if p == nil {
				t.Fatal("the screen is not read as a prompt")
			}
			if p.Kind != fleet.PromptAccountChanged {
				t.Fatalf("kind = %q, want %q (never %q)", p.Kind, fleet.PromptAccountChanged, fleet.PromptToolPermission)
			}
			want := []string{
				"Exit Claude Code",
				"Change login",
				"Copy to new@example.test and continue",
				"Continue, and don't ask again for old@example.test → new@example.test",
			}
			if len(p.Options) != len(want) {
				t.Fatalf("options = %q, want %q", p.Options, want)
			}
			for i := range want {
				if p.Options[i] != want[i] {
					t.Errorf("option %d = %q, want %q", i+1, p.Options[i], want[i])
				}
			}
			if p.OptionDetails != nil {
				t.Errorf("optionDetails = %+v, want none: the wrapped row is part of option 4", p.OptionDetails)
			}
		})
	}
}

// A reworded dialog fails to empty rather than falling back to tool-permission,
// and neither half of the rule names the dialog alone.
func TestAccountChangedClassificationNeedsBothOptionWording(t *testing.T) {
	full := &fleet.SessionPrompt{Options: []string{
		"Exit Claude Code", "Change login", "Copy to B and continue",
		"Continue, and don't ask again for A → B",
	}}
	if k := classifyPromptKind(full); k != fleet.PromptAccountChanged {
		t.Fatalf("full dialog classified as %q", k)
	}
	for _, opts := range [][]string{
		{"Exit Claude Code", "Change login", "Copy to B and continue", "Continue to B"},
		{"Exit Claude Code", "Switch account", "Copy to B and continue", "Continue, and don't ask again for A → B"},
	} {
		if k := classifyPromptKind(&fleet.SessionPrompt{Options: opts}); k != "" {
			t.Errorf("options %v classified as %q, want unclassified", opts, k)
		}
	}
	if _, ok := consentableKinds[fleet.PromptAccountChanged]; ok {
		t.Error("account-changed became consentable")
	}
	found := false
	for _, k := range fleet.PromptKinds() {
		found = found || k == fleet.PromptAccountChanged
	}
	if !found {
		t.Error("the kind is not in PromptKinds, so respond.kinds would not declare it")
	}
}

func TestAccountChangedStateAndRespondChoice4(t *testing.T) {
	f := twoSessions()
	armDialog(f, "%1", newFakeDialog([]string{
		"Exit Claude Code",
		"Change login",
		"Copy to new@example.test and continue",
		"Continue, and don't ask again for old@example.test → new@example.test",
	}))
	d := newTestDriver(f)
	st, err := d.State(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != fleet.StatusWaitingInput || st.Prompt == nil || st.Prompt.Kind != fleet.PromptAccountChanged {
		t.Fatalf("state = %s prompt %+v, want waiting_input with kind account-changed", st.Status, st.Prompt)
	}
	receipt := respondWithNonce(t, d, f, 4)
	if receipt.Outcome != fleet.OutcomeSubmitted {
		t.Fatalf("receipt = %+v, want submitted (the session leaves the dialog)", receipt)
	}
	var sends [][]string
	for _, c := range f.callsSnapshot() {
		if c[0] == "send-keys" {
			sends = append(sends, sentKeys(c))
		}
	}
	if len(sends) != 1 || fmt.Sprint(sends[0]) != "[4]" {
		t.Fatalf("key sends = %v, want the continue digit alone", sends)
	}
	st, err = d.State(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Status == fleet.StatusWaitingInput {
		t.Fatalf("state after respond = %s, still waiting_input", st.Status)
	}
}
