package tmux

// Messages that wait for a session's next turn (muster #749, docs/adr/749):
// this driver's half.
//
// Nothing is typed. The session is started with three of the engine's hooks
// pointing at this service's own binary, and a directory of its own; the hook
// takes what waits there and hands it to the model as added context, inside a
// turn that something else started. internal/nextturn holds both the handover
// and what was measured about the engine.
//
// Only a session this driver started carries the hooks. Any other is refused,
// never typed into.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
)

const (
	// nextTurnDirName is where the per-session directories live, under the
	// state directory.
	nextTurnDirName = "nextturn"
	// nextTurnSessionFile names the session a directory belongs to. The
	// directory's own name never changes, because the hooks carry its path for
	// the session's whole life; a rename rewrites this file.
	nextTurnSessionFile = "session"
	// nextTurnHookTimeout is what the engine gives one hook call, in seconds.
	nextTurnHookTimeout = 10
)

// nextTurnHookEvents are the engine's hooks a session is started with: the one
// that proves hooks run, the start of a turn a prompt opens, and every tool
// result of a turn already running.
var nextTurnHookEvents = []string{"SessionStart", "UserPromptSubmit", "PostToolUse"}

// WithNextTurnHook names the service's own binary, which a session's hooks run
// as `exe next-turn-hook` (muster #749). Without it this driver cannot deliver
// a waiting message and refuses one.
func WithNextTurnHook(exe string) Option {
	return func(d *Driver) { d.nextTurnExe = exe }
}

var _ driver.NextTurnDeliverer = (*Driver)(nil)

// nextTurnRoot is where the directories live, "" when this driver cannot
// deliver a waiting message: no binary for the hooks, nowhere to keep them, or
// a command builder of someone else's, whose program may take no hooks.
func (d *Driver) nextTurnRoot() string {
	if d.nextTurnExe == "" || !d.buildsClaudeArgv || d.store == nil || d.store.Dir() == "" {
		return ""
	}
	return filepath.Join(d.store.Dir(), nextTurnDirName)
}

// nextTurnDirs lists the directories that name session.
func (d *Driver) nextTurnDirs(session string) []string {
	root := d.nextTurnRoot()
	if root == "" {
		return nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		if raw, err := os.ReadFile(filepath.Join(dir, nextTurnSessionFile)); err == nil && string(raw) == session {
			out = append(out, dir)
		}
	}
	return out
}

func (d *Driver) nextTurnSpool(session string) (nextturn.Spool, bool) {
	dirs := d.nextTurnDirs(session)
	if len(dirs) == 0 {
		return nextturn.Spool{}, false
	}
	return nextturn.Spool{Dir: dirs[0]}, true
}

// dropNextTurn removes a session's directory: it has no reader left.
func (d *Driver) dropNextTurn(session string) {
	for _, dir := range d.nextTurnDirs(session) {
		_ = os.RemoveAll(dir)
	}
}

// renameNextTurn moves a session's directory to its new name.
func (d *Driver) renameNextTurn(from, to string) {
	for _, dir := range d.nextTurnDirs(from) {
		_ = os.WriteFile(filepath.Join(dir, nextTurnSessionFile), []byte(to), 0o600)
	}
}

// sweepNextTurns removes directories no live session owns, as sweepStatusLines
// does for its own.
func (d *Driver) sweepNextTurns(rows []paneRow) {
	root := d.nextTurnRoot()
	if root == "" {
		return
	}
	now := d.now()
	d.sandboxMu.Lock()
	if now.Sub(d.nextTurnSwept) < statusLineSweepEvery {
		d.sandboxMu.Unlock()
		return
	}
	d.nextTurnSwept = now
	d.sandboxMu.Unlock()

	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	live := map[string]bool{}
	for _, r := range rows {
		live[r.session] = true
	}
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < statusLineDirGrace {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, nextTurnSessionFile))
		if err == nil && live[string(raw)] {
			continue
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			continue // unknown is not "nobody's"
		}
		_ = os.RemoveAll(dir)
	}
}

// nextTurnPrep is one create's directory.
type nextTurnPrep struct {
	dir  string
	args []string
	drop func()
}

// prepareNextTurn makes the session's directory and puts the hooks into the
// launch settings it starts with. relay, when the create relays its status
// line, has already written the one settings file, which the hooks go into;
// otherwise the create's own settings move from the command line into a file
// here. Either way the session gets exactly one --settings.
//
// nil means this session starts without the hooks, and a waiting message to it
// is refused later: never a failed create.
func (d *Driver) prepareNextTurn(name string, built *fleet.SessionSpec, relay *statusLinePrep) *nextTurnPrep {
	root := d.nextTurnRoot()
	if root == "" {
		return nil
	}
	// A directory left by an earlier session of this name is not this one's.
	d.dropNextTurn(name)
	dir := filepath.Join(root, nextturn.NewID("n-"))
	drop := func() { _ = os.RemoveAll(dir) }
	prep, err := func() (*nextTurnPrep, error) {
		if err := (nextturn.Spool{Dir: dir}).Prepare(); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, nextTurnSessionFile), []byte(name), 0o600); err != nil {
			return nil, err
		}
		var path string
		var doc []byte
		if relay != nil {
			path = filepath.Join(relay.dir, "settings.json")
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			doc = raw
		} else {
			path = filepath.Join(dir, "settings.json")
			doc = built.Settings
		}
		merged, err := withNextTurnHooks(doc, nextTurnCommand(d.nextTurnExe, dir))
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, merged, 0o600); err != nil {
			return nil, err
		}
		p := &nextTurnPrep{dir: dir, drop: drop}
		if relay == nil {
			p.args = []string{"--settings", path}
			built.Settings = nil
		}
		return p, nil
	}()
	if err != nil {
		drop()
		log.Printf("tmux: a waiting message will be refused for session %q — its hooks could not be set up: %v (#749)", name, err)
		return nil
	}
	return prep
}

func nextTurnCommand(exe, dir string) string {
	// `|| true`: a hook that fails shows the person an error, or blocks their
	// prompt. A binary that has moved must do neither.
	return strings.Join([]string{shQuote(exe), "next-turn-hook", "--dir", shQuote(dir), "||", "true"}, " ")
}

// withNextTurnHooks adds the hooks to a launch settings document, after any
// the document already names for the same event.
func withNextTurnHooks(doc []byte, command string) ([]byte, error) {
	out := map[string]json.RawMessage{}
	if len(strings.TrimSpace(string(doc))) > 0 {
		if err := json.Unmarshal(doc, &out); err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]json.RawMessage{}
		}
	}
	hooks := map[string]json.RawMessage{}
	if raw, has := out["hooks"]; has {
		if err := json.Unmarshal(raw, &hooks); err != nil || hooks == nil {
			return nil, fmt.Errorf("the settings' own hooks are not an object")
		}
	}
	entry, err := json.Marshal(map[string]any{"matcher": "", "hooks": []any{map[string]any{
		"type": "command", "command": command, "timeout": nextTurnHookTimeout,
	}}})
	if err != nil {
		return nil, err
	}
	for _, event := range nextTurnHookEvents {
		var list []json.RawMessage
		if raw, has := hooks[event]; has {
			if err := json.Unmarshal(raw, &list); err != nil {
				return nil, fmt.Errorf("the settings' own %s hooks are not a list", event)
			}
		}
		merged, err := json.Marshal(append(slices.Clone(list), entry))
		if err != nil {
			return nil, err
		}
		hooks[event] = merged
	}
	raw, err := json.Marshal(hooks)
	if err != nil {
		return nil, err
	}
	out["hooks"] = raw
	return json.Marshal(out)
}

// liveSession is nil when a session of this id exists, ErrNoSuchSession when
// the listing has none. It reads no screen.
func (d *Driver) liveSession(ctx context.Context, id string) error {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	live, err := d.sessionLive(ctx, id)
	if err != nil {
		return err
	}
	if !live {
		return fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, id)
	}
	return nil
}

// NextTurnCheck implements driver.NextTurnDeliverer.
func (d *Driver) NextTurnCheck(ctx context.Context, ref fleet.SessionRef) (int, string, error) {
	if d.nextTurnRoot() == "" {
		return 0, "this service cannot deliver a message that waits for a next turn here: it has no binary for the session's hooks to run, or no state directory", nil
	}
	if err := d.liveSession(ctx, ref.ID); err != nil {
		return 0, "", err
	}
	s, ok := d.nextTurnSpool(ref.ID)
	if !ok {
		return 0, "this session was started without the hook that delivers a waiting message (before this service had it, or not by this service); it can take one once it is started again through this service", nil
	}
	if !s.Ready() {
		return 0, "this session has not run the hook that delivers a waiting message yet: it is still starting, or hooks are switched off in its settings", nil
	}
	return nextturn.MaxMessageChars, "", nil
}

// StageNextTurn implements driver.NextTurnDeliverer. It reads no listing: the
// pass has just asked NextTurnPoll whether the session is there.
func (d *Driver) StageNextTurn(ctx context.Context, ref fleet.SessionRef, msg driver.NextTurnMessage) error {
	s, ok := d.nextTurnSpool(ref.ID)
	if !ok {
		if err := d.liveSession(ctx, ref.ID); err != nil {
			return err
		}
		return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
			Message: "this session no longer has the hook that delivers a waiting message"}
	}
	return s.Stage(nextturn.Message{ID: msg.ID, Seq: msg.Seq, Text: msg.Text,
		ExpiresAt: time.Time(msg.ExpiresAt), Delivery: msg.Delivery})
}

// WithdrawNextTurn implements driver.NextTurnDeliverer.
func (d *Driver) WithdrawNextTurn(ref fleet.SessionRef, id string) bool {
	s, ok := d.nextTurnSpool(ref.ID)
	if !ok {
		return true // nothing was ever staged
	}
	return s.Withdraw(id)
}

// NextTurnPoll implements driver.NextTurnDeliverer. A directory outlives its
// session until a sweep, so the listing is what says the session is there.
func (d *Driver) NextTurnPoll(ctx context.Context, ref fleet.SessionRef) ([]driver.NextTurnResult, error) {
	var out []driver.NextTurnResult
	if s, ok := d.nextTurnSpool(ref.ID); ok {
		s.Confirm()
		for _, r := range s.Results() {
			out = append(out, driver.NextTurnResult{ID: r.ID, Outcome: r.Outcome, Reason: r.Reason})
		}
	}
	return out, d.liveSession(ctx, ref.ID)
}

// ForgetNextTurn implements driver.NextTurnDeliverer.
func (d *Driver) ForgetNextTurn(ref fleet.SessionRef, id string) {
	if s, ok := d.nextTurnSpool(ref.ID); ok {
		s.Forget(id)
	}
}
