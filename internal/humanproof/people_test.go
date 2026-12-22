package humanproof

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePeople(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParsePeople(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    peopleSnapshot
		wantErr bool
	}{
		{
			name: "count and names",
			raw:  `{"v":1,"count":2,"people":[{"id":"p1","name":"Alice"},{"id":"p2","name":"Bob"}]}`,
			want: peopleSnapshot{count: 2, byID: map[string]string{"p1": "Alice", "p2": "Bob"},
				listed: []Person{{ID: "p1", Name: "Alice"}, {ID: "p2", Name: "Bob"}}},
		},
		{
			name: "count absent means one",
			raw:  `{"v":1,"people":[{"id":"p1","name":"Alice"}]}`,
			want: peopleSnapshot{count: 1, byID: map[string]string{"p1": "Alice"},
				listed: []Person{{ID: "p1", Name: "Alice"}}},
		},
		{
			name: "no people listed",
			raw:  `{"v":1,"count":2}`,
			want: peopleSnapshot{count: 2, byID: map[string]string{}, listed: []Person{}},
		},
		{
			name: "list keeps the file's order",
			raw:  `{"v":1,"count":2,"people":[{"id":"zeta","name":"Z"},{"id":"alpha","name":"A"}]}`,
			want: peopleSnapshot{count: 2, byID: map[string]string{"zeta": "Z", "alpha": "A"},
				listed: []Person{{ID: "zeta", Name: "Z"}, {ID: "alpha", Name: "A"}}},
		},
		{name: "missing v", raw: `{"count":2}`, wantErr: true},
		{name: "wrong v", raw: `{"v":2,"count":2}`, wantErr: true},
		{name: "count below one", raw: `{"v":1,"count":0}`, wantErr: true},
		{name: "unknown field", raw: `{"v":1,"count":2,"peple":[]}`, wantErr: true},
		{name: "empty id", raw: `{"v":1,"count":2,"people":[{"id":"","name":"x"}]}`, wantErr: true},
		{name: "repeated id", raw: `{"v":1,"count":2,"people":[{"id":"p","name":"x"},{"id":"p","name":"y"}]}`, wantErr: true},
		{name: "trailing data", raw: `{"v":1,"count":2}{}`, wantErr: true},
		{name: "not json", raw: `nope`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePeople([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parsePeople(%s) = %+v, want an error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parsePeople(%s): %v", tc.raw, err)
			}
			if got.count != tc.want.count {
				t.Errorf("count = %d, want %d", got.count, tc.want.count)
			}
			if len(got.byID) != len(tc.want.byID) {
				t.Errorf("byID = %v, want %v", got.byID, tc.want.byID)
			}
			for id, name := range tc.want.byID {
				if got.byID[id] != name {
					t.Errorf("byID[%q] = %q, want %q", id, got.byID[id], name)
				}
			}
			if len(got.listed) != len(tc.want.listed) {
				t.Fatalf("listed = %+v, want %+v", got.listed, tc.want.listed)
			}
			for i := range tc.want.listed {
				if got.listed[i] != tc.want.listed[i] {
					t.Errorf("listed[%d] = %+v, want %+v", i, got.listed[i], tc.want.listed[i])
				}
			}
		})
	}
}

// The parse error that reaches the service log refers to the entries by
// position: the id and the name are the operator's own content and are not
// echoed back (muster #604).
func TestParsePeople_RepeatedIdErrorNamesPositionsNotContent(t *testing.T) {
	_, err := parsePeople([]byte(`{"v":1,"count":2,"people":[{"id":"secret-id","name":"Secret Name"},{"id":"secret-id","name":"Other"}]}`))
	if err == nil {
		t.Fatal("a repeated id parsed")
	}
	msg := err.Error()
	if strings.Contains(msg, "secret-id") || strings.Contains(msg, "Secret Name") {
		t.Errorf("error = %q, want the entries named by position only", msg)
	}
	if !strings.Contains(msg, "people[1]") || !strings.Contains(msg, "people[0]") {
		t.Errorf("error = %q, want both positions named", msg)
	}
}

// A reader with no file at all answers one unnamed person: the feature is off.
func TestPeople_MissingIsOneUnnamed(t *testing.T) {
	p := NewPeople(filepath.Join(t.TempDir(), "absent.json"))
	count, name, found := p.Lookup("p1")
	if count != 1 || name != "" || found {
		t.Fatalf("Lookup = (%d, %q, %v), want (1, \"\", false)", count, name, found)
	}
	if st := p.Status(); st.Err == nil || st.Count != 1 || len(st.People) != 0 {
		t.Fatalf("Status = %+v, want an error with count 1 and nobody listed", st)
	}
}

func TestPeople_Lookup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "people.json")
	writePeople(t, path, `{"v":1,"count":2,"people":[{"id":"p1","name":"Alice"}]}`)
	p := NewPeople(path)

	if count, name, found := p.Lookup("p1"); count != 2 || name != "Alice" || !found {
		t.Fatalf("Lookup(listed) = (%d, %q, %v), want (2, Alice, true)", count, name, found)
	}
	if count, name, found := p.Lookup("nope"); count != 2 || name != "" || found {
		t.Fatalf("Lookup(unlisted) = (%d, %q, %v), want (2, \"\", false)", count, name, found)
	}
}

// The file is re-read when it changes: the line appears, then disappears, with
// no restart. Sizes differ so the change is seen even with coarse clocks.
func TestPeople_ReloadedOnChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "people.json")
	writePeople(t, path, `{"v":1,"count":1}`)
	p := NewPeople(path)
	if count, _, _ := p.Lookup("p1"); count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}

	writePeople(t, path, `{"v":1,"count":2,"people":[{"id":"p1","name":"Alice"}]}`)
	if count, name, found := p.Lookup("p1"); count != 2 || name != "Alice" || !found {
		t.Fatalf("after edit Lookup = (%d, %q, %v), want (2, Alice, true)", count, name, found)
	}

	writePeople(t, path, `{"v":1,"count":1,"people":[]}`)
	if count, _, found := p.Lookup("p1"); count != 1 || found {
		t.Fatalf("after reverting Lookup = (%d, _, %v), want (1, _, false)", count, found)
	}
}

// A good file replaced with an invalid one keeps the last good content, and the
// status says why the file is broken.
func TestPeople_InvalidKeepsLastGood(t *testing.T) {
	path := filepath.Join(t.TempDir(), "people.json")
	writePeople(t, path, `{"v":1,"count":2,"people":[{"id":"p1","name":"Alice"}]}`)
	p := NewPeople(path)
	if _, _, found := p.Lookup("p1"); !found {
		t.Fatal("setup: p1 not found")
	}

	writePeople(t, path, `{"v":1,"count":2,"people":[{"id":"p1"}]} trailing`)
	if count, name, found := p.Lookup("p1"); count != 2 || name != "Alice" || !found {
		t.Fatalf("after invalid edit Lookup = (%d, %q, %v), want the last good (2, Alice, true)", count, name, found)
	}
	if st := p.Status(); st.Err == nil {
		t.Fatal("Status.Err = nil, want the invalid read reported")
	}
}

func TestPeople_TooLargeIsInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "people.json")
	big := make([]byte, maxPeopleFileBytes+1)
	for i := range big {
		big[i] = ' '
	}
	writePeople(t, path, string(big))
	p := NewPeople(path)
	if _, _, found := p.Lookup("p1"); found {
		t.Fatal("a file over the size limit named somebody")
	}
	if st := p.Status(); st.Err == nil || st.Count != 1 {
		t.Fatalf("Status = %+v, want an error and count 1", st)
	}
}
