//go:build !windows

package e2efake

// The terminal stand-in: the agent CLI the terminal driver starts in a pane. It
// plays the scenario, writes the runtime's transcript rows, and draws the screen
// shapes the driver reads. PROVENANCE.md in its golden folder says where each
// shape comes from.

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	termFakeName = "terminal"
	// termVersion is what `--version` prints.
	termVersion = "2.1.358 (Claude Code)"
	// termLifetime bounds a stand-in that nothing stopped.
	termLifetime = 3 * time.Minute

	termRecords  = "records"
	termSessions = "sessions"
	termPidDir   = "pids"
	termWrites   = "writes.log"
	termAnswers  = "answers.log"
	termPrompts  = "prompts.log"
	// termScript, in a session's working directory, is that session's own
	// scenario. Its turn files and logs are then kept there too, so sessions of
	// one case do not share them.
	termScript = "scenario.json"
	// The order between a send and the turn it starts: the stand-in shows the
	// message taken and waits for proceed-<turn>; when the turn can go no further
	// it writes settled-<turn> with the status the screen now shows.
	termProceed = "proceed-"
	termSettled = "settled-"
	termBarrier = "barrier-"

	// The pane a detached server makes is 80 by 24.
	termWidth  = 78
	termHeight = 24

	termDone    = "✻ Worked for 1s"
	termRunning = "✻ Working… (1s · esc to interrupt)"
	termFooter  = "  ⏸ manual mode on · ? for shortcuts"

	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

type termPhase int

const (
	termIdle    termPhase = iota // waiting for a message
	termHeld                     // took one, waiting for proceed
	termBlocked                  // at a barrier
	termAsking                   // a dialog is up
)

// termBullet is the glyph the scripted agent draws its rows behind: the one the
// real runtime uses on this platform (muster#827), so each platform's run reads
// its own screen.
func termBullet() string {
	if runtime.GOOS == "darwin" {
		return "⏺"
	}
	return "●"
}

type termFake struct {
	st     stamp
	cwd    string
	gates  string // where the turn files and the logs are
	conv   string
	record string // the transcript file

	lines  []string // what the screen shows above the composer
	status string   // the status line, or ""
	phase  termPhase

	composer []byte
	input    []byte // bytes not yet understood
	pasting  bool

	turn    int
	rest    []Step
	prompt  map[string]any // the user row of this turn
	text    string         // assistant words still streaming: not yet in the record
	textAgo time.Duration  // how far back that block is dated
	toolID  string         // the call a result belongs to
	askCall string         // the question's call
	serial  int
}

func init() { fakes[termFakeName] = runTerminal }

func runTerminal(st stamp, args []string) int {
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println(termVersion)
		return 0
	}
	// Every other argument is the driver's command line, which changes over
	// time; nothing here depends on it.
	f, err := newTermFake(st)
	if err == nil {
		err = f.run()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2efake: %v\r\n", err)
		return 3
	}
	return 0
}

func newTermFake(st stamp) (*termFake, error) {
	pid := os.Getpid()
	if err := os.WriteFile(filepath.Join(st.Dir, termPidDir, strconv.Itoa(pid)), nil, 0o600); err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if cwd, err = filepath.EvalSymlinks(cwd); err != nil {
		return nil, err
	}
	f := &termFake{st: st, cwd: cwd, gates: st.Dir, conv: newUUID()}
	script, err := os.ReadFile(filepath.Join(cwd, termScript))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		var own Scenario
		if err := json.Unmarshal(script, &own); err != nil {
			return nil, fmt.Errorf("%s: %w", termScript, err)
		}
		f.st.Scenario, f.gates = own, cwd
	}
	f.record = filepath.Join(st.Dir, termRecords, mungeDir(cwd), f.conv+".jsonl")
	started, err := processStart()
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(map[string]any{"pid": pid, "sessionId": f.conv, "cwd": cwd, "procStart": started})
	if err != nil {
		return nil, err
	}
	return f, os.WriteFile(filepath.Join(st.Dir, termSessions, strconv.Itoa(pid)+".json"), raw, 0o600)
}

// mungeDir names a working directory the way the runtime's record store does.
func mungeDir(cwd string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, cwd)
}

// processStart is this process's start time as the runtime records it: the raw
// tick count on Linux, `ps -o lstart=` in UTC elsewhere.
func processStart() (string, error) {
	if runtime.GOOS == "linux" {
		raw, err := os.ReadFile("/proc/self/stat")
		if err != nil {
			return "", err
		}
		// The name in parentheses may hold spaces; field 3 is the first after it,
		// and the start time is field 22.
		fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
		if len(fields) < 20 {
			return "", fmt.Errorf("/proc/self/stat has %d fields after the name", len(fields))
		}
		return fields[19], nil
	}
	cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(os.Getpid()))
	cmd.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C")
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (f *termFake) run() error {
	stty := exec.Command("stty", "raw", "-echo")
	stty.Stdin = os.Stdin
	if out, err := stty.CombinedOutput(); err != nil {
		return fmt.Errorf("stty: %w: %s", err, out)
	}
	fmt.Print("\x1b[?2004h") // ask for bracketed paste
	f.lines = []string{"fake agent ready (synthetic, not the real runtime)"}
	f.draw()

	input := make(chan []byte)
	go func() {
		defer close(input)
		for {
			b := make([]byte, 4096)
			n, err := os.Stdin.Read(b)
			if n > 0 {
				input <- b[:n]
			}
			if err != nil {
				return
			}
		}
	}()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	over := time.After(termLifetime)
	for {
		select {
		case b, ok := <-input:
			if !ok {
				return nil
			}
			if err := f.read(b); err != nil {
				return err
			}
		case <-tick.C:
			if err := f.resume(); err != nil {
				return err
			}
		case <-over:
			return errors.New("still running after its lifetime")
		}
	}
}

// resume goes on with a held or blocked turn once the test side allows it.
func (f *termFake) resume() error {
	var marker string
	switch {
	case f.phase == termHeld:
		marker = termProceed + strconv.Itoa(f.turn)
	case f.phase == termBlocked:
		marker = termBarrier + f.rest[0].Barrier
	default:
		return nil
	}
	_, err := os.Stat(filepath.Join(f.gates, marker))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if f.phase == termBlocked {
		f.rest = f.rest[1:]
	}
	return f.play()
}

// read takes what was typed or pasted.
func (f *termFake) read(chunk []byte) error {
	appendLine(filepath.Join(f.gates, termWrites), strconv.Quote(string(chunk)))
	// The interrupt key arrives by itself; a longer sequence starts with the same
	// byte.
	if !f.pasting && len(f.input) == 0 && string(chunk) == "\x1b" {
		return f.escape()
	}
	f.input = append(f.input, chunk...)
	for len(f.input) > 0 {
		s := string(f.input)
		if f.pasting {
			end := strings.Index(s, pasteEnd)
			if end < 0 {
				break
			}
			f.composer = append(f.composer, s[:end]...)
			f.input, f.pasting = f.input[end+len(pasteEnd):], false
			continue
		}
		if strings.HasPrefix(s, pasteStart) {
			f.input, f.pasting = f.input[len(pasteStart):], true
			continue
		}
		if s[0] == '\x1b' {
			n := escapeLen(s)
			if n == 0 {
				break // the rest has not arrived
			}
			f.input = f.input[n:]
			continue
		}
		if !utf8.FullRune(f.input) {
			break
		}
		r, n := utf8.DecodeRune(f.input)
		f.input = f.input[n:]
		if err := f.key(r); err != nil {
			return err
		}
	}
	f.draw()
	return nil
}

// escapeLen is the length of the control sequence s starts with, or 0 when it is
// not complete.
func escapeLen(s string) int {
	if len(s) < 2 {
		return 0
	}
	if s[1] != '[' && s[1] != 'O' {
		return 2
	}
	for i := 2; i < len(s); i++ {
		if c := s[i]; c >= 0x40 && c <= 0x7e {
			return i + 1
		}
	}
	return 0
}

func (f *termFake) key(r rune) error {
	if f.phase == termAsking {
		return f.answer(r)
	}
	switch {
	case r == '\r':
		return f.submit()
	case r == 0x15: // clear the line
		f.composer = nil
	case r == 0x7f:
		if _, n := utf8.DecodeLastRune(f.composer); n > 0 {
			f.composer = f.composer[:len(f.composer)-n]
		}
	case r >= ' ':
		f.composer = utf8.AppendRune(f.composer, r)
	}
	return nil
}

// submit starts the next scripted turn. The driver presses Space then Enter, so
// the trailing space is not part of the message.
func (f *termFake) submit() error {
	text := strings.TrimRight(string(f.composer), " ")
	if text == "" || f.phase != termIdle {
		return nil
	}
	f.composer = nil
	appendLine(filepath.Join(f.gates, termPrompts), strconv.Quote(text))
	// A prompt past the script gets a turn that says nothing and ends.
	f.rest = []Step{idle()}
	if f.turn < len(f.st.Scenario.Turns) {
		f.rest = f.st.Scenario.Turns[f.turn]
	}
	f.turn++
	f.prompt = f.row("user")
	f.prompt["origin"] = map[string]string{"kind": "human"}
	f.prompt["promptSource"] = "typed"
	f.prompt["message"] = map[string]any{"role": "user", "content": text}
	f.lines = append(f.lines, "❯ "+text)
	// The runtime writes the message as it takes it, which is what confirms the
	// send from the second turn on.
	for len(f.rest) > 0 && f.rest[0].Kind == stepEcho {
		time.Sleep(time.Duration(f.rest[0].AfterMs) * time.Millisecond)
		if err := f.write(f.prompt); err != nil {
			return err
		}
		f.rest = f.rest[1:]
	}
	f.status, f.phase = termRunning, termHeld
	return nil
}

// play runs the turn as far as it can go, writes each row before the screen
// shows its end, and says what the screen then reads as.
func (f *termFake) play() error {
	for len(f.rest) > 0 {
		step := f.rest[0]
		var err error
		switch step.Kind {
		case stepEcho:
			if err = f.flush(); err == nil {
				err = f.write(f.prompt)
			}
		case stepAssistant:
			if err = f.flush(); err == nil {
				f.text, f.textAgo = step.Text, step.Ago
				f.lines = append(f.lines, termBullet()+" "+step.Text)
			}
		case stepToolCall:
			if err = f.flush(); err == nil {
				f.toolID = f.newID("toolu")
				f.lines = append(f.lines, termBullet()+" "+step.Tool+"(…)")
				err = f.write(f.says("fake-model", map[string]any{
					"type": "tool_use", "id": f.toolID, "name": step.Tool, "input": step.Input}))
			}
		case stepToolResult:
			f.lines = append(f.lines, "  ⎿  "+step.Text)
			err = f.writeResult(f.toolID, step.Text)
		case stepError:
			if err = f.flush(); err == nil {
				banner := "API Error: " + step.Text
				f.lines = append(f.lines, termBullet()+" "+banner)
				row := f.says("<synthetic>", map[string]any{"type": "text", "text": banner})
				row["isApiErrorMessage"], row["error"] = true, "server_error"
				err = f.write(row)
			}
		case stepLimit:
			if err = f.flush(); err == nil {
				f.lines = append(f.lines, "  ⎿  "+step.Text,
					"     /usage-credits to finish what you’re working on.")
				row := f.says("<synthetic>", map[string]any{"type": "text", "text": step.Text})
				row["isApiErrorMessage"], row["error"] = true, "rate_limit"
				row["timestamp"] = stamped(step.Ago)
				err = f.write(row)
			}
		case stepAsk:
			if err = f.flush(); err != nil {
				return err
			}
			if step.Ask == askQuestion {
				if err := f.writeQuestion(step); err != nil {
					return err
				}
			}
			f.phase, f.status = termAsking, ""
			f.draw()
			return f.settle("waiting_input") // answer takes the step off
		case stepBarrier:
			// The words before a barrier are still streaming, so they are not in
			// the record yet.
			f.phase = termBlocked
			f.draw()
			return f.settle("working")
		case stepIdle:
			f.rest = nil
			continue
		default:
			return fmt.Errorf("unknown step %q", step.Kind)
		}
		if err != nil {
			return err
		}
		f.rest = f.rest[1:]
	}
	if err := f.flush(); err != nil {
		return err
	}
	f.phase, f.status = termIdle, termDone
	f.draw()
	return f.settle("idle")
}

// escape cuts a running turn: what was still streaming is lost and the runtime
// marks the cut in its record.
func (f *termFake) escape() error {
	if f.phase != termHeld && f.phase != termBlocked {
		return nil
	}
	row := f.row("user")
	row["message"] = map[string]any{"role": "user",
		"content": []any{map[string]any{"type": "text", "text": "[Request interrupted by user]"}}}
	if err := f.write(row); err != nil {
		return err
	}
	f.text, f.rest = "", nil
	f.phase, f.status = termIdle, ""
	f.lines = append(f.lines, "  ⎿  Interrupted · What should Claude do instead?")
	f.draw()
	return nil
}

// answer takes a key while a dialog is up: a digit alone commits.
func (f *termFake) answer(r rune) error {
	step := f.rest[0]
	n := int(r - '0')
	if n < 1 || n > len(f.options(step)) {
		return nil
	}
	appendLine(filepath.Join(f.gates, termAnswers), strconv.Itoa(n))
	if step.Ask == askQuestion && n <= len(step.Options) {
		if err := f.writeResult(f.askCall, fmt.Sprintf("User has answered your questions: %q=%q",
			step.Text, step.Options[n-1])); err != nil {
			return err
		}
	}
	f.rest = f.rest[1:]
	f.status = termRunning
	return f.play()
}

// options are the rows of a dialog, the runtime's own included.
func (f *termFake) options(step Step) []string {
	if step.Ask == askQuestion {
		return append(append([]string{}, step.Options...), "Type something.", "Chat about this")
	}
	return []string{"Yes", "Yes, and don’t ask again for " + step.Tool + " commands in this project",
		"No, and tell Claude what to do differently (esc)"}
}

func (f *termFake) dialog() []string {
	step := f.rest[0]
	rule := strings.Repeat("─", termWidth)
	opts := f.options(step)
	mark := func(i int) string {
		m := "  "
		if i == 0 {
			m = "❯ "
		}
		return fmt.Sprintf("%s%d. %s", m, i+1, opts[i])
	}
	if step.Ask == askPermission {
		out := []string{rule, " " + step.Tool + " command", "", "   make build", "", " Do you want to proceed?"}
		for i := range opts {
			out = append(out, " "+mark(i))
		}
		return append(out, "", " Esc to cancel · Tab to amend")
	}
	out := []string{rule, " ☐ Choice", "", " " + step.Text, ""}
	for i := range step.Options {
		out = append(out, mark(i), "     "+step.Options[i])
	}
	out = append(out, mark(len(step.Options)), rule, mark(len(step.Options)+1))
	return append(out, "", "Enter to select · ↑/↓ to navigate · Esc to cancel")
}

// draw paints the whole screen: the newest lines that fit, a gap, and either the
// dialog or the status line and the composer. It paints over the old frame and
// never clears the screen: a clear sends the frame into the multiplexer's
// history, where an old status line would still be read.
func (f *termFake) draw() {
	rule := strings.Repeat("─", termWidth)
	var tail []string
	if f.phase == termAsking {
		tail = f.dialog()
	} else {
		if f.status != "" {
			tail = []string{f.status}
		}
		tail = append(tail, rule)
		tail = append(tail, composerRows(string(f.composer))...)
		tail = append(tail, rule, termFooter)
	}
	head := f.lines
	if room := termHeight - len(tail); len(head) > room {
		head = head[len(head)-max(room, 0):]
	}
	frame := append([]string{}, head...)
	for len(frame)+len(tail) < termHeight {
		frame = append(frame, "")
	}
	frame = append(frame, tail...)
	fmt.Print("\x1b[H" + strings.Join(frame, "\x1b[K\r\n") + "\x1b[K")
}

// composerRows lays the unsent text out as the runtime does: the mark on the
// first row, every further row indented under it, long lines broken at a space.
func composerRows(text string) []string {
	var rows []string
	// A paste arrives with its line breaks as carriage returns.
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r", "\n"), "\n") {
		for utf8.RuneCountInString(line) > termWidth-2 {
			head := string([]rune(line)[:termWidth-2])
			cut := strings.LastIndexByte(head, ' ')
			if cut <= 0 {
				cut = len(head)
			}
			rows, line = append(rows, line[:cut]), strings.TrimPrefix(line[cut:], " ")
		}
		rows = append(rows, line)
	}
	for i := range rows {
		if i == 0 {
			rows[i] = "❯ " + rows[i]
		} else {
			rows[i] = "  " + rows[i]
		}
	}
	return rows
}

func (f *termFake) newID(prefix string) string {
	f.serial++
	return fmt.Sprintf("%s_fake%04d", prefix, f.serial)
}

// row is the envelope every transcript line carries.
func (f *termFake) row(kind string) map[string]any {
	return map[string]any{"type": kind, "uuid": newUUID(), "sessionId": f.conv, "cwd": f.cwd,
		"isSidechain": false, "timestamp": stamped(0)}
}

// stamped is the time ago from now, as a transcript row writes it.
func stamped(ago time.Duration) string {
	return time.Now().Add(-ago).UTC().Format(time.RFC3339Nano)
}

func (f *termFake) says(model string, block map[string]any) map[string]any {
	row := f.row("assistant")
	row["message"] = map[string]any{"role": "assistant", "model": model, "content": []any{block}}
	return row
}

func (f *termFake) write(row map[string]any) error {
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.record), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(f.record, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	// One write per line, so a reader never sees half of one.
	_, err = out.Write(append(raw, '\n'))
	return errors.Join(err, out.Close())
}

// flush writes the words that were streaming: their block has ended.
func (f *termFake) flush() error {
	if f.text == "" {
		return nil
	}
	row := f.says("fake-model", map[string]any{"type": "text", "text": f.text})
	row["timestamp"] = stamped(f.textAgo)
	f.text = ""
	return f.write(row)
}

func (f *termFake) writeResult(call, output string) error {
	row := f.row("user")
	row["message"] = map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": call, "content": output}}}
	return f.write(row)
}

// writeQuestion records a question prompt as the call the runtime makes of it.
func (f *termFake) writeQuestion(step Step) error {
	f.askCall = f.newID("toolu")
	options := []any{}
	for _, o := range step.Options {
		options = append(options, map[string]string{"label": o, "description": o})
	}
	return f.write(f.says("fake-model", map[string]any{"type": "tool_use", "id": f.askCall,
		"name": "AskUserQuestion", "input": map[string]any{"questions": []any{map[string]any{
			"question": step.Text, "header": "Choice", "multiSelect": false, "options": options}}}}))
}

// settle tells the test side the turn went as far as it can.
func (f *termFake) settle(status string) error {
	path := filepath.Join(f.gates, termSettled+strconv.Itoa(f.turn))
	if err := os.WriteFile(path+".tmp", []byte(status), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
