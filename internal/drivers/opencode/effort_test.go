package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #657: the effort is chosen per message, like the agent (#362), so it
// rides on EVERY prompt this driver sends — the create's opening prompt and every
// later Send — as the top-level `variant`. A prompt sent without it would run at
// whatever the session last had, so leaving it off a Send would silently drop the
// pinned effort after the first turn.
func TestEffort_TheVariantRidesOnEveryPrompt(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"deepseek-v4-pro"}}
	f.catalogVariants = map[string]map[string][]string{"deepseek": {"deepseek-v4-pro": {"low", "high"}}}
	d := newTestDriver(t, f)

	sess, err := d.Create(context.Background(), fleet.RequestFrom(fleet.Caller{Principal: "test"}), "key-high",
		fleet.SessionSpec{Cwd: "/work/x", Name: "t", Model: "deepseek/deepseek-v4-pro", Effort: "high", Prompt: "go"})
	if err != nil {
		t.Fatalf("Create with an effort: %v", err)
	}
	if _, err := d.Send(context.Background(), fleet.RequestFrom(fleet.Caller{Principal: "test"}),
		fleet.SessionRef{ID: sess.ID}, "more", driver.SendOptions{Submit: true}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	got := f.promptsFor(sess.ID)
	if len(got) != 2 {
		t.Fatalf("the fake saw %d prompts, want 2 (the opening prompt and the Send)", len(got))
	}
	for i, p := range got {
		if !p.hasVariant {
			t.Errorf("prompt %d carried no variant; the effort must ride on every prompt", i)
			continue
		}
		if p.variant != "high" {
			t.Errorf("prompt %d variant = %q, want \"high\"", i, p.variant)
		}
	}
}

// A session that pinned no effort carries no variant field at all: the runtime's
// own default is what runs, and the driver does not invent one.
func TestEffort_NoEffortMeansNoVariantOnThePrompt(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"deepseek-v4-pro"}}
	f.catalogVariants = map[string]map[string][]string{"deepseek": {"deepseek-v4-pro": {"low", "high"}}}
	d := newTestDriver(t, f)

	sess, err := d.Create(context.Background(), fleet.RequestFrom(fleet.Caller{Principal: "test"}), "key-none",
		fleet.SessionSpec{Cwd: "/work/x", Name: "t", Model: "deepseek/deepseek-v4-pro", Prompt: "go"})
	if err != nil {
		t.Fatalf("Create without an effort: %v", err)
	}

	got := f.promptsFor(sess.ID)
	if len(got) != 1 {
		t.Fatalf("the fake saw %d prompts, want 1", len(got))
	}
	if got[0].hasVariant {
		t.Errorf("a session with no effort sent a variant: %q", got[0].variant)
	}
}

// muster #657: the runtime records, on the assistant message, the variant that
// turn ran with — so the effort pin resolves from the turn's own record, the way
// the model pin does (#373), never from the create's echo. A user message only
// says what was asked for.
func TestEffort_ThePinResolvesFromTheNewestAssistantMessageVariant(t *testing.T) {
	f := newFakeServer(t)
	f.catalog = map[string][]string{"deepseek": {"deepseek-v4-pro"}}
	f.catalogVariants = map[string]map[string][]string{"deepseek": {"deepseek-v4-pro": {"low", "high"}}}
	d := newTestDriver(t, f)
	spec := fleet.SessionSpec{Cwd: "/work/x", Name: "t", Model: "deepseek/deepseek-v4-pro", Effort: "high"}

	sess, err := d.Create(context.Background(), fleet.RequestFrom(fleet.Caller{Principal: "test"}), "key-high", spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	replay := func() *fleet.PinResult {
		t.Helper()
		again, err := d.Create(context.Background(), fleet.RequestFrom(fleet.Caller{Principal: "test"}), "key-high", spec)
		if err != nil {
			t.Fatalf("replayed Create: %v", err)
		}
		if again.ID != sess.ID {
			t.Fatalf("replayed Create returned session %s, want %s", again.ID, sess.ID)
		}
		if again.Pins == nil || again.Pins.Effort == nil {
			t.Fatalf("Pins = %+v, want an Effort entry", again.Pins)
		}
		return again.Pins.Effort
	}
	msg := func(role, variant string) wireMessage {
		return wireMessage{Info: wireMessageInfo{Role: role, Variant: variant}}
	}

	// Before a turn: the create's echo is not an answer, so the pin is unresolved.
	if p := replay(); p.Honoured != nil || p.Evidence == "" || p.Requested != "high" {
		t.Errorf("before any turn: pin = %+v, want requested high, unresolved, with a reason", p)
	}

	// A user message is what was asked for, not what ran.
	f.setLastMessage(sess.ID, msg("user", "high"))
	if p := replay(); p.Honoured != nil {
		t.Errorf("with only a user message Honoured = %v, want nil", *p.Honoured)
	}

	// The turn ran at another variant: the runtime resolved the effort elsewhere.
	f.setLastMessage(sess.ID, msg("assistant", "low"))
	p := replay()
	if p.Honoured == nil || *p.Honoured {
		t.Fatalf("a turn that ran at low: Honoured = %v, want false", p.Honoured)
	}
	if p.Applied != "low" || p.Source != fleet.PinObserved || p.Requested != "high" {
		t.Errorf("pin = %+v, want requested high, applied low, source observed", p)
	}

	// The newest turn ran at the requested variant.
	f.setLastMessage(sess.ID, msg("assistant", "high"))
	p = replay()
	if p.Honoured == nil || !*p.Honoured {
		t.Fatalf("a turn that ran at high: Honoured = %v, want true", p.Honoured)
	}
	if p.Applied != "high" || p.Source != fleet.PinObserved {
		t.Errorf("pin = %+v, want applied high, source observed", p)
	}
}

// muster #657: the runtime records a variant it cannot run (measured: a bogus
// variant reached the assistant message), so the turn's record is evidence only
// when the create checked the effort against the model's listed values. Where it
// could not — no usable catalog — the pin stays unresolved with a reason of its
// own rather than report a name the runtime cannot vouch for.
func TestEffort_ThePinStaysUnresolvedWhenTheEffortWasNotChecked(t *testing.T) {
	f := newFakeServer(t) // no catalog: the effort cannot be checked
	d := newTestDriver(t, f)
	spec := fleet.SessionSpec{Cwd: "/work/x", Name: "t", Model: "deepseek/deepseek-v4-pro", Effort: "high"}

	sess, err := d.Create(context.Background(), fleet.RequestFrom(fleet.Caller{Principal: "test"}), "key-high", spec)
	if err != nil {
		t.Fatalf("Create with an unchecked effort: %v", err)
	}
	f.setLastMessage(sess.ID, wireMessage{Info: wireMessageInfo{Role: "assistant", Variant: "high"}})

	again, err := d.Create(context.Background(), fleet.RequestFrom(fleet.Caller{Principal: "test"}), "key-high", spec)
	if err != nil {
		t.Fatalf("replayed Create: %v", err)
	}
	if again.Pins == nil || again.Pins.Effort == nil {
		t.Fatalf("Pins = %+v, want an Effort entry", again.Pins)
	}
	p := again.Pins.Effort
	if p.Honoured != nil || p.Applied != "" {
		t.Errorf("pin = %+v, want unresolved with no applied value — the effort was never checked", p)
	}
	if p.Evidence == "" {
		t.Error("Evidence is empty; an unresolved pin must say why")
	}
}

// muster #710 (the test #657 left out): the effort a create pinned survives a
// driver restart. The effort lives in the session record, so a Send from a driver
// that came back over the same state directory must still carry `variant` in its
// prompt body — otherwise the pinned effort is silently dropped the moment the
// service restarts, the way it would be if a Send left the field off at all.
// Measured correct by hand on 1.19.6; this pins it.
func TestEffort_ASendAfterARestartCarriesTheVariant(t *testing.T) {
	state := t.TempDir()
	cwd := t.TempDir()
	plantCatalogWithVariants(t, cwd,
		map[string][]string{"deepseek": {"deepseek-v4-pro"}},
		nil,
		map[string]map[string][]string{"deepseek": {"deepseek-v4-pro": {"low", "high"}}})
	spec := fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Name: "t",
		Model: "deepseek/deepseek-v4-pro", Effort: "high", Prompt: "go"}

	d1 := newStateDriver(t, state)
	sess := mustCreate(t, d1, "k-restart", spec)
	known, _ := d1.wasSeen(sess.ID)
	// The stand-in appends every prompt body it is sent here, and the file lives
	// in the session's own data directory, which outlives the process (muster #371).
	prompts := filepath.Join(known.srv.dir, "xdg", "data", "fake-prompts.jsonl")
	if err := d1.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// A new driver over the same state directory finds the session again and
	// resumes it, record and all — including the effort it was created with.
	d2 := newStateDriver(t, state)
	t.Cleanup(func() { _ = d2.Shutdown() })
	if _, ok := listed(t, d2)[sess.ID]; !ok {
		t.Fatal("the session is not listed after the restart")
	}
	if _, err := d2.Send(context.Background(), testReq, fleet.SessionRef{ID: sess.ID}, "more",
		driver.SendOptions{Submit: true}); err != nil {
		t.Fatalf("Send after the restart: %v", err)
	}

	lines := promptLines(t, prompts)
	if len(lines) < 2 {
		t.Fatalf("the session sent %d prompts, want the create's and the Send's", len(lines))
	}
	var body struct {
		Variant string `json:"variant"`
	}
	if err := json.Unmarshal(lines[len(lines)-1], &body); err != nil {
		t.Fatalf("the last prompt body is not JSON: %v: %s", err, lines[len(lines)-1])
	}
	if body.Variant != "high" {
		t.Errorf("the Send after the restart carried variant %q, want \"high\": the pinned effort was dropped", body.Variant)
	}
}

// promptLines reads the non-empty lines a session's stand-in recorded, each one a
// prompt body it was sent.
func promptLines(t *testing.T, path string) [][]byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the recorded prompts: %v", err)
	}
	var out [][]byte
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		if len(bytes.TrimSpace(line)) > 0 {
			out = append(out, line)
		}
	}
	return out
}
