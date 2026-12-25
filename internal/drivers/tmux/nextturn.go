package tmux

// Messages that wait for a session's next turn (muster #749, docs/adr/749):
// this driver's half.
//
// Nothing is typed. The session is started with two of the engine's hooks
// pointing at this service's own binary, and a directory of its own; at the end
// of a turn that something else started, the `Stop` hook takes what waits there
// and hands it to the model as hook feedback, which arrives with role `user`.
// internal/nextturn holds both the handover and what was measured about the
// engine.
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
	// the session's whole life, and it is what says which run of a name a
	// message was kept for; a rename rewrites this file. It is beside the box a
	// sandboxed session writes, never in it.
	nextTurnSessionFile = "session"
	// nextTurnInstancePrefix opens a directory's name.
	nextTurnInstancePrefix = "n-"
	// nextTurnHookTimeout is what the engine gives one hook call, in seconds.
	nextTurnHookTimeout = 10
)

// nextTurnHookEvents are the engine's hooks a session is started with: the one
// that proves hooks run, and the end of a turn.
var nextTurnHookEvents = []string{"SessionStart", "Stop"}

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

// nextTurnDirs lists the directories of the run that now carries session's name.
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
		if raw, err := os.ReadFile(filepath.Join(dir, nextTurnSessionFile)); err == nil && string(raw) == session && !nextTurnRetired(dir) {
			out = append(out, dir)
		}
	}
	return out
}

func nextTurnRetired(dir string) bool { return nextturn.Spool{Dir: dir}.Retired() }

// nextTurnAttemptDir is the directory a create's attempt recorded, when it is
// still there.
func (d *Driver) nextTurnAttemptDir(instance string) (string, bool) {
	root := d.nextTurnRoot()
	if root == "" || instance != filepath.Base(instance) || !strings.HasPrefix(instance, nextTurnInstancePrefix) {
		return "", false
	}
	dir := filepath.Join(root, instance)
	if _, err := os.Stat(filepath.Join(dir, nextTurnSessionFile)); err != nil {
		return "", false
	}
	return dir, true
}

// openNextTurnDirs are the directories a create with no answer yet points at.
// None of them is removed: the start may still arrive, and it carries the path.
func (d *Driver) openNextTurnDirs() map[string]bool {
	if d.idem == nil {
		return nil
	}
	return d.idem.openNextTurnDirs()
}

// nextTurnSpool is the directory of one run of session. ok is false when that run
// has none: it was dropped, or the name belongs to another run now. The error is
// a directory that could not be looked at, which is neither.
func (d *Driver) nextTurnSpool(session, instance string) (nextturn.Spool, bool, error) {
	root := d.nextTurnRoot()
	if root == "" || instance != filepath.Base(instance) || !strings.HasPrefix(instance, nextTurnInstancePrefix) {
		return nextturn.Spool{}, false, nil
	}
	dir := filepath.Join(root, instance)
	raw, err := os.ReadFile(filepath.Join(dir, nextTurnSessionFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nextturn.Spool{}, false, nil
	case err != nil:
		return nextturn.Spool{}, false, err
	case string(raw) != session:
		return nextturn.Spool{}, false, nil
	}
	return nextturn.Spool{Dir: dir}, true, nil
}

// dropNextTurn ends what a name held: it has no reader left. A directory that
// still holds a message or a result is retired instead, so the service can read
// what became of it, and the sweep removes it later.
//
// A directory an unanswered create points at is never removed. One whose hooks
// have not run is left as it is, for its start may still arrive; one whose hooks
// ran belongs to a run that is over, and is retired.
func (d *Driver) dropNextTurn(session string) {
	now := d.now()
	open := d.openNextTurnDirs()
	for _, dir := range d.nextTurnDirs(session) {
		s := nextturn.Spool{Dir: dir}
		attempt := open[filepath.Base(dir)]
		switch {
		case attempt && !s.Ready():
			continue
		case attempt || s.Holds():
			if err := s.Retire(now); err == nil || attempt {
				continue
			}
		}
		_ = os.RemoveAll(dir)
	}
}

// keepOnlyNextTurn retires every directory under name but keep, the one of the
// session that now holds it, and those of rec's other attempts.
func (d *Driver) keepOnlyNextTurn(name, keep string, rec *idemRecord) {
	now := d.now()
	others := d.nextTurnDirs(name)
	if rec != nil {
		for _, a := range rec.Attempts {
			if dir, ok := d.nextTurnAttemptDir(a.NextTurnDir); ok {
				others = append(others, dir)
			}
		}
	}
	for _, dir := range others {
		if filepath.Base(dir) == keep {
			continue
		}
		if err := (nextturn.Spool{Dir: dir}).Retire(now); err != nil {
			log.Printf("tmux: a waiting message of session %q may go unread — an earlier run's directory could not be retired: %v (#749)", name, err)
		}
	}
}

// adoptNextTurn gives name the directory of the attempt whose session was found,
// which is the one its hooks point at, and retires the others.
func (d *Driver) adoptNextTurn(name string, rec idemRecord, adopted idemAttempt) {
	if dir, ok := d.nextTurnAttemptDir(adopted.NextTurnDir); ok {
		err := (nextturn.Spool{Dir: dir}).Revive()
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, nextTurnSessionFile), []byte(name), 0o600)
		}
		if err != nil {
			log.Printf("tmux: a waiting message will be refused for session %q — its directory could not be taken over: %v (#749)", name, err)
		}
	}
	d.keepOnlyNextTurn(name, adopted.NextTurnDir, &rec)
}

// renameNextTurn moves a session's directory to its new name. Whatever an earlier
// run left under that name is over.
func (d *Driver) renameNextTurn(from, to string) {
	if from == to {
		return
	}
	open := d.openNextTurnDirs()
	var moving []string
	for _, dir := range d.nextTurnDirs(from) {
		// One a start has yet to arrive for stays under the old name.
		if !open[filepath.Base(dir)] || (nextturn.Spool{Dir: dir}).Ready() {
			moving = append(moving, dir)
		}
	}
	d.dropNextTurn(to)
	for _, dir := range moving {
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
	open := d.openNextTurnDirs()
	for _, e := range entries {
		if open[e.Name()] {
			continue
		}
		dir := filepath.Join(root, e.Name())
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < statusLineDirGrace {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, nextTurnSessionFile))
		if err == nil && live[string(raw)] && !nextTurnRetired(dir) {
			continue
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			continue // unknown is not "nobody's"
		}
		// What a session that just ended was handed, or was still to be handed,
		// is kept for the service's next pass to read, counted from now.
		if s := (nextturn.Spool{Dir: dir}); s.Holds() {
			if !s.Retired() && s.Retire(now) == nil {
				continue
			}
			if s.Unsettled(now) {
				continue
			}
		}
		_ = os.RemoveAll(dir)
	}
}

// nextTurnPrep is one create's directory.
type nextTurnPrep struct {
	// id is the directory's name.
	id   string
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
// prior is the record of earlier attempts under the same key that got no answer.
// Their start may still arrive, and it already names its directory: on its own
// command line, or in the status line's settings file, which this attempt
// writes again. So an attempt under the same name uses the same directory,
// unless a session has run its hooks there: that run is over.
//
// nil means this session starts without the hooks, and a waiting message to it
// is refused later: never a failed create.
func (d *Driver) prepareNextTurn(name string, built *fleet.SessionSpec, relay *statusLinePrep, prior *idemRecord) *nextTurnPrep {
	root := d.nextTurnRoot()
	if root == "" {
		return nil
	}
	// A directory left by an earlier session of this name is not this one's.
	d.dropNextTurn(name)
	dir, reused := "", false
	if prior != nil {
		for i := len(prior.Attempts) - 1; i >= 0 && !reused; i-- {
			if a := prior.Attempts[i]; a.Name == name {
				// One whose hooks ran has had its session, which read its
				// settings and is over: what waits there is not for this one.
				dir, reused = d.nextTurnAttemptDir(a.NextTurnDir)
				reused = reused && !(nextturn.Spool{Dir: dir}).Ready()
			}
		}
	}
	// drop removes only what this attempt alone made.
	drop := func() {}
	if !reused {
		dir = filepath.Join(root, nextturn.NewID(nextTurnInstancePrefix))
		drop = func() { _ = os.RemoveAll(dir) }
	}
	prep, err := func() (*nextTurnPrep, error) {
		s := nextturn.Spool{Dir: dir}
		if err := s.Prepare(); err != nil {
			return nil, err
		}
		if err := s.Revive(); err != nil {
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
		p := &nextTurnPrep{id: filepath.Base(dir), dir: dir, drop: drop}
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
	// The binary answers HandoverExit when it has something to hand over, and
	// only then does the hook exit 2, which is how a `Stop` hook hands text to
	// the model. Every other ending, a moved binary and a crash among them, is 0:
	// a hook that fails shows the person an error, and a `Stop` hook that exits 2
	// by accident keeps the turn going.
	return fmt.Sprintf("%s next-turn-hook --dir %s; test $? -ne %d || exit 2",
		shQuote(exe), shQuote(dir), nextturn.HandoverExit)
}

// withNextTurnGrant lets a sandboxed session run the hook: it reads the binary
// and its directory, and writes only the box in it.
func withNextTurnGrant(sb *fleet.SandboxSpec, exe, dir string) *fleet.SandboxSpec {
	out := *sb
	out.ReadPaths = slices.Clone(sb.ReadPaths)
	out.WritePaths = slices.Clone(sb.WritePaths)
	for _, p := range []string{exe, dir} {
		if !slices.Contains(out.ReadPaths, fleet.AbsolutePath(p)) {
			out.ReadPaths = append(out.ReadPaths, fleet.AbsolutePath(p))
		}
	}
	out.WritePaths = append(out.WritePaths, fleet.AbsolutePath((nextturn.Spool{Dir: dir}).Box()))
	return &out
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
func (d *Driver) NextTurnCheck(ctx context.Context, ref fleet.SessionRef) (driver.NextTurnTarget, string, error) {
	var none driver.NextTurnTarget
	if d.nextTurnRoot() == "" {
		return none, "this service cannot deliver a message that waits for a next turn here: it has no binary for the session's hooks to run, or no state directory", nil
	}
	if err := d.liveSession(ctx, ref.ID); err != nil {
		return none, "", err
	}
	dirs := d.nextTurnDirs(ref.ID)
	if len(dirs) == 0 {
		return none, "this session was started without the hook that delivers a waiting message (before this service had it, or not by this service); it can take one once it is started again through this service", nil
	}
	// A create that got no answer can leave a second directory under a name, for
	// a start that has not arrived: the one whose hooks ran is the session's.
	dir := dirs[0]
	for _, c := range dirs {
		if (nextturn.Spool{Dir: c}).Ready() {
			dir = c
			break
		}
	}
	target := driver.NextTurnTarget{MaxChars: nextturn.MaxMessageChars, Instance: filepath.Base(dir)}
	if !(nextturn.Spool{Dir: dir}).Ready() {
		return target, "this session has not run the hook that delivers a waiting message yet: it is still starting, or hooks are switched off in its settings", nil
	}
	return target, "", nil
}

// StageNextTurn implements driver.NextTurnDeliverer. It reads no listing: the
// pass has just asked NextTurnPoll whether the session is there.
func (d *Driver) StageNextTurn(_ context.Context, ref fleet.SessionRef, msg driver.NextTurnMessage) error {
	s, ok, err := d.nextTurnSpool(ref.ID, msg.Instance)
	if err != nil {
		return err
	}
	if !ok || nextTurnRetired(s.Dir) {
		return fmt.Errorf("%w: the run of %q this message was sent to has ended", fleet.ErrNoSuchSession, ref.ID)
	}
	return s.Stage(nextturn.Message{ID: msg.ID, Seq: msg.Seq, Text: msg.Text,
		ExpiresAt: time.Time(msg.ExpiresAt), Delivery: msg.Delivery})
}

// WithdrawNextTurn implements driver.NextTurnDeliverer.
func (d *Driver) WithdrawNextTurn(ref fleet.SessionRef, instance, id string) bool {
	s, ok, err := d.nextTurnSpool(ref.ID, instance)
	if err != nil || !ok {
		return false // what was in it cannot be told any more
	}
	return s.Withdraw(id)
}

// NextTurnPoll implements driver.NextTurnDeliverer. A directory outlives its
// session until a sweep, so the listing is what says the session is there.
//
// What the box says arrived is checked here against the transcript this driver
// resolves for the session itself: a session that may write the box names no file
// the service opens.
func (d *Driver) NextTurnPoll(ctx context.Context, ref fleet.SessionRef, instance string) ([]driver.NextTurnResult, error) {
	s, ok, err := d.nextTurnSpool(ref.ID, instance)
	if err != nil {
		return nil, err
	}
	lctx, cancel := d.bounded(ctx)
	defer cancel()
	rows, listErr := d.enumerateRows(lctx, driver.PassHold)
	var row *paneRow
	for i := range rows {
		if rows[i].session == ref.ID {
			row = &rows[i]
			break
		}
	}
	current := ok && !nextTurnRetired(s.Dir)
	var out []driver.NextTurnResult
	if ok {
		if current && row != nil && len(s.Claimed()) > 0 {
			if src, found := d.resolveTranscriptSource(lctx, ref, row); found {
				s.Confirm(src.path)
			}
		}
		for _, r := range s.Results() {
			out = append(out, driver.NextTurnResult{ID: r.ID, Outcome: r.Outcome, Reason: r.Reason})
		}
	}
	if listErr != nil {
		return out, listErr
	}
	if row == nil || !current {
		return out, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	return out, nil
}

// ForgetNextTurn implements driver.NextTurnDeliverer.
func (d *Driver) ForgetNextTurn(ref fleet.SessionRef, instance, id string) {
	if s, ok, _ := d.nextTurnSpool(ref.ID, instance); ok {
		s.Forget(id)
	}
}
