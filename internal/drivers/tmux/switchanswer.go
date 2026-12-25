package tmux

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// What the runtime answered a switch command (muster #775).
//
// # Measured (CLI 2.1.358)
//
// Nothing about the command is written while the runtime's own prompt is open:
// the entries appear when the person answers, or at once when no prompt opened.
// A command is followed by its answer, a <local-command-stdout> entry whose
// parentUuid is the command entry's uuid:
//
//   - applied: two "user" entries, the answer "Set model to …" or
//     "Set effort level to …";
//   - declined: two "system"/"local_command" entries, the answer "Kept model as
//     …" and naming the command in commandRun.
//
// So the command entry alone says nothing about the value, and the answer's
// first words are the only thing that tells the two apart. Any wording this does
// not know is "not applied": a value left as it was is better than a wrong one.

var _ driver.SwitchSettler = (*Driver)(nil)

// switchReadLimit bounds one look for an answer; the next goes on from there.
const switchReadLimit = 4 << 20

// switchApplied is how the runtime's answer begins when it set the value.
var switchApplied = map[string]string{
	"model":  "Set model to ",
	"effort": "Set effort level to ",
}

// SettleSwitch implements driver.SwitchSettler.
func (d *Driver) SettleSwitch(_ context.Context, p fleet.TypedSwitch, cwd fleet.AbsolutePath, conversation string) (driver.SwitchVerdict, fleet.TypedSwitch) {
	path := p.Record
	if path == "" {
		if d.conversations == nil {
			return driver.SwitchUndecided, p
		}
		var ok bool
		if path, ok = d.conversations.recordPathWithin(string(cwd), conversation); !ok {
			return driver.SwitchUndecided, p
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() <= p.Offset {
		return driver.SwitchUndecided, p
	}
	verdict, next, known := readSwitchAnswer(path, p)
	if verdict == driver.SwitchNotApplied && !known {
		d.counters.incr(counterSwitchAnswerUnrecognised)
	}
	p.Record, p.Offset = path, next
	return verdict, p
}

// switchEntry is the part of a transcript line an answer is read from.
type switchEntry struct {
	Type         string          `json:"type"`
	Subtype      string          `json:"subtype"`
	UUID         string          `json:"uuid"`
	ParentUUID   string          `json:"parentUuid"`
	Timestamp    time.Time       `json:"timestamp"`
	IsMeta       bool            `json:"isMeta"`
	IsSidechain  bool            `json:"isSidechain"`
	PromptSource string          `json:"promptSource"`
	Content      json.RawMessage `json:"content"`
	Message      struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	CommandRun *struct {
		Command string `json:"command"`
		Args    string `json:"args"`
	} `json:"commandRun"`
}

// text is what the runtime itself wrote in e, or "". A message a person or a
// client sent carries promptSource and is never the runtime's answer, whatever
// it quotes.
func (e *switchEntry) text() string {
	var raw json.RawMessage
	switch {
	case e.Type == "user" && e.PromptSource == "":
		raw = e.Message.Content
	case e.Type == "system" && e.Subtype == "local_command":
		raw = e.Content
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// readSwitchAnswer reads path from p.Offset for the runtime's answer to the
// command p names. next is where the next look starts: at the command while its
// answer is still to come, and never inside a line not yet written whole. known
// is false for an answer in words this does not know.
func readSwitchAnswer(path string, p fleet.TypedSwitch) (v driver.SwitchVerdict, next int64, known bool) {
	f, err := os.Open(path)
	if err != nil {
		return driver.SwitchUndecided, p.Offset, false
	}
	defer f.Close()
	if _, err := f.Seek(p.Offset, io.SeekStart); err != nil {
		return driver.SwitchUndecided, p.Offset, false
	}
	var (
		r        = bufio.NewReader(f)
		sent     = "/" + p.Kind + " " + p.Value
		commands = map[string]bool{} // uuids of the command entries seen
		at       = p.Offset
		command  = int64(-1) // where the first of them starts
	)
	for at-p.Offset < switchReadLimit {
		line, n, complete, err := readBoundedLine(r, recordLineLimit)
		if err != nil || !complete {
			break
		}
		start := at
		at += int64(n)
		if !bytes.Contains(line, []byte("command-name")) && !bytes.Contains(line, []byte("local-command-stdout")) {
			continue
		}
		var e switchEntry
		if json.Unmarshal(line, &e) != nil || e.IsMeta || e.IsSidechain || e.Timestamp.Before(p.TypedAt) {
			continue
		}
		text := e.text()
		if isCommandMarkup(text) {
			if commandLine(text) == sent {
				commands[e.UUID] = true
				if command < 0 {
					command = start
				}
			}
			continue
		}
		answer, ok := strings.CutPrefix(text, "<local-command-stdout>")
		if !ok {
			continue
		}
		named := e.CommandRun != nil && e.CommandRun.Command == p.Kind && strings.TrimSpace(e.CommandRun.Args) == p.Value
		if !named && (e.ParentUUID == "" || !commands[e.ParentUUID]) {
			continue
		}
		if prefix := switchApplied[p.Kind]; prefix != "" && strings.HasPrefix(answer, prefix) {
			return driver.SwitchApplied, at, true
		}
		return driver.SwitchNotApplied, at, strings.HasPrefix(answer, "Kept ")
	}
	// Undecided. Stay at the command so its answer is matched to it — unless
	// that would read the same bytes for ever.
	if command >= 0 && !(at-p.Offset >= switchReadLimit && command == p.Offset) {
		return driver.SwitchUndecided, command, false
	}
	return driver.SwitchUndecided, at, false
}

// aboutToType names the switch command about to be typed and where the runtime
// will answer it. It is taken before typing, so what the record already holds is
// never read as the answer.
func (d *Driver) aboutToType(ctx context.Context, ref fleet.SessionRef, kind, value string) fleet.TypedSwitch {
	p := fleet.TypedSwitch{Kind: kind, Value: value, TypedAt: d.now().Truncate(time.Millisecond)}
	rows, _, err := d.enumerateScreenOf(ctx, driver.PassVerb, ref.ID)
	if err != nil {
		return p
	}
	for i := range rows {
		if rows[i].session != ref.ID {
			continue
		}
		if src, conv, _ := d.linkSource(ctx, ref, &rows[i]); conv != "" {
			p.Record, p.Offset = src.path, src.offset
		}
		break
	}
	return p
}
