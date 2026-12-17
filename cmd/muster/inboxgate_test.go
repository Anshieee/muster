package main

import (
	"strings"
	"testing"
)

// muster #599: FLEET_INBOX_INDEX is deprecated and ignored. Set means one
// startup warning naming the deprecation; unset (the intended state) means
// nothing is logged.
func TestInboxIndexWarning(t *testing.T) {
	if got := inboxIndexWarning(""); got != "" {
		t.Fatalf("unset FLEET_INBOX_INDEX warned %q, want silence", got)
	}
	msg := inboxIndexWarning("/machine/local/index/dir")
	for _, want := range []string{"FLEET_INBOX_INDEX", "deprecated", "ignored", "inbox route", "unset", "index writer"} {
		if !strings.Contains(msg, want) {
			t.Errorf("startup warning must mention %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "/machine/local/index/dir") {
		t.Errorf("the warning must not echo the index path: %s", msg)
	}
}
