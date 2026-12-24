package service

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// The guards of a paced relaunch (muster #714) against losing a session,
// bringing one back with less confinement, or answering for a person.

// blockSaves makes every write of the runs' document fail, whoever runs the
// tests: a directory with something in it cannot be replaced by a file.
func blockSaves(t *testing.T, dir string) (unblock func()) {
	t.Helper()
	doc := filepath.Join(dir, relaunchStateName+".json")
	old, readErr := os.ReadFile(doc)
	_ = os.Remove(doc)
	if err := os.MkdirAll(filepath.Join(doc, "blocked"), 0o700); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.RemoveAll(doc); err != nil {
			t.Fatal(err)
		}
		if readErr == nil {
			if err := os.WriteFile(doc, old, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRelaunch_NothingIsClosedUnlessTheRunIsOnDisk(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(6)
	id := r.start(`{}`).ID
	unblock := blockSaves(t, r.dir)
	r.steps(8)
	if got := r.d.closedNames(); len(got) != 0 {
		t.Fatalf("closed %v with nothing on disk", got)
	}
	run := r.get(id)
	if run.Status != fleet.RelaunchStopped || run.Counts.Skipped != 6 || len(run.Warnings) == 0 {
		t.Fatalf("status=%s counts=%+v warnings=%v", run.Status, run.Counts, run.Warnings)
	}
	if r.svc.relaunch.marked(rlKind, "s01") {
		t.Fatal("the mark was left on")
	}
	// The stop reaches the disk as soon as the disk takes it, so a restart does
	// not take the run up again.
	unblock()
	r.step()
	r2 := bootRlRig(t, r.dir, r.d.clone(), r.clock, r.cwd, tokenCfg())
	r2.steps(8)
	if got := r2.get(id); got.Status != fleet.RelaunchStopped {
		t.Fatalf("after a restart: %s", got.Status)
	}
}

func TestRelaunch_ARunThatCannotBeSavedIsNotStarted(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(2)
	unblock := blockSaves(t, r.dir)
	code, raw := r.call(http.MethodPost, "/v1/runtimes/rl/relaunch", testToken, `{}`,
		map[string]string{"Idempotency-Key": "unsaved"})
	if code != http.StatusGatewayTimeout {
		t.Fatalf("start = %d %s, want 504", code, raw)
	}
	r.steps(8)
	if len(r.d.closedNames()) != 0 || len(r.svc.relaunch.runs) != 0 {
		t.Fatalf("closed=%v runs=%d", r.d.closedNames(), len(r.svc.relaunch.runs))
	}
	// The same key starts it once the disk is back.
	unblock()
	code, raw = r.call(http.MethodPost, "/v1/runtimes/rl/relaunch", testToken, `{}`,
		map[string]string{"Idempotency-Key": "unsaved"})
	if code != http.StatusAccepted {
		t.Fatalf("retry = %d %s", code, raw)
	}
}

func TestRelaunch_ACancelThatCannotBeSavedSaysSo(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(2)
	id := r.start(`{}`).ID
	blockSaves(t, r.dir)
	code, raw := r.call(http.MethodDelete, "/v1/runtimes/rl/relaunch/"+id, testToken, "", nil)
	if code != http.StatusGatewayTimeout {
		t.Fatalf("cancel = %d %s, want 504", code, raw)
	}
	r.steps(8)
	if len(r.d.closedNames()) != 0 {
		t.Fatalf("closed %v after the cancel", r.d.closedNames())
	}
	// Asked again with the run already ended in memory, it still says so.
	if code, raw := r.call(http.MethodDelete, "/v1/runtimes/rl/relaunch/"+id, testToken, "", nil); code != http.StatusGatewayTimeout {
		t.Fatalf("second cancel = %d %s, want 504", code, raw)
	}
}

// A required sandbox scoped to a marker still applies to a session renamed
// without it, and the name it comes back under is the one it has.
func TestRelaunch_AMarkerScopedSandboxSurvivesARename(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	if err := r.svc.SetCreatePolicy(createpolicy.Policy{
		sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{Markers: []string{"+"}}, workProfile)}); err != nil {
		t.Fatal(err)
	}
	r.create("work", `"marker":"+"`)
	if r.d.createdSpecs()[0].spec.Sandbox == nil {
		t.Fatal("the rule did not apply to the first create")
	}
	r.d.reset()
	r.renameIn("work+", "plain")
	r.svc.history.renamed(rlKind, "work+", "plain", r.svc.history.now())
	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "plain"); row.State != fleet.RelaunchRowResumed {
		t.Fatalf("row = %+v", row)
	}
	spec := r.d.createdSpecs()[0].spec
	if spec.Sandbox == nil || spec.Name != "plain" || spec.Marker != "" {
		t.Fatalf("sandbox=%+v name=%q marker=%q", spec.Sandbox, spec.Name, spec.Marker)
	}
	if rec, ok := r.svc.history.seenRecipe(rlKind, "plain"); !ok || rec.Launch.Recipe.Marker != "+" {
		t.Fatalf("the recipe lost the marker: %+v", rec)
	}
}

// What the listing shows running in a sandbox is never brought back without one,
// whatever the caller asks to assume.
func TestRelaunch_ASandboxedSessionIsNotClosedIfItWouldComeBackWithout(t *testing.T) {
	for name, forget := range map[string]bool{"unrecorded, assumed ordinary": true, "recorded without one": false} {
		t.Run(name, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.sessions(1)
			st := idleState()
			st.Sandbox = &fleet.SandboxState{}
			r.d.setState("s01", st)
			if forget {
				delete(r.svc.history.seen, labelKey{rlKind, "s01"})
			}
			run := r.finish(r.start(`{"assumeOrdinaryLaunch":true}`).ID)
			if row := rowOf(t, run, "s01"); row.Reason != fleet.RelaunchSandboxLost || row.Closed {
				t.Fatalf("row = %+v", row)
			}
			if len(r.d.closedNames()) != 0 {
				t.Fatal("closed")
			}
		})
	}
}

// The policy that gave a session its sandbox is gone by the time it is created
// again: it is not started without one.
func TestRelaunch_ACreateThatWouldDropTheSandboxIsNotMade(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	if err := r.svc.SetCreatePolicy(createpolicy.Policy{
		sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, workProfile)}); err != nil {
		t.Fatal(err)
	}
	r.sessions(1)
	st := idleState()
	st.Sandbox = &fleet.SandboxState{}
	r.d.setState("s01", st)
	var dir string
	var left *rlDriver
	r.d.afterClose = func(string) { dir, left = pictureOf(t, r) }
	id := r.start(`{}`).ID
	r.finish(id)

	r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())
	run := r2.finish(id)
	row := rowOf(t, run, "s01")
	if row.State != fleet.RelaunchRowFailed || row.Reason != fleet.RelaunchSandboxLost || run.Counts.Lost != 1 {
		t.Fatalf("row = %+v counts=%+v", row, run.Counts)
	}
	if len(left.names()) != 0 {
		t.Fatalf("started %v without its sandbox", left.names())
	}
}

func TestRelaunch_AMarkerScopedEnvironmentIsNotLost(t *testing.T) {
	for name, renamed := range map[string]bool{"renamed without the marker": true, "name keeps the marker": false} {
		t.Run(name, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.d.envMarker = "+"
			r.create("work", `"marker":"+"`)
			r.d.reset()
			id := "work+"
			if renamed {
				r.renameIn("work+", "plain")
				r.svc.history.renamed(rlKind, "work+", "plain", r.svc.history.now())
				id = "plain"
			}
			run := r.finish(r.start(`{}`).ID)
			row := rowOf(t, run, id)
			if renamed {
				if row.Reason != fleet.RelaunchMarkerEnvironment || len(r.d.closedNames()) != 0 {
					t.Fatalf("row = %+v closed=%v", row, r.d.closedNames())
				}
				return
			}
			if row.State != fleet.RelaunchRowResumed || r.d.createdSpecs()[0].spec.Marker != "+" {
				t.Fatalf("row = %+v", row)
			}
		})
	}
}

func TestRelaunch_TheNewSessionIsNotInAWiderPermissionMode(t *testing.T) {
	mode := func(m fleet.PermissionModeState) func(r *rlRig) {
		return func(r *rlRig) {
			st := idleState()
			st.PermissionMode = m
			r.d.setState("s01", st)
		}
	}
	// noRecord drops what the service saw and recorded of the session.
	noRecord := func(r *rlRig) {
		r.svc.history.mu.Lock()
		delete(r.svc.history.seen, labelKey{rlKind, "s01"})
		clear(r.svc.history.launches)
		r.svc.history.mu.Unlock()
	}
	cases := map[string]struct {
		create, body string
		arrange      []func(r *rlRig)
		want         string
		skip         bool
	}{
		"read as default":                   {want: "default"},
		"read as bypass":                    {arrange: []func(r *rlRig){mode(fleet.PermissionModeBypass)}, want: fleet.PermissionModeBypass},
		"not read, default asked by name":   {create: `"permissionMode":"default"`, arrange: []func(r *rlRig){mode("")}, want: "default"},
		"not read, nothing recorded":        {arrange: []func(r *rlRig){mode(""), noRecord}, body: `{"assumeOrdinaryLaunch":true}`, skip: true},
		"not read, create named no mode":    {arrange: []func(r *rlRig){mode("")}, skip: true},
		"read as a mode no create can name": {arrange: []func(r *rlRig){mode(fleet.PermissionModePlan)}, skip: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.create("s01", c.create)
			r.d.reset()
			for _, f := range c.arrange {
				f(r)
			}
			body := c.body
			if body == "" {
				body = `{}`
			}
			run := r.finish(r.start(body).ID)
			row := rowOf(t, run, "s01")
			if c.skip {
				if row.Reason != fleet.RelaunchModeUnknown || len(r.d.closedNames()) != 0 {
					t.Fatalf("row = %+v closed=%v", row, r.d.closedNames())
				}
				return
			}
			if row.State != fleet.RelaunchRowResumed {
				t.Fatalf("row = %+v", row)
			}
			if got := r.d.createdSpecs()[0].spec.PermissionMode; got != c.want {
				t.Fatalf("mode asked for = %q, want %q", got, c.want)
			}
		})
	}
}

// question is a prompt with no kind, as a runtime reports one it cannot class.
func question(options ...string) fleet.SessionState {
	st := fleet.ObservedState(fleet.StatusWaitingInput, "fake", nil)
	st.WaitingOn = fleet.WaitingPrompt
	st.Prompt = &fleet.SessionPrompt{Question: "What now?", Options: options, Nonce: "q1"}
	return st
}

func TestRelaunch_AnAgentsOwnQuestionIsNeverAnswered(t *testing.T) {
	for name, st := range map[string]fleet.SessionState{
		"an option that only begins like the menu's": question("Retry now and overwrite the table", "Leave it"),
		"a question offering free text":              question("Retry now", "Leave it", "Type something."),
		"a question offering a chat":                 question("Retry now", "Chat about this"),
		"two of them":                                question("Retry now", "Retry now"),
	} {
		t.Run(name, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.sessions(1)
			r.d.onStart = func(_ string, got *fleet.SessionState) { *got = st }
			run := r.finish(r.start(`{}`).ID)
			if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowHeld || len(r.d.responds) != 0 {
				t.Fatalf("row = %+v responds=%+v", row, r.d.responds)
			}
		})
	}
}

// Whatever a session shows first after a restart of the service, even the
// startup menu itself, is left for a person.
func TestRelaunch_APromptFirstSeenAfterARestartIsNotAnswered(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.onStart = func(_ string, st *fleet.SessionState) {
		*st = fleet.ObservedState(fleet.StatusStarting, "fake", nil)
	}
	id := r.start(`{}`).ID
	r.steps(4)
	if row := rowOf(t, r.get(id), "s01"); row.State != fleet.RelaunchRowSettling {
		t.Fatalf("row = %+v", row)
	}
	dir, left := pictureOf(t, r)
	left.setState("s01", menuState("n1"))
	r.clock.advance(2 * time.Hour)
	r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())
	run := r2.finish(id)
	row := rowOf(t, run, "s01")
	if row.State != fleet.RelaunchRowHeld || row.Reason != fleet.RelaunchStartupMenu || len(left.responds) != 0 {
		t.Fatalf("row = %+v responds=%+v", row, left.responds)
	}
}

// Busy sessions under at-idle are judged from the listing: no read of each one,
// and nothing written while nothing changes.
func TestRelaunch_WaitingForBusySessionsCostsNoReadsAndNoWrites(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(60)
	for _, n := range r.d.names() {
		r.d.setState(n, fleet.ObservedState(fleet.StatusWorking, "fake", nil))
	}
	id := r.start(`{"when":"at-idle"}`).ID
	r.steps(2)
	reads := 0
	r.d.stateRead = func(string) { reads++ }
	doc := filepath.Join(r.dir, relaunchStateName+".json")
	before, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		r.svc.relaunchStep(context.Background())
		r.clock.advance(time.Second)
	}
	after, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	// Every write replaces the file, so the same file means no write.
	if reads != 0 || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("reads=%d rewritten=%v", reads, !os.SameFile(before, after))
	}
	if run := r.get(id); run.Counts.Waiting != 60 {
		t.Fatalf("counts = %+v", run.Counts)
	}
}

// twin puts a second live session holding conversation in the runtime.
func twin(r *rlRig, d *rlDriver, name, conversation string) {
	started := r.clock.now().Truncate(time.Second).Add(time.Second)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessions[name] = &rlSession{state: idleState(), s: fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "testbox", ID: name, Name: name},
		Runtime:    rlKind, Cwd: fleet.AbsolutePath(r.cwd), StartedAt: &started,
		Conversation: &fleet.ConversationRef{Known: true, ID: conversation},
	}}
}

func TestRelaunch_AConversationIsNeverRunTwice(t *testing.T) {
	t.Run("already live before the close", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		twin(r, r.d, "other", r.d.sessions["s01"].s.Conversation.ID)
		run := r.finish(r.start(`{"sessions":["s01"]}`).ID)
		if row := rowOf(t, run, "s01"); row.Reason != fleet.RelaunchConversationLive || len(r.d.closedNames()) != 0 {
			t.Fatalf("row = %+v closed=%v", row, r.d.closedNames())
		}
	})
	t.Run("resumed by someone else after the close", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		conv := r.d.sessions["s01"].s.Conversation.ID
		r.d.afterClose = func(string) { twin(r, r.d, "other", conv) }
		run := r.finish(r.start(`{}`).ID)
		row := rowOf(t, run, "s01")
		if row.Reason != fleet.RelaunchConversationLive || row.NewSession != "other" || run.Counts.Lost != 0 {
			t.Fatalf("row = %+v counts=%+v", row, run.Counts)
		}
		if len(r.d.createdSpecs()) != 0 {
			t.Fatalf("created %+v", r.d.createdSpecs())
		}
	})
}

func TestRelaunch_AStopInTheMiddleOfABatchClosesNoFurtherSession(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(4)
	r.d.afterClose = func(string) {
		rr := r.svc.relaunch
		rr.mu.Lock()
		rr.closed = true // what StopRelaunches sets
		rr.mu.Unlock()
	}
	r.start(`{}`)
	r.steps(6)
	if got := r.d.closedNames(); !slices.Equal(got, []string{"s01"}) {
		t.Fatalf("closed = %v, want only the one already being closed", got)
	}
	if len(r.d.names()) != 4 {
		t.Fatalf("live = %v: the closed one was not brought back", r.d.names())
	}
}

func TestRelaunch_ASessionThatExitsAtOnceIsCountedLost(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.afterCreate = func(name string) {
		r.d.mu.Lock()
		delete(r.d.sessions, name)
		r.d.mu.Unlock()
	}
	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "s01"); row.Reason != fleet.RelaunchExited || run.Counts.Lost != 1 {
		t.Fatalf("row = %+v counts=%+v", row, run.Counts)
	}
}

// A session left on the startup menu is looked at every second between answers;
// looking writes nothing.
func TestRelaunch_WatchingAMenuWritesNothing(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.onStart = func(_ string, st *fleet.SessionState) { *st = menuState("n") }
	r.d.onRespond = func(*rlSession) {}
	id := r.start(`{}`).ID
	for range 20 {
		r.steps(1)
		if len(r.d.responds) == 1 {
			break
		}
	}
	doc := filepath.Join(r.dir, relaunchStateName+".json")
	before, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		r.svc.relaunchStep(context.Background())
		r.clock.advance(time.Second)
	}
	after, err := os.Stat(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.d.responds) != 1 || !os.SameFile(before, after) {
		t.Fatalf("responds=%d rewritten=%v row=%+v", len(r.d.responds), !os.SameFile(before, after), rowOf(t, r.get(id), "s01"))
	}
}

// Every listing, read, close and create a run makes is counted as the run's, the
// listing that starts it included.
func TestRelaunch_ItsPassesAreNamedAsItsOwn(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(2)
	r.d.onStart = func(_ string, st *fleet.SessionState) { *st = menuState("n") }
	r.d.mu.Lock()
	r.d.reasons = nil
	r.d.mu.Unlock()
	r.finish(r.start(`{}`).ID)
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	if len(r.d.reasons) != 1 || r.d.reasons[driver.PassRelaunch] == 0 {
		t.Fatalf("passes by reason = %v, want every one relaunch", r.d.reasons)
	}
}
