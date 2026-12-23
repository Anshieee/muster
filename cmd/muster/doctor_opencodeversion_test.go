package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// muster #667, #704: the runtime.opencode.version row reads the version
// `opencode --version` reports and judges it against the supported set the driver
// names. The version text is handed in, never the machine's own binary; the set
// comes from the driver (opencode.JudgeRuntimeVersion), so this row and the
// running service cannot disagree. muster #704 admits exactly 2.6.6, so the row
// passes for it and still fails for its neighbours on the 2.x line.
func TestCheckOpencodeVersion(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "no-such-opencode")
	say := func(out string, err error) func(context.Context, string) (string, error) {
		return func(context.Context, string) (string, error) { return out, err }
	}
	for _, tc := range []struct {
		name    string
		enabled bool
		bin     string
		ver     func(context.Context, string) (string, error)
		want    rowStatus
		summary string
	}{
		{"not enabled is left to the runtime row", false, exe, say("fake-opencode 1.19.6", nil), statusSkip, "not enabled"},
		{"no opencode to ask is left to the runtime row", true, missing, say("fake-opencode 1.19.6", nil), statusSkip, "runtime.opencode row"},
		{"a supported version passes", true, exe, say("fake-opencode 1.19.6", nil), statusPass, "1.19.6"},
		{"the admitted 2.x build passes", true, exe, say("fake-opencode 2.6.6", nil), statusPass, "2.6.6"},
		{"a 2.x line outside the set fails and names the set", true, exe, say("fake-opencode 2.6.5", nil), statusFail, "2.6.5"},
		{"an unparseable line is unknown, not a failure", true, exe, say("stand-in 1.0", nil), statusUnknown, "not recognised"},
		{"a binary that will not answer is unknown", true, exe, say("", errors.New("exit status 1")), statusUnknown, "could not run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := doctorOpencodeVersion
			doctorOpencodeVersion = tc.ver
			defer func() { doctorOpencodeVersion = old }()
			row := checkOpencodeVersion(context.Background(), tc.enabled, tc.bin, time.Second)
			if row.ID != "runtime.opencode.version" {
				t.Errorf("id = %q", row.ID)
			}
			if row.Status != tc.want {
				t.Errorf("status = %s, want %s (%s)", row.Status, tc.want, row.Summary)
			}
			if !strings.Contains(row.Summary, tc.summary) {
				t.Errorf("summary = %q, want it to contain %q", row.Summary, tc.summary)
			}
			if tc.want == statusFail {
				for _, want := range []string{"1.19.4", "2.0.0", "2.6.6"} {
					if !strings.Contains(row.Summary, want) {
						t.Errorf("a failure must name the supported set; summary = %q, want %q", row.Summary, want)
					}
				}
				if strings.Contains(row.Summary, exe) || strings.Contains(row.Detail, exe) {
					t.Errorf("the row must never name the path; summary=%q detail=%q", row.Summary, row.Detail)
				}
			}
		})
	}
}

// A binary that will not answer names the PATH variable, never the path itself.
func TestCheckOpencodeVersion_RedactsThePath(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	old := doctorOpencodeVersion
	doctorOpencodeVersion = func(context.Context, string) (string, error) {
		return "", fmt.Errorf("could not exec %s: permission denied", exe)
	}
	defer func() { doctorOpencodeVersion = old }()

	row := checkOpencodeVersion(context.Background(), true, exe, time.Second)
	if strings.Contains(row.Detail, exe) {
		t.Errorf("detail = %q, want the path redacted", row.Detail)
	}
	if !strings.Contains(row.Detail, "FLEET_OPENCODE_BIN") {
		t.Errorf("detail = %q, want it to name the variable instead", row.Detail)
	}
}

// The row is part of a doctor run, and a row named in --skip is not computed at
// all — the row runs the binary, and --skip must mean it does not.
func TestDoctorRunsTheOpencodeVersionRow(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	old := doctorOpencodeVersion
	doctorOpencodeVersion = func(context.Context, string) (string, error) { return "fake-opencode 2.6.5", nil }
	defer func() { doctorOpencodeVersion = old }()

	vars := map[string]string{"FLEET_RUNTIME_OPENCODE": "1", "FLEET_OPENCODE_BIN": exe, "FLEET_STATE_DIR": t.TempDir()}
	rows := runChecks(context.Background(), testDoctorEnv(vars))
	if r := rowByID(t, rows, "runtime.opencode.version"); r.Status != statusFail {
		t.Fatalf("2.6.5: status = %s, want fail", r.Status)
	}

	env := testDoctorEnv(vars)
	env.Skip = map[string]bool{"runtime.opencode.version": true}
	rows = runChecks(context.Background(), env)
	if r := rowByID(t, rows, "runtime.opencode.version"); r.Status != statusSkip {
		t.Fatalf("--skip: status = %s, want skip", r.Status)
	}
}
