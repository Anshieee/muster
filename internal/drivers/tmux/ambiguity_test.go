package tmux

import (
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// #582: an `unknown` reading carries a structured reason beside its prose
// evidence, so a client branches on the enum and never on the sentence. One
// case per value of fleet.Ambiguity, driven through the same entry points the
// driver uses.
func TestUnknownCarriesAStructuredAmbiguity(t *testing.T) {
	const emptyComposer = "some transcript\n" + rule + "\n❯ \x1b[2mTry \"fix the tests\"\x1b[0m\n" + rule + "\n"
	const pendingComposer = "transcript\n" + rule + "\n❯ please refactor the parser\n" + rule + "\n"

	for _, tc := range []struct {
		name string
		raw  string
		h    int
		want fleet.Ambiguity
	}{
		{"no spinner, composer empty", emptyComposer, 0, fleet.AmbiguityNoSpinnerComposerEmpty},
		{"no spinner, composer holds unsent text", pendingComposer, 0, fleet.AmbiguityNoSpinnerComposerPending},
		{"no spinner, composer clipped", clippedComposerFixture(), 0, fleet.AmbiguityComposerClipped},
		{"finished turn, composer cut by the pane's bottom edge", noticeScreen(noticeFullPane, ""), 24, fleet.AmbiguityComposerClipped},
		{"finished turn, no composer", "  transcript line\n✻ Brewed for 1m 0s\n  some other screen", 24, fleet.AmbiguityNoComposer},
		{"no spinner, no composer, not young", "$ ls -la\ntotal 8", 24, fleet.AmbiguityNoComposer},
		{"feedback card over typed text", cardScreen(cardOpts{row: "merge it once CI is green"}), 24, fleet.AmbiguityFeedbackCard},
		{"feedback panel", feedbackPanelScreen(false), 24, fleet.AmbiguityFeedbackCard},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := classifyAgedDetailVisible(tc.raw, tc.h, true, false)
			if st.Status != fleet.StatusUnknown {
				t.Fatalf("status %q (%s), want unknown — the fixture no longer reaches this branch", st.Status, st.Evidence)
			}
			if st.Ambiguity != tc.want {
				t.Errorf("ambiguity %q, want %q (%s)", st.Ambiguity, tc.want, st.Evidence)
			}
		})
	}

	t.Run("pane captured empty", func(t *testing.T) {
		st, _ := classifyAgedDetailVisible("", 24, true, false)
		if st.Status != fleet.StatusUnknown || st.Ambiguity != fleet.AmbiguityEmptyCapture {
			t.Errorf("status %q ambiguity %q, want unknown/%q", st.Status, st.Ambiguity, fleet.AmbiguityEmptyCapture)
		}
	})

	t.Run("capture failed", func(t *testing.T) {
		st, _ := classifyPaneRemembering("", false, true, false, paneMemory{}, time.Now())
		if st.Ambiguity != fleet.AmbiguityCaptureFailed {
			t.Errorf("remembering path: ambiguity %q, want %q", st.Ambiguity, fleet.AmbiguityCaptureFailed)
		}
		if st := classifyPane("", false, true); st.Ambiguity != fleet.AmbiguityCaptureFailed {
			t.Errorf("classifyPane: ambiguity %q, want %q", st.Ambiguity, fleet.AmbiguityCaptureFailed)
		}
	})

	t.Run("unrecognised prompt held until corroborated", func(t *testing.T) {
		// The held verdict is the same one resolveUnrecognisedPrompt hands back
		// for any first sighting of an uncorroborated structural match.
		candidate := fleet.InferredState(fleet.StatusWaitingInput, "blocked on a prompt awaiting a keypress", nil)
		held := resolveUnrecognisedPrompt(candidate, paneMemory{}, "d", time.Now())
		if held.Status != fleet.StatusUnknown || held.Ambiguity != fleet.AmbiguityUnrecognisedPrompt {
			t.Errorf("status %q ambiguity %q, want unknown/%q", held.Status, held.Ambiguity, fleet.AmbiguityUnrecognisedPrompt)
		}
		// Corroborated: the candidate is released as it was, with no reason.
		t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
		prior := paneMemory{known: true, digest: "d", at: t0}
		if got := resolveUnrecognisedPrompt(candidate, prior, "d", t0.Add(time.Minute)); got.Ambiguity != "" {
			t.Errorf("a corroborated prompt carries ambiguity %q", got.Ambiguity)
		}
	})
}

// The reason explains `unknown` and nothing else: the second look that
// resolves an ambiguity to a status takes the reason away with it.
func TestResolvedAmbiguityDropsTheReason(t *testing.T) {
	const emptyComposer = "some transcript\n" + rule + "\n❯ \x1b[2mTry \"fix the tests\"\x1b[0m\n" + rule + "\n"
	const pendingComposer = "transcript\n" + rule + "\n❯ please refactor the parser\n" + rule + "\n"
	t0 := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		raw    string
		wantIs fleet.Status
	}{
		"empty composer":   {emptyComposer, fleet.StatusIdle},
		"pending composer": {pendingComposer, fleet.StatusWaitingInput},
	} {
		first, digest := classifyPaneRemembering(tc.raw, true, true, false, paneMemory{}, t0)
		if first.Status != fleet.StatusUnknown || first.Ambiguity == "" {
			t.Fatalf("%s: first sighting status %q ambiguity %q, want unknown with a reason", name, first.Status, first.Ambiguity)
		}
		second, _ := classifyPaneRemembering(tc.raw, true, true, false, paneMemory{known: true, digest: digest, at: t0}, t0.Add(30*time.Second))
		if second.Status != tc.wantIs {
			t.Fatalf("%s: second look %q, want %q", name, second.Status, tc.wantIs)
		}
		if second.Ambiguity != "" {
			t.Errorf("%s: resolved to %q but still reports ambiguity %q", name, second.Status, second.Ambiguity)
		}
	}
}

// Every other status leaves the field absent, so the wire carries it only for
// `unknown` and an older reader never sees a key it does not know.
func TestAmbiguityIsAbsentOutsideUnknown(t *testing.T) {
	for name, raw := range map[string]string{"working": fixtureWorking, "idle": fixtureIdle, "unsent": fixtureUnsent} {
		st, _ := classifyAgedDetailVisible(raw, 24, true, false)
		if st.Status == fleet.StatusUnknown {
			t.Fatalf("%s: unexpectedly unknown (%s)", name, st.Evidence)
		}
		if st.Ambiguity != "" {
			t.Errorf("%s: status %q carries ambiguity %q", name, st.Status, st.Ambiguity)
		}
	}
	if dead, _ := classifyAgedDetailVisible(fixtureIdle, 24, false, false); dead.Ambiguity != "" {
		t.Errorf("dead carries ambiguity %q", dead.Ambiguity)
	}
	// Prose is free to change; the enum is what a client reads.
	st, _ := classifyAgedDetailVisible("some transcript\n"+rule+"\n❯ \n"+rule+"\n", 0, true, false)
	if !strings.Contains(st.Evidence, "composer present and empty") || st.Ambiguity != fleet.AmbiguityNoSpinnerComposerEmpty {
		t.Errorf("evidence %q ambiguity %q", st.Evidence, st.Ambiguity)
	}
}
