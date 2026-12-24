package e2efake

// One test binary plays two parts. Run by `go test` it is the test; run by a
// driver under a runtime's program name it is that runtime's scripted stand-in.
// A stamp file beside the program says which.

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stamp is what a copy of this binary reads to know it is a fake.
type stamp struct {
	// Fake names the registered fake program; Runtime the registered runtime it
	// plays.
	Fake    string `json:"fake"`
	Runtime string `json:"runtime"`
	// Dir is the case's scratch directory, where the fake leaves what the test
	// reads back.
	Dir      string   `json:"dir"`
	Scenario Scenario `json:"scenario"`
}

// stampSuffix names the stamp beside a fake's program.
const stampSuffix = ".stamp"

// requireEnv set to 1 turns every skip into a failure, for a job that must not
// go green by running nothing.
const requireEnv = "MUSTER_E2EFAKE_REQUIRE"

// skip is how every part of this package skips.
func skip(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv(requireEnv) == "1" {
		t.Fatalf("%s=1 and this would be skipped: %s", requireEnv, reason)
	}
	t.Skip(reason)
}

// fakes are the fake programs, by name. A runtime's file registers its own in
// init, so adding one edits no shared file.
var fakes = map[string]func(st stamp, args []string) int{}

func TestMain(m *testing.M) {
	if st, ok := readStamp(); ok {
		run, known := fakes[st.Fake]
		if !known {
			fmt.Fprintf(os.Stderr, "e2efake: no fake named %q\n", st.Fake)
			os.Exit(2)
		}
		os.Exit(run(st, os.Args[1:]))
	}
	// A driver's version probe execs this binary with the test's environment, and
	// a race-instrumented binary sleeps a second at exit unless told not to.
	os.Setenv("GORACE", withoutRaceExitSleep(os.Getenv("GORACE")))
	os.Exit(m.Run())
}

func readStamp() (stamp, bool) {
	exe, err := os.Executable()
	if err != nil {
		return stamp{}, false
	}
	raw, err := os.ReadFile(exe + stampSuffix)
	if err != nil {
		return stamp{}, false
	}
	var st stamp
	if err := json.Unmarshal(raw, &st); err != nil {
		fmt.Fprintf(os.Stderr, "e2efake: unreadable stamp: %v\n", err)
		os.Exit(2)
	}
	return st, true
}

// withoutRaceExitSleep keeps the parent's GORACE options but makes a child exit
// without the race runtime's default one-second flush sleep.
func withoutRaceExitSleep(opts string) string {
	fields := strings.Fields(opts)
	out := fields[:0]
	for _, f := range fields {
		if !strings.HasPrefix(f, "atexit_sleep_ms=") {
			out = append(out, f)
		}
	}
	return strings.Join(append(out, "atexit_sleep_ms=0"), " ")
}

// placeFake puts this test binary at dir/name, with the stamp beside it, and
// returns the path.
func placeFake(t *testing.T, dir, name string, st stamp) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+stampSuffix, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(exe, path); err != nil {
		if err := copyFile(exe, path); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
