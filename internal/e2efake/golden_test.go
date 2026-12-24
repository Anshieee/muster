package e2efake

// The two reads, normalised, and the goldens they are compared with. There is no
// flag that rewrites a golden: a mismatch prints the whole document, and a
// person puts it in the file with its reason in that folder's CHANGES.md.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goldenRoot = "testdata/golden"

// The read routes' fields, listed here on purpose: a field this list does not
// hold fails the read, so a new one is looked at and not passed over.
type (
	normTool struct {
		ID     string          `json:"id"`
		Name   string          `json:"name"`
		Input  json.RawMessage `json:"input,omitempty"`
		Result string          `json:"result,omitempty"`
		Status string          `json:"status,omitempty"`
	}
	normSender struct {
		Kind        string `json:"kind"`
		Name        string `json:"name,omitempty"`
		Machine     string `json:"machine,omitempty"`
		Session     string `json:"session,omitempty"`
		Person      string `json:"person,omitempty"`
		ClaimsRelay bool   `json:"claimsRelay,omitempty"`
	}
	normMessage struct {
		At        string    `json:"at"`
		Kind      string    `json:"kind"`
		Role      string    `json:"role"`
		Text      string    `json:"text,omitempty"`
		Tool      *normTool `json:"tool,omitempty"`
		Parent    string    `json:"parent,omitempty"`
		Model     string    `json:"model,omitempty"`
		Media     string    `json:"media,omitempty"`
		Error     string    `json:"error,omitempty"`
		Truncated bool      `json:"truncated,omitempty"`
		// muster #738: who sent a delivered entry, and the label line in it.
		Sender    *normSender `json:"sender,omitempty"`
		LabelLine string      `json:"labelLine,omitempty"`
	}
	normRecord struct {
		Messages []normMessage `json:"messages"`
		Next     string        `json:"next"`
		Format   int           `json:"format"`
		HasOlder bool          `json:"hasOlder,omitempty"`
		Prev     string        `json:"prev,omitempty"`
	}
	normTurn struct {
		At        string `json:"at"`
		Text      string `json:"text"`
		Truncated bool   `json:"truncated,omitempty"`
	}
	normTurns struct {
		Turns []normTurn `json:"turns"`
		Next  string     `json:"next"`
	}
	normDoc struct {
		Record normRecord `json:"record"`
		Turns  normTurns  `json:"turns"`
	}
)

func strict(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

// normalise puts a reading in a form two runs agree on: ids and cursors become
// placeholders in order of first appearance, a time becomes whether there is
// one, and the scratch directory its name.
func normalise(r rawReading, scratch string) ([]byte, error) {
	var doc normDoc
	if err := strict(r.record, &doc.Record); err != nil {
		return nil, fmt.Errorf("record: %w: %s", err, r.record)
	}
	if err := strict(r.turns, &doc.Turns); err != nil {
		return nil, fmt.Errorf("turns: %w: %s", err, r.turns)
	}
	seen := map[string]string{}
	name := func(kind, v string) string {
		if v == "" {
			return ""
		}
		if n, ok := seen[kind+" "+v]; ok {
			return n
		}
		count := 1
		for k := range seen {
			if strings.HasPrefix(k, kind+" ") {
				count++
			}
		}
		n := fmt.Sprintf("<%s%d>", kind, count)
		seen[kind+" "+v] = n
		return n
	}
	at := func(v string) string {
		if v == "" || strings.HasPrefix(v, "0001-") {
			return "absent"
		}
		return "present"
	}
	clean := func(v string) string { return strings.ReplaceAll(v, scratch, "<scratch>") }
	rec := &doc.Record
	for i := range rec.Messages {
		m := &rec.Messages[i]
		m.At, m.Text = at(m.At), clean(m.Text)
		m.Parent, m.Media = name("id", m.Parent), name("media", m.Media)
		if m.Tool != nil {
			m.Tool.ID, m.Tool.Result = name("id", m.Tool.ID), clean(m.Tool.Result)
			if m.Tool.Input != nil {
				m.Tool.Input = json.RawMessage(clean(string(m.Tool.Input)))
			}
		}
	}
	rec.Next, rec.Prev = name("cursor", rec.Next), name("cursor", rec.Prev)
	for i := range doc.Turns.Turns {
		t := &doc.Turns.Turns[i]
		t.At, t.Text = at(t.At), clean(t.Text)
	}
	doc.Turns.Next = name("cursor", doc.Turns.Next)
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	err := enc.Encode(doc)
	return out.Bytes(), err
}

// unixLines undoes a checkout that rewrote line ends.
func unixLines(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }

func compareGolden(t *testing.T, runtime, name string, doc []byte) {
	t.Helper()
	path := filepath.Join(goldenRoot, runtime, name+".json")
	want, err := os.ReadFile(path)
	switch {
	case err != nil:
		t.Errorf("no golden at %s (%v); the reading is:\n%s", path, err, doc)
	case !bytes.Equal(unixLines(want), doc):
		t.Errorf("the reading differs from %s; it is:\n%s", path, doc)
	}
}

// TestGoldenReasons holds every golden to a line of its folder's CHANGES.md:
// `<file> <sha256> <reason>`.
func TestGoldenReasons(t *testing.T) {
	folders, err := os.ReadDir(goldenRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, folder := range folders {
		if !folder.IsDir() {
			continue
		}
		dir := filepath.Join(goldenRoot, folder.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "CHANGES.md"))
		if err != nil {
			t.Error(err)
			continue
		}
		listed := map[string]bool{}
		for _, line := range strings.Split(string(unixLines(raw)), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || !strings.HasSuffix(fields[0], ".json") {
				continue
			}
			file := fields[0]
			if listed[file] {
				t.Errorf("%s/CHANGES.md lists %s twice", dir, file)
			}
			listed[file] = true
			if len(fields) < 3 {
				t.Errorf("%s/CHANGES.md: %s has no hash and reason", dir, file)
				continue
			}
			golden, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				t.Errorf("%s/CHANGES.md lists %s: %v", dir, file, err)
				continue
			}
			sum := sha256.Sum256(unixLines(golden))
			if got := hex.EncodeToString(sum[:]); got != fields[1] {
				t.Errorf("%s/%s is %s and CHANGES.md says %s: give the change a reason there", dir, file, got, fields[1])
			}
		}
		files, err := filepath.Glob(filepath.Join(dir, "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if !listed[filepath.Base(f)] {
				t.Errorf("%s is not listed in %s/CHANGES.md", f, dir)
			}
		}
	}
}
