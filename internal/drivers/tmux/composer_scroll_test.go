package tmux

import (
	"os"
	"path/filepath"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster#584: a composer holding more text than its box has rows for draws a
// window of it. Once the text has scrolled past the top the opening rule reads
// "─── ↑ N more ───" and the ❯ row is one of the rows gone. composerSpan met
// that rule before any prompt row and ruled the composer ABSENT, so a finished
// session holding unsent input read `unknown`, and every verb that reads the
// composer refused it as "no composer has been painted". The captures are the
// corpus cases, which are real captures of the runtime.

func corpusScreen(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "corpus", name, "screen.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestScrolledComposerReadsAsUnsentInput(t *testing.T) {
	for _, name := range []string{"composer-scrolled-past-its-first-rows", "composer-scrolled-below-cursor"} {
		t.Run(name, func(t *testing.T) {
			raw := corpusScreen(t, name)
			st := classify(raw, true)
			if st.Status != fleet.StatusWaitingInput || st.WaitingOn != fleet.WaitingUnsentInput {
				t.Fatalf("state = %s/%s (%s); want waiting_input / unsent-input", st.Status, st.WaitingOn, st.Evidence)
			}
			if st.ComposerDigest == "" {
				t.Fatal("no composerDigest on an unsent-input state")
			}
		})
	}
}

// The state classifier and the composer read are one scan: whatever digest the
// state publishes is the digest the /composer read returns for the same screen.
func TestStateAndComposerReadAgreeOnAScrolledComposer(t *testing.T) {
	for _, name := range []string{"composer-scrolled-past-its-first-rows", "composer-scrolled-below-cursor"} {
		t.Run(name, func(t *testing.T) {
			raw := corpusScreen(t, name)
			sc := newScreen(raw)
			text, scan := composerText(sc)
			if scan != composerFound || text == "" {
				t.Fatalf("composerText = %q, %v; want the visible rows, found", text, scan)
			}
			st := classify(raw, true)
			if want := composerTextDigest(text); st.ComposerDigest != want {
				t.Fatalf("state digest %q, composer read digest %q: the two reads disagree", st.ComposerDigest, want)
			}
		})
	}
}

func TestScrolledComposerCountsHiddenRowsForTheClearBudget(t *testing.T) {
	sc := newScreen(corpusScreen(t, "composer-scrolled-past-its-first-rows"))
	if got := composerHiddenRows(sc); got != 7 {
		t.Fatalf("hidden rows = %d, want 7 (from the label)", got)
	}
	rows, scan := composerVisualLines(sc)
	if scan != composerFound || rows != 7+7 {
		t.Fatalf("visual lines = %d (%v), want 14: seven in the box and seven scrolled out", rows, scan)
	}
}

// The label is the only thing that makes the rule an opening fence. A rule with
// rows under it and no label is still the bottom of something above a composer
// that is not there, and a label on a row of prose is not a label.
func TestScrollLabelIsStrict(t *testing.T) {
	for line, want := range map[string]bool{
		"─── ↑ 7 more ───────": true,
		"─── ↓ 6 more ───────": true,
		"─── ↑ 0 more ───────": false,
		"─── ↑ x more ───────": false,
		"─── ↑ 7 more rows ──": false,
		"see ↑ 7 more":         false,
	} {
		if _, _, ok := composerScrollLabel(line); ok != want {
			t.Errorf("composerScrollLabel(%q) ok=%v, want %v", line, ok, want)
		}
	}
	// A labelled rule with nothing between it and the closing rule is no composer.
	empty := rule + "\n─── ↑ 3 more ───\n" + rule + "\n  footer"
	if _, scan := composerText(newScreen(empty)); scan != composerAbsent {
		t.Fatalf("scan = %v, want absent: no row sits inside the box", scan)
	}
}
