package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/state"
)

// muster #565: the humanProof block — how the file is read, judged at start, and
// what doctor says about each trust file.

func TestHumanProofConfig_ReadAndValidated(t *testing.T) {
	cfg := loadStartupDoc(t, startupDoc(map[string]any{"humanProof": map[string]any{"trust": []any{filepath.Join(t.TempDir(), "issuer-keys.json")}}}))
	if cfg.HumanProof == nil || len(cfg.HumanProof.Trust) != 1 {
		t.Fatalf("humanProof = %+v", cfg.HumanProof)
	}
	for name, hp := range map[string]any{
		"an empty list":    map[string]any{"trust": []any{}},
		"a relative path":  map[string]any{"trust": []any{"keys.json"}},
		"an unknown field": map[string]any{"trust": []any{filepath.Join(t.TempDir(), "a")}, "shared": true},
	} {
		path := filepath.Join(t.TempDir(), "fleet.json")
		putCfg(t, path, startupDoc(map[string]any{"humanProof": hp}))
		if _, err := loadConfig(path); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

func TestHumanProofConfig_ChangingItNeedsARestart(t *testing.T) {
	a := loadStartupDoc(t, startupDoc(nil))
	b := loadStartupDoc(t, startupDoc(map[string]any{"humanProof": map[string]any{"trust": []any{filepath.Join(t.TempDir(), "k.json")}}}))
	found := false
	for _, n := range restartOnly(a, b) {
		found = found || n == "humanProof"
	}
	if !found {
		t.Fatal("an edit of humanProof reads as applied while the service keeps the old files")
	}
}

// muster #604: humanProof.people must be an absolute path, like the trust
// files, so a relative one is a startup error rather than a silent no-op.
func TestHumanProofConfig_PeopleMustBeAbsolute(t *testing.T) {
	dir := t.TempDir()
	abs := loadStartupDoc(t, startupDoc(map[string]any{"humanProof": map[string]any{
		"trust":  []any{filepath.Join(dir, "keys.json")},
		"people": filepath.Join(dir, "people.json"),
	}}))
	if abs.HumanProof == nil || abs.HumanProof.People != filepath.Join(dir, "people.json") {
		t.Fatalf("people = %+v", abs.HumanProof)
	}
	path := filepath.Join(t.TempDir(), "fleet.json")
	putCfg(t, path, startupDoc(map[string]any{"humanProof": map[string]any{
		"trust":  []any{filepath.Join(dir, "keys.json")},
		"people": "people.json",
	}}))
	if _, err := loadConfig(path); err == nil {
		t.Error("a relative people path loaded")
	}
}

func TestHumanProofDoctor_PeopleRow(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0o600)
		return p
	}
	good := write("good.json", `{"v":1,"count":2,"people":[{"id":"a","name":"Ada"},{"id":"b","name":"Grace"}]}`)
	for _, tc := range []struct {
		name string
		path string
		want rowStatus
	}{
		{"two named people", good, statusPass},
		{"cannot be read", filepath.Join(dir, "missing.json"), statusWarn},
		{"more than one person, none named", write("none.json", `{"v":1,"count":2,"people":[]}`), statusWarn},
		{"names but count is one", write("one.json", `{"v":1,"count":1,"people":[{"id":"a","name":"Ada"},{"id":"b","name":"Grace"}]}`), statusWarn},
		{"two ids, one name", write("clash.json", `{"v":1,"count":2,"people":[{"id":"a","name":"Ada"},{"id":"b","name":"Ada"}]}`), statusWarn},
		{"a name that renders to nothing", write("empty.json", `{"v":1,"count":2,"people":[{"id":"a","name":"\u200b"}]}`), statusWarn},
	} {
		rows := checkHumanProofPeople(tc.path)
		if len(rows) != 1 || rows[0].Status != tc.want || rows[0].ID != "humanProof.people" {
			t.Errorf("%s: rows = %+v, want one %s row", tc.name, rows, tc.want)
		}
	}
}

// The people-file row names an entry by its position and never echoes the id or
// the name the file holds (plan step 7, ADR 604 item 10): a doctor row is not
// the place the operator's content is printed. This covers every branch that
// could carry content: two ids that render alike, a name that renders to
// nothing, and a repeated id — whose parse error reaches the service log too.
func TestHumanProofDoctor_PeopleRowNamesNoContent(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name    string
		path    string
		secrets []string
	}{
		{"two ids render alike",
			write("clash.json", `{"v":1,"count":2,"people":[{"id":"id-ada","name":"Ada"},{"id":"id-two","name":"Ada"}]}`),
			[]string{"id-ada", "id-two", "Ada"}},
		{"a name that renders to nothing",
			write("empty.json", `{"v":1,"count":2,"people":[{"id":"secret-id","name":"\u200b"}]}`),
			[]string{"secret-id"}},
		{"a repeated id",
			write("dup.json", `{"v":1,"count":2,"people":[{"id":"dup-id","name":"One"},{"id":"dup-id","name":"Two"}]}`),
			[]string{"dup-id", "One", "Two"}},
	} {
		rows := checkHumanProofPeople(tc.path)
		if len(rows) != 1 {
			t.Fatalf("%s: rows = %+v, want one row", tc.name, rows)
		}
		line := rows[0].Summary + "\n" + rows[0].Detail
		for _, secret := range tc.secrets {
			if strings.Contains(line, secret) {
				t.Errorf("%s: row echoes %q:\n%s", tc.name, secret, line)
			}
		}
	}
}

// configureHumanProof must be safe with no humanProof block and with one, and it
// must actually hand the people file to the service — the start-up wiring the
// feature depends on. The people half is read back from the service itself
// (PeopleStatus), so deleting the SetPeople call turns this red; a log line
// alone would not.
func TestConfigureHumanProof_WiresTrustAndPeople(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := service.NewWithState("owner", st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	var logBuf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(prev) })

	// No block: nothing is wired, so the service has no people reader at all.
	configureHumanProof(svc, &fileConfig{})
	if got := svc.PeopleStatus(); got.Path != "" || got.Count != 0 || len(got.People) != 0 {
		t.Errorf("a service with no humanProof block has a people reader: %+v", got)
	}

	// Trust and people together: the people file is wired, and the service reads
	// its content back (two people, one per entry).
	dir := t.TempDir()
	pp := filepath.Join(dir, "people.json")
	if err := os.WriteFile(pp, []byte(`{"v":1,"count":2,"people":[{"id":"boss","name":"Ada"},{"id":"other","name":"Grace"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logBuf.Reset()
	configureHumanProof(svc, &fileConfig{HumanProof: &humanProofConfig{
		Trust:  []string{filepath.Join(dir, "keys.json")},
		People: pp,
	}})
	if got := logBuf.String(); !strings.Contains(got, "signed human proofs trusted from 1 key list(s)") {
		t.Errorf("the trust list was not wired: %q", got)
	}
	got := svc.PeopleStatus()
	if got.Path != pp || got.Count != 2 || len(got.People) != 2 || got.Err != nil {
		t.Errorf("the people file %s was not wired into the service: %+v", pp, got)
	}
}

func TestHumanProofDoctor_OneRowPerFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	os.WriteFile(good, []byte(`{"v":1,"keys":[{"alg":"ed25519","publicKey":"MCowBQYDK2VwAyEA11l5O7wTooGagnx2rbb7qKSa7gB_SfLQmS2ZuCWtLEg"}]}`), 0o600)
	empty := filepath.Join(dir, "empty.json")
	os.WriteFile(empty, []byte(`{"v":1,"keys":[]}`), 0o600)
	rows := checkHumanProof([]string{good, empty, filepath.Join(dir, "missing.json")})
	want := []rowStatus{statusPass, statusWarn, statusFail}
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v", rows)
	}
	for i, r := range rows {
		if r.Status != want[i] || !strings.HasPrefix(r.ID, "humanProof.") {
			t.Errorf("row %d = %+v, want %s", i, r, want[i])
		}
	}
}
