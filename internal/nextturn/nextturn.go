// Package nextturn is the handover of a message that waits for a session's next
// turn (muster #749): a directory per session, owner-only, that the service puts
// labelled messages into and whatever delivers them takes them out of.
//
// # Why a directory
//
// The taker is not always the service. On the terminal runtime it is a hook the
// engine runs inside its own turn, a separate process that must work while the
// service is restarting. So the handover is files, and every step is a rename,
// which exactly one of two contenders wins:
//
//	wait/   staged, not written anywhere. Withdrawing one here is final.
//	taken/  claimed for a write. Not yet proven to have reached the session.
//	done/   the result, kept until the service has read it.
//
// A message expired in wait/ is never taken. A message in taken/ is past the
// point of being withdrawn, and is never offered more than MaxOffers times.
package nextturn

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
)

// MaxOffers bounds how often one message is handed to a session that does not
// show it: after this many the result is unknown, never a further copy.
const MaxOffers = 2

const (
	waitDir  = "wait"
	takenDir = "taken"
	doneDir  = "done"
)

// Message is one waiting message. Text is the whole block the session is given,
// its sender's line included.
type Message struct {
	ID        string    `json:"id"`
	Seq       int64     `json:"seq"`
	Text      string    `json:"text"`
	ExpiresAt time.Time `json:"expiresAt"`
	// Delivery is the input-audit id of the send that staged the message, so a
	// driver can name it in the record it keeps of what was written.
	Delivery string `json:"delivery,omitempty"`
	// Offers counts the takes that have been made of this message.
	Offers int `json:"offers,omitempty"`
}

// Taken is a message claimed for a write, with what proves whether it arrived.
type Taken struct {
	Message
	// Marker is a string the write carries, to look for in Transcript after
	// Offset.
	Marker     string `json:"marker,omitempty"`
	Transcript string `json:"transcript,omitempty"`
	Offset     int64  `json:"offset,omitempty"`
	// Turn names the turn the message was written into, when the taker can.
	Turn string `json:"turn,omitempty"`
}

// Result is how one message ended.
type Result struct {
	ID      string        `json:"id"`
	Outcome fleet.Outcome `json:"outcome"`
	Reason  string        `json:"reason,omitempty"`
}

// Spool is one session's directory.
type Spool struct{ Dir string }

// Prepare makes the directory.
func (s Spool) Prepare() error {
	for _, d := range []string{waitDir, takenDir, doneDir} {
		if err := os.MkdirAll(filepath.Join(s.Dir, d), 0o700); err != nil {
			return fmt.Errorf("nextturn: preparing the spool: %w", err)
		}
	}
	return nil
}

// NewID is a random name for a take or a spool.
func NewID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// The clock keeps names apart within one process, which is all a name
		// here has to do.
		return prefix + hex.EncodeToString([]byte(time.Now().Format("150405.000000000")))
	}
	return prefix + hex.EncodeToString(b[:])
}

func fileName(seq int64, id string) string { return fmt.Sprintf("%020d-%s.json", seq, id) }

// find returns the file of id in one of the spool's directories, "" when there
// is none. File names sort by sequence.
func (s Spool) find(dir, id string) string {
	for _, name := range s.names(dir) {
		if strings.HasSuffix(name, "-"+id+".json") {
			return filepath.Join(s.Dir, dir, name)
		}
	}
	return ""
}

func (s Spool) names(dir string) []string {
	entries, err := os.ReadDir(filepath.Join(s.Dir, dir))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func readJSON(path string, into any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

// writeFile replaces path with data in one step.
func writeFile(path string, data []byte) error {
	tmp := path + "." + NewID("") + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func writeJSON(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFile(path, raw)
}

// Stage puts a message in the queue. Staging one that is already anywhere in
// the spool does nothing, so it may be repeated after a restart.
func (s Spool) Stage(m Message) error {
	if s.find(waitDir, m.ID) != "" || s.find(takenDir, m.ID) != "" || s.find(doneDir, m.ID) != "" {
		return nil
	}
	if err := s.Prepare(); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(s.Dir, waitDir, fileName(m.Seq, m.ID)), m); err != nil {
		return fmt.Errorf("nextturn: staging: %w", err)
	}
	return nil
}

// Withdraw removes a message that has not been taken. True means it was never
// written and now never will be.
//
// The message may be moving while it is looked for: taken, or put back by
// Return from another process. A look that finds it nowhere is therefore
// repeated once before it is believed.
func (s Spool) Withdraw(id string) bool {
	nowhere := 0
	for look := 0; look < 8; look++ {
		if path := s.find(waitDir, id); path != "" {
			if os.Remove(path) == nil {
				return true
			}
			nowhere = 0
			continue
		}
		if s.find(takenDir, id) != "" || s.find(doneDir, id) != "" {
			return false
		}
		if nowhere++; nowhere == 2 {
			return true
		}
	}
	return false // unsure is not "never written"
}

// Take claims waiting messages, oldest first, for one write. fits is asked
// before each claim with the messages claimed so far and the next one; the
// first that does not fit ends the take, so a later, shorter one never
// overtakes it. An expired message is left where it is.
//
// claim describes the write; each claimed message carries a copy of it.
func (s Spool) Take(now time.Time, claim Taken, fits func([]Message, Message) bool) []Message {
	var got []Message
	for _, name := range s.names(waitDir) {
		from := filepath.Join(s.Dir, waitDir, name)
		var m Message
		if err := readJSON(from, &m); err != nil {
			continue
		}
		if !m.ExpiresAt.IsZero() && !now.Before(m.ExpiresAt) {
			continue
		}
		if fits != nil && !fits(got, m) {
			break
		}
		to := filepath.Join(s.Dir, takenDir, name)
		if err := os.Rename(from, to); err != nil {
			continue // another taker, or a withdrawal, won
		}
		m.Offers++
		t := claim
		t.Message = m
		// A failed write leaves the message claimed with no proof to look for,
		// which reads as unknown rather than as not written.
		_ = writeJSON(to, t)
		got = append(got, m)
	}
	return got
}

// Claimed lists the messages that are taken and not yet settled.
func (s Spool) Claimed() []Taken {
	var out []Taken
	for _, name := range s.names(takenDir) {
		var t Taken
		if err := readJSON(filepath.Join(s.Dir, takenDir, name), &t); err == nil && t.ID != "" {
			out = append(out, t)
		}
	}
	return out
}

// Finish settles a taken message.
func (s Spool) Finish(id string, outcome fleet.Outcome, reason string) error {
	from := s.find(takenDir, id)
	if from == "" {
		return nil
	}
	if err := writeJSON(filepath.Join(s.Dir, doneDir, filepath.Base(from)), Result{ID: id, Outcome: outcome, Reason: reason}); err != nil {
		return fmt.Errorf("nextturn: recording the result: %w", err)
	}
	if err := os.Remove(from); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Return puts a taken message back to wait: what it was written into did not
// keep it. The offer it has used stays counted.
func (s Spool) Return(t Taken) error {
	from := s.find(takenDir, t.ID)
	if from == "" {
		return nil
	}
	if err := writeJSON(from, t.Message); err != nil {
		return err
	}
	return os.Rename(from, filepath.Join(s.Dir, waitDir, filepath.Base(from)))
}

// Results lists the settled messages, oldest first.
func (s Spool) Results() []Result {
	var out []Result
	for _, name := range s.names(doneDir) {
		var r Result
		if err := readJSON(filepath.Join(s.Dir, doneDir, name), &r); err == nil && r.ID != "" {
			out = append(out, r)
		}
	}
	return out
}

// Forget drops everything kept of a message.
func (s Spool) Forget(id string) {
	for _, d := range []string{waitDir, takenDir, doneDir} {
		if path := s.find(d, id); path != "" {
			_ = os.Remove(path)
		}
	}
}

// Waiting is the number of messages staged and not taken.
func (s Spool) Waiting() int { return len(s.names(waitDir)) }
