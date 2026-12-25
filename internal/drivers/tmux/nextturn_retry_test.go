package tmux

// muster #749: a create that got no answer may still start its session, and that
// start carries the path of its hooks' directory. So the directory outlives the
// retries, and the session found has it.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
)

// hookDirOf is the directory the Stop hook of one start call points at, read the
// way the engine would read it: from the settings file that call names.
func hookDirOf(t *testing.T, args []string) string {
	t.Helper()
	got := settingsArgs(agentArgv(args))
	if len(got) != 1 {
		t.Fatalf("--settings given %d times: %v", len(got), got)
	}
	cmds := hookCommands(t, got[0], "Stop") // fails when the file is gone
	if len(cmds) == 0 {
		t.Fatalf("%s runs no Stop hook", got[0])
	}
	_, rest, _ := strings.Cut(cmds[len(cmds)-1], "--dir '")
	dir, _, ok := strings.Cut(rest, "'")
	if !ok {
		t.Fatalf("no --dir in %q", cmds[len(cmds)-1])
	}
	return dir
}

// takesAWaitingMessage runs the SessionStart hook of the session the start call
// args made, and asks whether the session can take a waiting message there.
func takesAWaitingMessage(t *testing.T, r *retryEnv, args []string, name string) {
	t.Helper()
	dir := hookDirOf(t, args)
	nextturn.Spool{Dir: dir}.Hook(nextturn.HookInput{Event: "SessionStart"}, time.Now())
	target, refusal, err := r.d.NextTurnCheck(context.Background(), fleet.SessionRef{ID: name})
	if err != nil || refusal != "" || target.Instance != filepath.Base(dir) {
		t.Fatalf("check = %+v %q %v; the hooks write %s", target, refusal, err, dir)
	}
	if got := r.d.nextTurnDirs(name); len(got) != 1 || got[0] != dir {
		t.Fatalf("directories of %q = %v, want %s alone", name, got, dir)
	}
}

// sweepNow runs the directory sweep with every directory past its grace.
func sweepNow(t *testing.T, d *Driver, rows []paneRow) {
	t.Helper()
	root := d.nextTurnRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	old := d.now().Add(-time.Hour)
	for _, e := range entries {
		if err := os.Chtimes(filepath.Join(root, e.Name()), old, old); err != nil {
			t.Fatal(err)
		}
	}
	d.sandboxMu.Lock()
	d.nextTurnSwept = time.Time{}
	d.sandboxMu.Unlock()
	d.sweepNextTurns(rows)
}

func eachRelay(t *testing.T, f func(t *testing.T, r *retryEnv)) {
	for _, relay := range []bool{false, true} {
		t.Run("status line relay "+strconv.FormatBool(relay), func(t *testing.T) {
			f(t, newRetryEnv(t, WithNextTurnHook(testHookExe), WithStatusLineRelay("/opt/muster/muster", relay)))
		})
	}
}

// The first start lands late, before the second is asked or after it was never
// answered. Either way the session found runs hooks that are still there.
func TestNextTurn_AStartThatLandsLateKeepsItsDirectory(t *testing.T) {
	for _, landing := range []string{"before the retry", "before the second new-session"} {
		for _, name := range []string{"gamma", ""} {
			t.Run(landing+" name="+name, func(t *testing.T) {
				eachRelay(t, func(t *testing.T, r *retryEnv) {
					r.plans = []startPlan{startNever}
					_, err := r.create("k", plainSpec(r, name))
					unknownOutcome(t, err)
					first := r.startArgs(0)
					want := hookDirOf(t, first)
					sweepNow(t, r.d, nil) // nothing lists the session yet
					r.advance(pastQuiet)
					if landing == "before the retry" {
						r.addStarted(first)
					} else {
						r.before = func(n int, _ []string) {
							if n == 2 {
								r.addStarted(first)
							}
						}
					}
					got, err := r.create("k", plainSpec(r, name))
					if err != nil || !got.Replayed {
						t.Fatalf("retry = %+v, %v; want the first start adopted", got, err)
					}
					if dir := hookDirOf(t, first); dir != want {
						t.Fatalf("the first start's settings now point at %s, not %s", dir, want)
					}
					takesAWaitingMessage(t, r, first, got.ID)
				})
			})
		}
	}
}

// A second attempt that is refused, or unanswered too, leaves the first one's
// directory where it is: its start may still arrive.
func TestNextTurn_AFailedRetryLeavesTheEarlierAttemptsDirectory(t *testing.T) {
	for plan, label := range map[startPlan]string{startRefused: "refused", startNever: "unanswered"} {
		t.Run(label, func(t *testing.T) {
			eachRelay(t, func(t *testing.T, r *retryEnv) {
				r.plans = []startPlan{startNever, plan}
				_, err := r.create("k", plainSpec(r, "gamma"))
				unknownOutcome(t, err)
				first := r.startArgs(0)
				want := hookDirOf(t, first)
				r.advance(pastQuiet)
				if _, err := r.create("k", plainSpec(r, "gamma")); err == nil {
					t.Fatal("setup: the second attempt should fail")
				}
				sweepNow(t, r.d, nil)
				if dir := hookDirOf(t, first); dir != want {
					t.Fatalf("the settings now point at %s, not %s", dir, want)
				}
				r.addStarted(first)
				r.advance(pastQuiet)
				got, err := r.create("k", plainSpec(r, "gamma"))
				if err != nil || !got.Replayed {
					t.Fatalf("retry = %+v, %v; want the late start adopted", got, err)
				}
				takesAWaitingMessage(t, r, first, "gamma")
			})
		})
	}
}

// The second attempt's own session is the one that starts: it has the hooks, in
// the directory both attempts name.
func TestNextTurn_ARetryThatStartsUsesTheSameDirectory(t *testing.T) {
	eachRelay(t, func(t *testing.T, r *retryEnv) {
		r.plans = []startPlan{startNever}
		_, err := r.create("k", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
		want := hookDirOf(t, r.startArgs(0))
		r.advance(pastQuiet)
		if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		if dir := hookDirOf(t, r.startArgs(1)); dir != want {
			t.Fatalf("the retry runs hooks in %s, the first attempt in %s", dir, want)
		}
		takesAWaitingMessage(t, r, r.startArgs(1), "gamma")
	})
}

// Another create that takes the name while one is unanswered does not remove
// that one's directory, and is not given it.
func TestNextTurn_AnotherKeyUnderTheNameKeepsItsOwnDirectory(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe), WithStatusLineRelay("/opt/muster/muster", false))
	r.plans = []startPlan{startNever}
	_, err := r.create("a", plainSpec(r, "gamma"))
	unknownOutcome(t, err)
	first := hookDirOf(t, r.startArgs(0))
	if _, err := r.create("b", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	second := hookDirOf(t, r.startArgs(1))
	if second == first {
		t.Fatal("two keys share a directory")
	}
	takesAWaitingMessage(t, r, r.startArgs(1), "gamma")
	if _, err := os.Stat(first); err != nil {
		t.Fatalf("the unanswered attempt's directory is gone: %v", err)
	}
}

// The unanswered attempt's directory was retired when another key took the name;
// its start lands once that session is gone, and is adopted with it.
func TestNextTurn_AnAdoptedStartGetsItsRetiredDirectoryBack(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe), WithStatusLineRelay("/opt/muster/muster", false))
	r.plans = []startPlan{startNever}
	_, err := r.create("a", plainSpec(r, "gamma"))
	unknownOutcome(t, err)
	first := r.startArgs(0)
	if _, err := r.create("b", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	dir := hookDirOf(t, first)
	if !nextTurnRetired(dir) {
		t.Fatal("an earlier attempt's directory is still open to messages for another session")
	}
	r.remove("gamma")
	r.addStarted(first)
	r.advance(pastQuiet)
	got, err := r.create("a", plainSpec(r, "gamma"))
	if err != nil || !got.Replayed {
		t.Fatalf("retry = %+v, %v", got, err)
	}
	takesAWaitingMessage(t, r, first, "gamma")
}

func TestNextTurn_ARenameThroughTheDriverTakesTheDirectory(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe))
	if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	dir := hookDirOf(t, r.startArgs(0))
	if _, err := r.d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil { // a rename needs a sighting
		t.Fatal(err)
	}
	if _, err := r.d.Rename(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "gamma"}, "delta"); err != nil {
		t.Fatal(err)
	}
	if got := r.d.nextTurnDirs("delta"); len(got) != 1 || got[0] != dir {
		t.Fatalf("directories of the new name = %v, want %s", got, dir)
	}
	if got := r.d.nextTurnDirs("gamma"); len(got) != 0 {
		t.Fatalf("directories of the old name = %v", got)
	}
}

// What a run that ended still holds is kept for two days from its end, however
// old its directory is.
func TestNextTurn_AnOldDirectoryIsKeptTwoDaysFromItsEnd(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe))
	if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	dir := hookDirOf(t, r.startArgs(0))
	spool := nextturn.Spool{Dir: dir}
	if err := spool.Stage(nextturn.Message{ID: "h1", Seq: 1, Text: "never read"}); err != nil {
		t.Fatal(err)
	}
	r.advance(10 * 24 * time.Hour)
	sweepNow(t, r.d, nil) // the session is gone: the sweep is what finds out
	if _, err := os.Stat(dir); err != nil || !spool.Retired() {
		t.Fatalf("an old directory with a message in it: retired=%v, %v", spool.Retired(), err)
	}
	if !r.d.WithdrawNextTurn(fleet.SessionRef{ID: "gamma"}, filepath.Base(dir), "h1") {
		t.Fatal("the message cannot be taken back")
	}
	if err := spool.Stage(nextturn.Message{ID: "h2", Seq: 2, Text: "never read"}); err != nil {
		t.Fatal(err)
	}
	r.advance(47 * time.Hour)
	sweepNow(t, r.d, nil)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("removed inside its two days: %v", err)
	}
	r.advance(2 * time.Hour)
	sweepNow(t, r.d, nil)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("still there after its two days: %v", err)
	}
}

// The unanswered start arrives, is given a message and ends, and the same key
// then starts another session. That one is not given the message.
func TestNextTurn_ASecondRunUnderTheKeyIsNotGivenTheFirstRunsMessage(t *testing.T) {
	eachRelay(t, func(t *testing.T, r *retryEnv) {
		ctx := context.Background()
		r.plans = []startPlan{startNever}
		_, err := r.create("k", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
		first := r.startArgs(0)
		r.addStarted(first)
		spool := nextturn.Spool{Dir: hookDirOf(t, first)}
		spool.Hook(nextturn.HookInput{Event: "SessionStart"}, time.Now())
		ref := fleet.SessionRef{ID: "gamma"}
		target, why, err := r.d.NextTurnCheck(ctx, ref)
		if why != "" || err != nil {
			t.Fatal(why, err)
		}
		msg := driver.NextTurnMessage{ID: "h1", Seq: 1, Text: "for the first run", Instance: target.Instance}
		if err := r.d.StageNextTurn(ctx, ref, msg); err != nil {
			t.Fatal(err)
		}
		r.remove("gamma")
		r.advance(pastQuiet)
		if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		second := r.startArgs(1)
		if hookDirOf(t, second) == spool.Dir {
			t.Fatal("the second run was given the first one's directory")
		}
		takesAWaitingMessage(t, r, second, "gamma")
		if _, err := r.d.NextTurnPoll(ctx, ref, target.Instance); !errors.Is(err, fleet.ErrNoSuchSession) {
			t.Errorf("the first run is still polled as there: %v", err)
		}
	})
}
