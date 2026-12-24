package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/nextturn"
)

// muster #749: the command a session's hooks run.
func TestNextTurnHookGivesWhatWaitsAndNeverFails(t *testing.T) {
	spool := nextturn.Spool{Dir: t.TempDir()}
	if err := spool.Stage(nextturn.Message{ID: "h", Seq: 1, Text: "[from: x]\nhello",
		ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	in := strings.NewReader(`{"hook_event_name":"UserPromptSubmit","prompt_id":"p","extra":{"a":1}}`)
	if code := runNextTurnHook([]string{"--dir", spool.Dir}, in, &out); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out.String(), "additionalContext") || !strings.Contains(out.String(), "hello") || !spool.Ready() {
		t.Fatalf("printed %q", out.String())
	}
	// An error would be shown to the person, or block their prompt.
	for _, c := range []struct {
		args []string
		in   string
	}{{nil, "{}"}, {[]string{"--nope"}, "{}"}, {[]string{"--dir", spool.Dir}, "not json"}, {[]string{"--dir", "/nonexistent"}, "{}"}} {
		out.Reset()
		if code := runNextTurnHook(c.args, strings.NewReader(c.in), &out); code != 0 || out.Len() != 0 {
			t.Errorf("%v: exit %d, printed %q", c.args, code, out.String())
		}
	}
}
