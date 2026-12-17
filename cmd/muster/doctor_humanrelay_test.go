package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// muster #599: FLEET_INBOX_INDEX is set but unused, so the #196 principal-table
// requirement is retired. The principals.human-relay row remains as a skip
// explaining that it is no longer an inbox requirement.
func TestDoctorHumanRelayRowIsRetired(t *testing.T) {
	dir := t.TempDir()
	bin := executable(t, dir)
	index := filepath.Join(dir, "index")
	if err := os.Mkdir(index, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := writeTestConfig(t, t.TempDir(), []testPrincipal{
		{Name: "sup", Token: "a", Grants: grants(supervisorList)},
	}, nil)

	cases := []struct {
		name string
		vars map[string]string
		want string
	}{
		{"index and table", map[string]string{"FLEET_CONFIG": cfg, "FLEET_INBOX_INDEX": index, "FLEET_TMUX_BIN": bin}, "retired"},
		{"index and single token no table", map[string]string{"FLEET_TOKEN": "t", "FLEET_INBOX_INDEX": index, "FLEET_TMUX_BIN": bin}, "set but unused"},
		{"no index", map[string]string{"FLEET_TMUX_BIN": bin}, "retired"},
		{"stub runtime", map[string]string{"FLEET_INBOX_INDEX": index, "FLEET_RUNTIME": "stub"}, "has no inbox delivery path"},
		{"config fails", map[string]string{
			"FLEET_CONFIG":      filepath.Join(t.TempDir(), "missing.json"),
			"FLEET_INBOX_INDEX": index, "FLEET_TMUX_BIN": bin,
		}, "config.load"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]string{"FLEET_MACHINE": "m1"}
			for k, v := range tc.vars {
				vars[k] = v
			}
			row := rowByID(t, runChecks(context.Background(), testDoctorEnv(vars)), "principals.human-relay")
			if row.Status != statusSkip || !strings.Contains(row.Summary, tc.want) {
				t.Fatalf("got %+v, want skip mentioning %q", row, tc.want)
			}
			hasRef := func(n int) bool {
				for _, r := range row.Refs {
					if r == n {
						return true
					}
				}
				return false
			}
			if !hasRef(599) {
				t.Errorf("row must cite the deprecation (#599): %+v", row.Refs)
			}
		})
	}
}

// The index variable is never a requirement and does not stop the run or the
// service: even single-token mode with an index gets rows, not a fatal gate.
func TestDoctorSingleTokenIndexIsNotARefusal(t *testing.T) {
	_, bin, index := humanRelayFixture(t)
	row := rowByID(t, runChecks(context.Background(), testDoctorEnv(map[string]string{
		"FLEET_MACHINE": "m1", "FLEET_TOKEN": "t", "FLEET_INBOX_INDEX": index, "FLEET_TMUX_BIN": bin,
	})), "principals.human-relay")
	if row.Status != statusSkip {
		t.Fatalf("single-token with an index = %+v, want skip", row)
	}
	if indexRow := rowByID(t, runChecks(context.Background(), testDoctorEnv(map[string]string{
		"FLEET_MACHINE": "m1", "FLEET_TOKEN": "t", "FLEET_INBOX_INDEX": index, "FLEET_TMUX_BIN": bin,
	})), "inbox.index"); indexRow.Status != statusWarn || !strings.Contains(indexRow.Summary, "set but unused") {
		t.Fatalf("inbox.index = %+v, want warn naming set but unused", indexRow)
	}
}

func humanRelayFixture(t *testing.T) (dir, bin, index string) {
	t.Helper()
	dir = t.TempDir()
	bin = executable(t, dir)
	index = filepath.Join(dir, "index")
	if err := os.Mkdir(index, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir, bin, index
}
