package nextturn

// The terminal runtime's half: what the engine's hooks do with a session's
// spool (muster #749, docs/adr/749).
//
// Measured on the engine this was written against:
//
//   - `UserPromptSubmit` and `PostToolUse` hooks may add `additionalContext`,
//     which reaches the model with that prompt or that tool result;
//   - one hook's output over ContextCap characters is written to a file and
//     only a preview is shown;
//   - a prompt typed while a turn runs fires `UserPromptSubmit` when it is
//     QUEUED, carrying the running turn's prompt id, and its context is dropped
//     if the person takes the prompt back;
//   - context that did reach the model is in the transcript, as an attachment
//     of type `hook_additional_context`;
//   - a sub-agent's tool calls carry `agent_id`.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	fleet "github.com/futurelastic/muster"
)

// ContextCap is the most characters one hook's context may hold and still reach
// the model whole.
const ContextCap = 10000

// MaxMessageChars is the longest one message's block may be: the cap less the
// header every batch opens with, with room to spare.
const MaxMessageChars = ContextCap - 400

const (
	readyName  = "ready"
	promptName = "prompt"
)

// Header opens a batch and carries its marker.
func Header(marker string) string {
	return "Messages from other sessions that waited for this turn, oldest first. " +
		"Each opens with a line naming its sender. [" + marker + "]"
}

// Chars is a string's length as the engine counts it.
func Chars(s string) int { return len(utf16.Encode([]rune(s))) }

// Render is the context one batch adds.
func Render(marker string, msgs []Message) string {
	var b strings.Builder
	b.WriteString(Header(marker))
	for _, m := range msgs {
		b.WriteString("\n\n")
		b.WriteString(m.Text)
	}
	return b.String()
}

// HookInput is what the engine hands a hook on stdin, as far as this reads it.
type HookInput struct {
	Event      string `json:"hook_event_name"`
	PromptID   string `json:"prompt_id"`
	Transcript string `json:"transcript_path"`
	AgentID    string `json:"agent_id"`
}

// Ready reports whether the session's hooks have been seen to run.
func (s Spool) Ready() bool {
	_, err := os.Stat(filepath.Join(s.Dir, readyName))
	return err == nil
}

// Hook does one hook call's work and returns what to print, nil for nothing.
func (s Spool) Hook(in HookInput, now time.Time) []byte {
	// The directory is made by the service before the session starts. A hook
	// that finds none has nothing to do, and makes none.
	if _, err := os.Stat(s.Dir); err != nil {
		return nil
	}
	_ = os.WriteFile(filepath.Join(s.Dir, readyName), nil, 0o600)
	// A sub-agent's context is not the session's.
	if in.AgentID != "" {
		return nil
	}
	switch in.Event {
	case "UserPromptSubmit":
		last := s.lastPrompt()
		if in.PromptID != "" && in.PromptID == last {
			// Queued behind the running turn: the person may still take it
			// back. A tool result or the next turn takes the batch.
			return nil
		}
		s.setPrompt(in.PromptID)
		s.reconcile(in.PromptID)
		return s.offer(in, now)
	case "PostToolUse":
		s.setPrompt(in.PromptID)
		return s.offer(in, now)
	}
	return nil
}

func (s Spool) lastPrompt() string {
	raw, err := os.ReadFile(filepath.Join(s.Dir, promptName))
	if err != nil {
		return ""
	}
	return string(raw)
}

func (s Spool) setPrompt(id string) {
	if id != "" {
		_ = writeFile(filepath.Join(s.Dir, promptName), []byte(id))
	}
}

// reconcile settles, at the start of a new turn, what earlier turns were
// handed: what the transcript shows arrived, and what it does not show goes
// back to wait.
func (s Spool) reconcile(turn string) {
	for _, t := range s.Claimed() {
		if t.Turn != "" && t.Turn == turn {
			continue
		}
		if t.Marker == "" || t.Transcript == "" {
			continue
		}
		shown, err := shownIn(t.Transcript, t.Offset, t.Marker)
		switch {
		case shown:
			_ = s.Finish(t.ID, fleet.OutcomeDelivered, "")
		case err != nil:
			// Not readable now: leave it for a later look.
		case t.Offers >= MaxOffers:
			_ = s.Finish(t.ID, fleet.OutcomeUnknown,
				"it was handed to the session and the transcript does not show it arrived; it is not sent again")
		default:
			_ = s.Return(t)
		}
	}
}

// offer claims what fits and renders it.
func (s Spool) offer(in HookInput, now time.Time) []byte {
	if s.Waiting() == 0 {
		return nil
	}
	claim := Taken{Marker: NewID("nt_"), Transcript: in.Transcript, Turn: in.PromptID}
	if in.Transcript != "" {
		if info, err := os.Stat(in.Transcript); err == nil {
			claim.Offset = info.Size()
		}
	}
	got := s.Take(now, claim, func(taken []Message, next Message) bool {
		return Chars(Render(claim.Marker, append(append([]Message(nil), taken...), next))) <= ContextCap
	})
	if len(got) == 0 {
		return nil
	}
	out, err := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName":     in.Event,
		"additionalContext": Render(claim.Marker, got),
	}})
	if err != nil {
		return nil
	}
	if in.Transcript == "" {
		for _, m := range got {
			_ = s.Finish(m.ID, fleet.OutcomeQueued, "the runtime keeps no transcript to confirm it arrived")
		}
	}
	return out
}

// Confirm settles every claimed message the transcript now shows arrived.
func (s Spool) Confirm() {
	for _, t := range s.Claimed() {
		if t.Marker == "" || t.Transcript == "" {
			continue
		}
		if shown, _ := shownIn(t.Transcript, t.Offset, t.Marker); shown {
			_ = s.Finish(t.ID, fleet.OutcomeDelivered, "")
		}
	}
}

var contextAttachment = []byte(`"type":"hook_additional_context"`)

// shownIn reports whether the transcript records marker as context the model was
// given, at or after offset. The error says the transcript could not be read,
// which is not an answer.
func shownIn(path string, offset int64, marker string) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && offset > info.Size() {
		offset = 0 // the file was rewritten shorter
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return false, err
	}
	r := bufio.NewReader(f)
	want := []byte(marker)
	for {
		line, err := r.ReadBytes('\n')
		if bytes.Contains(line, contextAttachment) && bytes.Contains(line, want) {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}
