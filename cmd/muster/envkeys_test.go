package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestEnvKeysMatchTheSource is the drift test issue #675 asks for: the binary
// reads a FLEET_* name this table does not carry, or the table carries an
// ordinary key nothing reads any more. It scans the non-test Go sources the way
// a compiler links them — every `os.Getenv`/`os.LookupEnv`/`getenv` call whose
// first argument is a FLEET_* literal — so a key read through the `getenv(name,
// fallback)` helper is seen as surely as a bare `os.Getenv`.
//
// Test-only gate variables (FLEET_TMUX_INTEGRATION, FLEET_OPENCODE_INTEGRATION)
// are deliberately out of scope: they are not settings of a running service, and
// the scan skips *_test.go for exactly that reason. The retired keys in the
// table are the reverse case: the point of a retired key is that the binary no
// longer reads it, so they are exempt from the "every entry is read" direction.
func TestEnvKeysMatchTheSource(t *testing.T) {
	root := moduleRoot(t)
	read := scanFleetReads(t, root)

	// Every name the binary reads must be in the table.
	for _, name := range sortedReadNames(read) {
		if _, ok := envKeyByName[name]; !ok {
			t.Errorf("the binary reads %s but envkeys.go does not list it", name)
		}
	}

	// Every non-retired entry must be read somewhere, so the table cannot keep a
	// key the code dropped.
	for _, k := range envKeys {
		if k.Class == envRetired {
			if _, ok := read[k.Name]; ok {
				t.Errorf("%s is listed as retired but the binary still reads it", k.Name)
			}
			continue
		}
		if _, ok := read[k.Name]; !ok {
			t.Errorf("%s is listed in envkeys.go but no non-test source reads it", k.Name)
		}
	}
}

// TestEnvKeysTableShape guards the table's own invariants: unique names, sorted
// for a reader, and a reference on every non-ordinary classification (an escape
// hatch's issue, a retired key's release).
func TestEnvKeysTableShape(t *testing.T) {
	seen := map[string]bool{}
	var names []string
	for _, k := range envKeys {
		if seen[k.Name] {
			t.Errorf("envkeys.go lists %s twice", k.Name)
		}
		seen[k.Name] = true
		names = append(names, k.Name)
		switch k.Class {
		case envEscape:
			if k.Issue == 0 {
				t.Errorf("escape hatch %s names no issue it is temporary for", k.Name)
			}
		case envRetired:
			if k.Since == "" {
				t.Errorf("retired key %s names no release that stopped reading it", k.Name)
			}
		}
	}
	if !sort.StringsAreSorted(names) {
		t.Errorf("envkeys.go is not sorted by name: %v", names)
	}
}

// TestRetiredKeyWarnings is issue #677's done-when at the unit: with a retired
// key set, start-up renders one line naming the key, the release that stopped
// reading it and the issue that retired it, and never its value; with nothing
// set (the intended state) there is nothing to log. It walks the table, so a key
// moved to envRetired is covered without another test.
func TestRetiredKeyWarnings(t *testing.T) {
	if got := retiredKeyWarnings(func(string) string { return "" }); len(got) != 0 {
		t.Fatalf("an environment with no retired key set warned %q, want silence", got)
	}

	for _, k := range envKeys {
		if k.Class != envRetired {
			continue
		}
		const value = "must-not-be-echoed"
		got := retiredKeyWarnings(func(name string) string {
			if name == k.Name {
				return value
			}
			return ""
		})
		if len(got) != 1 {
			t.Fatalf("%s set produced %d line(s) %q, want exactly one", k.Name, len(got), got)
		}
		line := got[0]
		for _, want := range []string{"muster: ", k.Name, "is set but ignored since " + k.Since, "remove it from the unit"} {
			if !strings.Contains(line, want) {
				t.Errorf("%s warning must mention %q: %s", k.Name, want, line)
			}
		}
		if k.Issue != 0 && !strings.Contains(line, fmt.Sprintf("(#%d)", k.Issue)) {
			t.Errorf("%s warning must name the issue that retired it (#%d): %s", k.Name, k.Issue, line)
		}
		if strings.Contains(line, value) {
			t.Errorf("%s warning echoes the value: %s", k.Name, line)
		}
	}
}

func TestDoctorEnvOverridesRow(t *testing.T) {
	row := func(pairs ...string) doctorRow {
		return checkEnvOverrides(doctorEnv{Environ: func() []string { return pairs }})
	}

	t.Run("a fixed escape hatch warns and names its value, issue and version", func(t *testing.T) {
		r := row("FLEET_TMUX_COMMAND_CHANNEL=off")
		if r.ID != "env.overrides" || r.Status != statusWarn {
			t.Fatalf("row = %+v, want a warn", r)
		}
		if !strings.Contains(r.Detail, "FLEET_TMUX_COMMAND_CHANNEL=off") || !strings.Contains(r.Detail, "#543") {
			t.Errorf("detail %q does not name the key, its value and #543", r.Detail)
		}
		// #543 was fixed in v0.23.2, so the row says the setting is no longer
		// needed — an operator must not read it as a reason to keep the setting.
		if !strings.Contains(r.Detail, "v0.23.2") || !strings.Contains(r.Detail, "no longer needed") {
			t.Errorf("detail %q does not say the setting is no longer needed since v0.23.2", r.Detail)
		}
		if len(r.Refs) != 1 || r.Refs[0] != 543 {
			t.Errorf("refs = %v, want [543]", r.Refs)
		}
	})

	t.Run("a retired key warns with the release that removed it", func(t *testing.T) {
		r := row("FLEET_INBOX_INDEX=1")
		if r.Status != statusWarn || !strings.Contains(r.Detail, "since v0.28.1") {
			t.Fatalf("row = %+v, want a warn naming v0.28.1", r)
		}
		if strings.Contains(r.Detail, "=1") {
			t.Errorf("detail %q prints a retired key's value", r.Detail)
		}
	})

	t.Run("an unrecognised FLEET_ name warns", func(t *testing.T) {
		r := row("FLEET_NO_SUCH_SETTING=1")
		if r.Status != statusWarn || !strings.Contains(r.Detail, "FLEET_NO_SUCH_SETTING") {
			t.Fatalf("row = %+v, want a warn naming the key", r)
		}
	})

	t.Run("layout-only passes with nothing to list", func(t *testing.T) {
		r := row("FLEET_STATE_DIR=/state", "FLEET_CONFIG=/state/config.json", "PATH=/bin")
		if r.Status != statusPass || !strings.Contains(r.Summary, "layout's variables") {
			t.Fatalf("row = %+v, want a quiet pass", r)
		}
	})

	t.Run("ordinary settings pass and are listed by name", func(t *testing.T) {
		r := row("FLEET_STATE_DIR=/state", "FLEET_MACHINE=m1", "FLEET_PEERS=p1:1.2.3.4:1")
		if r.Status != statusPass {
			t.Fatalf("row = %+v, want a pass", r)
		}
		if !strings.Contains(r.Detail, "FLEET_MACHINE") || !strings.Contains(r.Detail, "FLEET_PEERS") {
			t.Errorf("detail %q does not list the set keys", r.Detail)
		}
		if strings.Contains(r.Detail, "FLEET_STATE_DIR") {
			t.Errorf("detail %q lists a layout key", r.Detail)
		}
	})

	t.Run("a value is printed only for an escape hatch", func(t *testing.T) {
		r := row("FLEET_TMUX_COMMAND_CHANNEL=off", "FLEET_TOKEN=secret", "FLEET_NO_SUCH_SETTING=hidden")
		if r.Status != statusWarn {
			t.Fatalf("row = %+v, want a warn from the escape hatch", r)
		}
		if strings.Contains(r.Detail, "secret") || strings.Contains(r.Detail, "hidden") {
			t.Errorf("detail %q prints a value that is not an escape hatch's", r.Detail)
		}
	})
}

// moduleRoot returns the directory holding go.mod, found by walking up from the
// test's working directory (the package directory).
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no go.mod above %s", dir)
		}
		dir = parent
	}
}

// fleetReadRe finds the name argument of every read helper whose argument is a
// FLEET_* literal.
var fleetReadRe = regexp.MustCompile(`(?:os\.Getenv|os\.LookupEnv|getenv)\(\s*"(FLEET_[A-Z0-9_]+)"`)

// scanFleetReads walks the non-test Go sources under root and returns every
// FLEET_* name a read helper is given as a literal.
func scanFleetReads(t *testing.T, root string) map[string]bool {
	t.Helper()
	read := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			base := d.Name()
			if path != root && (strings.HasPrefix(base, ".") || base == "testdata" || base == "vendor" || base == "node_modules") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range fleetReadRe.FindAllStringSubmatch(string(raw), -1) {
			read[m[1]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scanning %s: %v", root, err)
	}
	return read
}

func sortedReadNames(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
