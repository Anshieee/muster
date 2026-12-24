package nextturn

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

var now = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type rig struct {
	t          *testing.T
	s          Spool
	transcript string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, s: Spool{Dir: filepath.Join(t.TempDir(), "spool")}, transcript: filepath.Join(t.TempDir(), "t.jsonl")}
	if err := r.s.Prepare(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.transcript, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) stage(seq int64, id, text string) {
	r.t.Helper()
	if err := r.s.Stage(Message{ID: id, Seq: seq, Text: text, ExpiresAt: now.Add(time.Hour)}); err != nil {
		r.t.Fatal(err)
	}
}

// hook runs one hook call and returns the context it added.
func (r *rig) hook(event, prompt string) string {
	r.t.Helper()
	raw := r.s.Hook(HookInput{Event: event, PromptID: prompt, Transcript: r.transcript}, now)
	if raw == nil {
		return ""
	}
	var out struct {
		H struct {
			Event   string `json:"hookEventName"`
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.H.Event != event {
		r.t.Fatalf("hook printed %s (%v)", raw, err)
	}
	return out.H.Context
}

// record is the runtime keeping context it gave the model.
func (r *rig) record(context string) {
	r.t.Helper()
	line, _ := json.Marshal(map[string]any{"attachment": map[string]any{
		"type": "hook_additional_context", "content": context}})
	f, err := os.OpenFile(r.transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) results() map[string]fleet.Outcome {
	out := map[string]fleet.Outcome{}
	for _, res := range r.s.Results() {
		out[res.ID] = res.Outcome
	}
	return out
}

func TestHook_ANewPromptCarriesEverythingWaitingOldestFirst(t *testing.T) {
	r := newRig(t)
	if r.s.Ready() {
		t.Fatal("ready before any hook ran")
	}
	if got := r.hook("SessionStart", ""); got != "" || !r.s.Ready() {
		t.Fatalf("session start: %q, ready %v", got, r.s.Ready())
	}
	r.stage(2, "b", "[from: b]\nsecond")
	r.stage(1, "a", "[from: a]\nfirst")
	ctx := r.hook("UserPromptSubmit", "p1")
	if i, j := strings.Index(ctx, "first"), strings.Index(ctx, "second"); i < 0 || j < i ||
		!strings.Contains(ctx, "[from: a]") || !strings.Contains(ctx, "[from: b]") {
		t.Fatalf("context = %q", ctx)
	}
	if again := r.hook("PostToolUse", "p1"); again != "" {
		t.Fatalf("given twice: %q", again)
	}
	r.record(ctx)
	r.s.Confirm()
	if got := r.results(); got["a"] != fleet.OutcomeDelivered || got["b"] != fleet.OutcomeDelivered {
		t.Fatalf("results = %v", got)
	}
}

func TestHook_AQueuedPromptAndASubAgentAreGivenNothing(t *testing.T) {
	r := newRig(t)
	r.hook("UserPromptSubmit", "p1")
	r.stage(1, "a", "later")
	// Typed while p1 runs: the engine gives it p1's id.
	if got := r.hook("UserPromptSubmit", "p1"); got != "" {
		t.Fatalf("a queued prompt was given %q", got)
	}
	if raw := r.s.Hook(HookInput{Event: "PostToolUse", PromptID: "p1", AgentID: "sub", Transcript: r.transcript}, now); raw != nil {
		t.Fatalf("a sub-agent was given %s", raw)
	}
	if got := r.hook("PostToolUse", "p1"); !strings.Contains(got, "later") {
		t.Fatalf("the session's own tool result was given %q", got)
	}
}

func TestHook_WhatDidNotArriveIsOfferedOnceMoreThenUnknown(t *testing.T) {
	r := newRig(t)
	r.stage(1, "a", "dropped")
	if r.hook("UserPromptSubmit", "p1") == "" {
		t.Fatal("nothing offered")
	}
	// p1 ends with no record of it: the next turn gets it once more.
	if got := r.hook("UserPromptSubmit", "p2"); !strings.Contains(got, "dropped") {
		t.Fatalf("second offer = %q", got)
	}
	if got := r.hook("UserPromptSubmit", "p3"); got != "" {
		t.Fatalf("a third offer: %q", got)
	}
	if got := r.results(); got["a"] != fleet.OutcomeUnknown {
		t.Fatalf("results = %v", got)
	}
}

func TestHook_ExpiredIsNeverGivenAndOneThatDoesNotFitHoldsItsPlace(t *testing.T) {
	r := newRig(t)
	if err := r.s.Stage(Message{ID: "old", Seq: 1, Text: "stale", ExpiresAt: now}); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("é", MaxMessageChars)
	r.stage(2, "big", long)
	r.stage(3, "next", strings.Repeat("z", 500))
	first := r.hook("UserPromptSubmit", "p1")
	if strings.Contains(first, "stale") || !strings.Contains(first, long) || strings.Contains(first, "zzz") {
		t.Fatalf("first batch holds the wrong messages (%d characters)", Chars(first))
	}
	if Chars(first) > ContextCap {
		t.Fatalf("batch is %d characters, over the engine's %d", Chars(first), ContextCap)
	}
	r.record(first)
	if second := r.hook("PostToolUse", "p1"); !strings.Contains(second, "zzz") {
		t.Fatalf("the rest did not follow: %q", second)
	}
	if !r.s.Withdraw("old") {
		t.Fatal("an expired message that was never taken cannot be withdrawn")
	}
}

func TestHook_NoDirectoryMeansNothingAndMakesNone(t *testing.T) {
	s := Spool{Dir: filepath.Join(t.TempDir(), "gone")}
	if out := s.Hook(HookInput{Event: "UserPromptSubmit", PromptID: "p"}, now); out != nil {
		t.Fatalf("printed %s", out)
	}
	if _, err := os.Stat(s.Dir); !os.IsNotExist(err) {
		t.Fatalf("the directory was made: %v", err)
	}
}

// A withdrawal and a take race for one message: exactly one of them wins.
func TestSpool_WithdrawAndTakeCannotBothWin(t *testing.T) {
	for i := 0; i < 200; i++ {
		s := Spool{Dir: t.TempDir()}
		if err := s.Stage(Message{ID: "m", Seq: 1, Text: "x"}); err != nil {
			t.Fatal(err)
		}
		var (
			wg        sync.WaitGroup
			withdrawn bool
			taken     []Message
		)
		wg.Add(2)
		go func() { defer wg.Done(); withdrawn = s.Withdraw("m") }()
		go func() { defer wg.Done(); taken = s.Take(now, Taken{}, nil) }()
		wg.Wait()
		if withdrawn == (len(taken) == 1) {
			t.Fatalf("run %d: withdrawn %v, taken %d", i, withdrawn, len(taken))
		}
	}
}

// Staging is repeated on every pass, and after a restart: it never makes a
// second copy of a message that is waiting, taken or done.
func TestSpool_StagingAgainChangesNothing(t *testing.T) {
	r := newRig(t)
	for _, step := range []func(){
		func() {},
		func() { r.s.Take(now, Taken{}, nil) },
		func() { _ = r.s.Finish("a", fleet.OutcomeDelivered, "") },
	} {
		r.stage(1, "a", "once")
		step()
		r.stage(1, "a", "once")
	}
	if n := r.s.Waiting(); n != 0 {
		t.Fatalf("%d waiting after it was done", n)
	}
	r.s.Forget("a")
	if len(r.s.Results()) != 0 {
		t.Fatal("kept after Forget")
	}
}

// A take and a put-back going on in another process never make a withdrawal say
// "never written" for a message that is still there.
func TestSpool_WithdrawWhileAMessageMoves(t *testing.T) {
	for i := 0; i < 200; i++ {
		s := Spool{Dir: t.TempDir()}
		if err := s.Stage(Message{ID: "m", Seq: 1, Text: "x"}); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 50; n++ {
				for _, m := range s.Take(now, Taken{}, nil) {
					_ = s.Return(Taken{Message: m})
				}
				select {
				case <-done:
					return
				default:
				}
			}
		}()
		withdrawn := s.Withdraw("m")
		close(done)
		wg.Wait()
		left := s.Waiting() + len(s.Claimed())
		if withdrawn && left != 0 {
			t.Fatalf("run %d: withdrawn, and %d still in the spool", i, left)
		}
		if !withdrawn && left != 1 {
			t.Fatalf("run %d: not withdrawn, and %d in the spool", i, left)
		}
	}
}
