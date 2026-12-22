package humanproof

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"
)

// maxPeopleFileBytes bounds the people file. A file larger than this is not one
// and is treated as invalid rather than parsed, so a stray binary file cannot
// make the service allocate without bound.
const maxPeopleFileBytes = 1 << 20

// Person is one named person in the people file: the id a proof's `person`
// carries, and the display name the terminal path shows for it.
type Person struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// PeopleStatus is what the last read of the people file found, for `doctor`.
type PeopleStatus struct {
	Path string
	// Count is the number of people who share the machine, as the file wrote
	// it. One means "nobody to name".
	Count int
	// People is the list in the order the file wrote it. Empty when the file
	// listed nobody. The order is kept so the doctor can name an entry by its
	// position without printing the id or the name the file holds.
	People []Person
	// Err is why the file could not be read or parsed, when it could not. A
	// file that is fine has no Err, even if it lists nobody.
	Err error
}

// peopleSnapshot is the content of one good read: the count and the id -> name
// map, kept together under the reader's lock so a lookup never sees a count
// from one read and a name from another.
type peopleSnapshot struct {
	count  int
	byID   map[string]string
	listed []Person
}

// peopleFile is the reader's memory of the file. snap holds the last GOOD read
// and is what Lookup answers from; err holds the CURRENT read's failure, if the
// file is missing or invalid right now, and is what Status reports. Keeping
// them apart is what lets an invalid edit keep the last good content in force
// while the doctor still says the file is broken.
type peopleFile struct {
	mtime time.Time
	size  int64
	snap  peopleSnapshot
	err   error
	read  bool
	state string
}

// People reads the operator's people file (muster #604): how many people share
// the machine, and the display name for each proof person id. Each file is
// re-read when it changes — checked on every use, by its modification time and
// size — so editing the count or a name needs no restart. A file that is
// missing, unreadable or invalid keeps the last good content in force; before
// there has been any good read the count is one, so nothing is named.
type People struct {
	mu   sync.Mutex
	path string
	file peopleFile
	log  func(format string, args ...any)
}

// NewPeople reads the people file at path.
func NewPeople(path string) *People {
	return &People{
		path: path,
		file: peopleFile{snap: peopleSnapshot{count: 1, byID: map[string]string{}}},
		log:  log.Printf,
	}
}

// Lookup returns the count of people the machine is configured for and the
// display name listed for id. found is false when the last good read did not
// list id. A reader that has never had a good read answers the initial count of
// one and finds nobody.
func (p *People) Lookup(id string) (count int, name string, found bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	snap := p.refreshLocked()
	name, found = snap.byID[id]
	return snap.count, name, found
}

// Status reports the file as the last read left it, reading it first if it
// changed. Err is the current failure; Count and People are the last good read.
func (p *People) Status() PeopleStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	snap := p.refreshLocked()
	listed := make([]Person, len(snap.listed))
	copy(listed, snap.listed)
	return PeopleStatus{Path: p.path, Count: snap.count, People: listed, Err: p.file.err}
}

// refreshLocked reads the file when it has changed and returns the last good
// snapshot. It never discards a good snapshot on a bad read.
func (p *People) refreshLocked() peopleSnapshot {
	st, statErr := os.Stat(p.path)
	switch {
	case statErr != nil:
		p.setStateLocked("unreadable", statErr, time.Time{}, 0)
		return p.file.snap
	case p.file.read && st.ModTime().Equal(p.file.mtime) && st.Size() == p.file.size:
		// Unchanged since the last attempt: keep what we have, good or bad.
		return p.file.snap
	}
	if st.Size() > maxPeopleFileBytes {
		p.setStateLocked("invalid", fmt.Errorf("file is %d bytes, larger than the %d-byte limit", st.Size(), maxPeopleFileBytes), st.ModTime(), st.Size())
		return p.file.snap
	}
	raw, err := os.ReadFile(p.path)
	if err != nil {
		p.setStateLocked("unreadable", err, time.Time{}, 0)
		return p.file.snap
	}
	snap, err := parsePeople(raw)
	if err != nil {
		p.setStateLocked("invalid", err, st.ModTime(), st.Size())
		return p.file.snap
	}
	p.file.snap = snap
	p.setStateLocked("ok", nil, st.ModTime(), st.Size())
	return snap
}

// setStateLocked records the outcome of a read attempt and logs one line per
// change of state (good, unreadable, invalid), never per call.
func (p *People) setStateLocked(state string, err error, mtime time.Time, size int64) {
	changed := !p.file.read || p.file.state != state
	p.file.read = true
	p.file.err = err
	p.file.mtime, p.file.size = mtime, size
	if !changed {
		return
	}
	p.file.state = state
	switch state {
	case "ok":
		p.log("humanproof: people file %s: %d person(s), %d named", p.path, p.file.snap.count, len(p.file.snap.listed))
	case "invalid":
		p.log("humanproof: people file %s cannot be used (%v); keeping the last good content", p.path, err)
	default:
		p.log("humanproof: people file %s cannot be read (%v); keeping the last good content", p.path, err)
	}
}

// parsePeople reads `{"v":1,"count":N,"people":[{"id":"...","name":"..."}]}`.
// Strict: an unknown field, a missing or non-1 `v`, a `count` below 1, an entry
// with no id, or a repeated id is an error, not a guess. `count` absent means
// one, and is never derived from the length of the list.
func parsePeople(raw []byte) (peopleSnapshot, error) {
	var doc struct {
		V      *int     `json:"v"`
		Count  *int     `json:"count"`
		People []Person `json:"people"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return peopleSnapshot{}, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return peopleSnapshot{}, fmt.Errorf("unexpected data after the object")
	}
	if doc.V == nil || *doc.V != 1 {
		return peopleSnapshot{}, fmt.Errorf("v must be 1")
	}
	count := 1
	if doc.Count != nil {
		if *doc.Count < 1 {
			return peopleSnapshot{}, fmt.Errorf("count must be at least 1")
		}
		count = *doc.Count
	}
	byID := make(map[string]string, len(doc.People))
	pos := make(map[string]int, len(doc.People))
	listed := make([]Person, 0, len(doc.People))
	for i, e := range doc.People {
		if e.ID == "" {
			return peopleSnapshot{}, fmt.Errorf("people[%d] has no id", i)
		}
		if prev, dup := pos[e.ID]; dup {
			// Refer to the entries by position: the id itself is what the
			// operator wrote down and this error reaches the service log, so it
			// must not echo the file's content back.
			return peopleSnapshot{}, fmt.Errorf("people[%d] repeats the id at people[%d]", i, prev)
		}
		pos[e.ID] = i
		byID[e.ID] = e.Name
		listed = append(listed, e)
	}
	return peopleSnapshot{count: count, byID: byID, listed: listed}, nil
}
