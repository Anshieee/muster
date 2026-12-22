package main

import (
	"strings"
	"testing"
	"time"
)

// muster #677, through the real start: a retired key still set in the service's
// environment logs one warning naming the key, the release that stopped reading
// it and the issue that retired it, and never its value. This covers the call at
// start-up, not only the helper's rendering — the line is driven from the key
// table (envkeys.go), so a retirement needs no second edit to warn.
func TestServeWarnsForARetiredKey(t *testing.T) {
	const value = "/a/machine/local/index"
	_, sc := startServe(t,
		"FLEET_RUNTIME=none", "FLEET_TOKEN=secret", "FLEET_MACHINE=testbox",
		"FLEET_ADDR=127.0.0.1:0", "FLEET_LOG_FILE=",
		"FLEET_RUNTIME_OPENCODE=", "FLEET_STATE_DIR=", "FLEET_CONFIG=", "FLEET_PEERS=",
		"FLEET_INBOX_INDEX="+value)
	lines := scanLines(sc)

	deadline := time.After(20 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("the service exited before it logged the retired-key warning")
			}
			if !strings.Contains(l, "FLEET_INBOX_INDEX is set but ignored") {
				continue
			}
			for _, want := range []string{"since v0.28.1", "(#600)", "remove it from the unit"} {
				if !strings.Contains(l, want) {
					t.Errorf("the start-up warning must mention %q: %s", want, l)
				}
			}
			if strings.Contains(l, value) {
				t.Errorf("the start-up warning echoes the retired key's value: %s", l)
			}
			return
		case <-deadline:
			t.Fatal("no retired-key warning within 20s")
		}
	}
}
