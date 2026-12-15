package tmux

import (
	"strconv"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster#581: a tool-permission dialog a PreToolUse hook raised with ask is
// taller than a 50-row screen when its command is a 40-line heredoc, so its
// opening rule is above the capture. The runtime's footer still identifies the
// dialog; the question must be anchored from the top of the capture rather
// than falling back to the last three rows (which dropped the command and the
// start of the hook's reason and left the settings hint looking like the ask).

var hookAskReason = []string{
	`Hook "PreToolUse:Bash" says: do not open issues directly.`,
	`File them as drafts so triage can label them first.`,
}

func hookAskDialogRows(cmdLines int) []string {
	rows := []string{
		strings.Repeat("─", 60),
		" Bash command",
		"",
		`   gh issue create --body "$(cat <<'EOF'`,
	}
	for i := 1; i <= cmdLines; i++ {
		rows = append(rows, "   issue body line "+strconv.Itoa(i))
	}
	rows = append(rows,
		"   EOF",
		`   )"`,
		"",
		strings.Repeat("╌", 60),
	)
	for _, line := range hookAskReason {
		rows = append(rows, " "+line)
	}
	return append(rows,
		"   [settings] Edit settings.json to update hooks",
		"",
		" Do you want to proceed?",
		" ❯ 1. Yes",
		"   2. No",
		"",
		" Esc to cancel · Tab to amend",
	)
}

func hookAskScreenText(rows []string) string { return strings.Join(rows, "\n") }

func TestHookAskDialogAnchorsQuestionWhenItsTopIsOffScreen(t *testing.T) {
	full := hookAskDialogRows(40)
	if len(full) <= 50 {
		t.Fatalf("fixture has %d rows; want more than 50 so the top is cut off", len(full))
	}
	clipped := full[len(full)-50:]
	p, _ := readPrompt(newScreen(hookAskScreenText(clipped)))
	if p == nil {
		t.Fatal("the clipped hook-ask dialog was not recognised as a prompt")
	}
	if !strings.Contains(p.Question, strings.Join(hookAskReason, " ")) {
		t.Errorf("question %q lost the hook's reason", p.Question)
	}
	if !strings.Contains(p.Question, "issue body line 40") {
		t.Errorf("question %q lost the visible command rows", p.Question)
	}
	if strings.ContainsRune(p.Question, dividerRune) {
		t.Errorf("question %q carries the divider", p.Question)
	}
	for _, banned := range []string{"[settings]", "Edit settings.json"} {
		if strings.Contains(p.Question, banned) {
			t.Errorf("question %q carries the settings hint row (%q)", p.Question, banned)
		}
	}
	if !p.QuestionPartial {
		t.Error("questionPartial = false; want true when the dialog top is off-screen")
	}
	if len(p.QuestionLines) == 0 || strings.Join(p.QuestionLines, " ") != p.Question {
		t.Errorf("questionLines = %q; want the rows of question %q", p.QuestionLines, p.Question)
	}
	reasonLines, askLine := 0, false
	for _, line := range p.QuestionLines {
		for _, want := range hookAskReason {
			if line == want {
				reasonLines++
			}
		}
		if line == "Do you want to proceed?" {
			askLine = true
		}
		if strings.Contains(line, "Edit settings.json") {
			t.Errorf("questionLines carries the settings hint: %q", line)
		}
	}
	if reasonLines != len(hookAskReason) {
		t.Errorf("questionLines kept %d of %d hook reason rows: %q", reasonLines, len(hookAskReason), p.QuestionLines)
	}
	if !askLine {
		t.Errorf("questionLines lost the ask row: %q", p.QuestionLines)
	}
	if len(p.Options) != 2 || p.Selected != 1 || p.Kind != fleet.PromptToolPermission {
		t.Errorf("options = %q selected = %d kind = %q", p.Options, p.Selected, p.Kind)
	}
}

func TestHookAskDialogOnATallScreenStaysAnchoredAtItsOpeningRule(t *testing.T) {
	p, _ := readPrompt(newScreen(hookAskScreenText(hookAskDialogRows(40))))
	if p == nil {
		t.Fatal("the hook-ask dialog was not recognised as a prompt")
	}
	if !strings.Contains(p.Question, strings.Join(hookAskReason, " ")) {
		t.Errorf("question %q lost the hook's reason", p.Question)
	}
	if strings.Contains(p.Question, "Edit settings.json") {
		t.Errorf("question %q carries the settings hint row", p.Question)
	}
	if p.QuestionPartial {
		t.Error("questionPartial = true; the whole dialog is on screen")
	}
	if len(p.QuestionLines) > maxQuestionRows {
		t.Errorf("questionLines has %d rows, want at most %d", len(p.QuestionLines), maxQuestionRows)
	}
	if len(p.Options) != 2 || p.Selected != 1 || p.Kind != fleet.PromptToolPermission {
		t.Errorf("options = %q selected = %d kind = %q", p.Options, p.Selected, p.Kind)
	}
}

func TestShortHookAskDialogIsNotPartial(t *testing.T) {
	p, _ := readPrompt(newScreen(hookAskScreenText(hookAskDialogRows(3))))
	if p == nil {
		t.Fatal("the short hook-ask dialog was not recognised as a prompt")
	}
	if !strings.Contains(p.Question, strings.Join(hookAskReason, " ")) {
		t.Errorf("question %q lost the hook's reason", p.Question)
	}
	if !strings.Contains(p.Question, "gh issue create") {
		t.Errorf("question %q lost the command", p.Question)
	}
	if strings.Contains(p.Question, "Edit settings.json") {
		t.Errorf("question %q carries the settings hint row", p.Question)
	}
	if p.QuestionPartial {
		t.Error("questionPartial = true; the whole short dialog is on screen")
	}
	if len(p.QuestionLines) == 0 || strings.Join(p.QuestionLines, " ") != p.Question {
		t.Errorf("questionLines = %q; want the rows of question %q", p.QuestionLines, p.Question)
	}
}

func TestHookAskQuestionAndNonceAreStableAcrossReads(t *testing.T) {
	full := hookAskDialogRows(40)
	cases := map[string]string{
		"clipped": hookAskScreenText(full[len(full)-50:]),
		"full":    hookAskScreenText(full),
		"short":   hookAskScreenText(hookAskDialogRows(3)),
	}
	for name, raw := range cases {
		a, _ := readPrompt(newScreen(raw))
		b, _ := readPrompt(newScreen(raw))
		if a == nil || b == nil {
			t.Fatalf("%s: not recognised as a prompt", name)
		}
		if a.Question != b.Question {
			t.Errorf("%s: question moved between reads: %q vs %q", name, a.Question, b.Question)
		}
		if a.Nonce != b.Nonce {
			t.Errorf("%s: nonce moved between reads: %s vs %s", name, a.Nonce, b.Nonce)
		}
		if a.QuestionPartial != b.QuestionPartial {
			t.Errorf("%s: questionPartial moved between reads: %v vs %v", name, a.QuestionPartial, b.QuestionPartial)
		}
	}
}
