package kit

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"
	"unicode"
)

// The restart side of the disruptive tier. A service is restarted only through
// the command the operator configured for it (its service manager), and the
// restart is proved by the service's own health: nothing here signals a service
// process or reaches the terminal multiplexer.

// restartRefused are the words a restart command may not carry. The first four
// end processes, and the last is the multiplexer the sessions live in.
var restartRefused = map[string]bool{
	"kill": true, "pkill": true, "killall": true, "kill-server": true, "tmux": true,
}

// CheckRestartCommand refuses a restart command that names a way to end a
// process or to reach the multiplexer. It is a tripwire for a misconfigured
// run, not a sandbox: it reads words, so it says nothing about what a script the
// command starts does.
func CheckRestartCommand(command string) error {
	words := strings.FieldsFunc(command, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_'
	})
	for _, w := range words {
		if w = strings.ToLower(strings.Trim(w, "-")); restartRefused[w] {
			return fmt.Errorf("a restart command may not use %q: restart through the service manager, never by ending a process or touching the multiplexer", w)
		}
	}
	return nil
}

// DisruptiveTimeouts are the disruptive tier's run budgets for a restart wait:
// the smallest -timeout it accepts, the one it assumes, and what it keeps back
// for teardown (which may have to wait out a restart before it can close
// anything). A run restarts three times and may wait twice for each, so a longer
// wait raises the floor six times over.
func DisruptiveTimeouts(wait time.Duration) (floor, def, reserve time.Duration) {
	floor = 45 * time.Minute
	if wait > DefaultRestartWait {
		floor += 6 * (wait - DefaultRestartWait)
	}
	return floor, floor + 15*time.Minute, wait + 3*time.Minute
}

// RunRestart runs a restart command on the host and returns what it printed.
//
// The command is shielded from the interrupt a terminal sends to the whole
// foreground process group: a context that is not cancelled is not enough, since
// the signal reaches the child directly, and a restart cut off halfway can leave
// the service stopped. An ignored signal is inherited, and ssh keeps it ignored.
func (h *Host) RunRestart(ctx context.Context, command string) ([]byte, error) {
	var cmd *exec.Cmd
	if h.Remote() {
		cmd = exec.CommandContext(ctx, "sh", "-c", `trap '' INT; exec ssh "$1" "$2"`, "sh", h.SSH, command)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", "trap '' INT; "+command)
	}
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("restart command failed: %w", err)
	}
	return out, nil
}

// Restarter restarts one machine's service and proves that it did.
type Restarter struct {
	Machine MachineID
	// Service is a client for that machine's OWN service: a peer list carries
	// no start time, so there is no proof through the entry.
	Service *Client
	// Command runs the configured restart command.
	Command func(ctx context.Context) ([]byte, error)
	// Wait is how long the service has to answer again after one run of the
	// command; Poll is the pause between looks (default 2s).
	Wait time.Duration
	Poll time.Duration
	// Runtimes must be available again before the restart counts.
	Runtimes []RuntimeID
}

// RestartResult is what a restart showed.
type RestartResult struct {
	Before, After Health
	// Runs is how often the command ran (at most twice).
	Runs int
	// Up says the service answered at the end. False means it is down, and no
	// later round may restart anything.
	Up bool
	// Restarted says a later start time was seen.
	Restarted bool
	// Output is what the last failing run printed. It is for the operator's
	// terminal, never the report.
	Output string
}

// healthTimeout bounds one health read while a service is coming back.
const healthTimeout = 5 * time.Second

// Restart runs the command and waits for the service to answer with a LATER
// start time: exit status 0 alone proves nothing. If that does not happen, the
// command is run once more and waited for again (recovery); either way the
// restart is then a failure, and Up says whether the service is there.
//
// It deliberately ignores ctx's cancellation: once a restart is issued, the run
// must see it through to a service that answers.
func (r *Restarter) Restart(ctx context.Context) (RestartResult, error) {
	ctx = context.WithoutCancel(ctx)
	var res RestartResult
	before, err := r.health(ctx)
	if err != nil {
		return res, fmt.Errorf("read health before the restart: %w", err)
	}
	res.Before, res.Up = before, true
	started, err := time.Parse(time.RFC3339Nano, before.StartedAt)
	if err != nil {
		return res, fmt.Errorf("the service reports no start time to compare against: %w", err)
	}

	var first, last error
	for res.Runs < 2 {
		res.Runs++
		cctx, cancel := context.WithTimeout(ctx, r.Wait)
		out, err := r.Command(cctx)
		cancel()
		if err == nil {
			var after Health
			if after, err = r.awaitRestart(ctx, started); err == nil {
				res.After, res.Restarted, res.Up = after, true, true
				var errs []error
				if first != nil {
					errs = append(errs, fmt.Errorf("the restart did not work the first time (%w) and did when run again", first))
				}
				if !SameBuild(before.Build, after.Build) {
					errs = append(errs, fmt.Errorf("the build changed from %q to %q: this run measured an update, not a restart",
						before.Build.Revision, after.Build.Revision))
				}
				return res, errors.Join(errs...)
			}
		} else {
			res.Output = truncate(out, 2000)
		}
		if first == nil {
			first = err
		}
		last = err
	}
	_, herr := r.health(ctx)
	res.Up = herr == nil
	return res, fmt.Errorf("the service was not restarted by two runs of the command: %w", last)
}

// Verify reads the start time again. A second change with no restart asked for
// is a service that restarts on its own.
func (r *Restarter) Verify(ctx context.Context, after Health) error {
	now, err := r.health(ctx)
	if err != nil {
		return fmt.Errorf("read health at the end of the round: %w", err)
	}
	if now.StartedAt != after.StartedAt {
		return fmt.Errorf("the service restarted again on its own (started %s, then %s): a crash loop", after.StartedAt, now.StartedAt)
	}
	return nil
}

func (r *Restarter) health(ctx context.Context) (Health, error) {
	hctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	resp, err := r.Service.Get(hctx, "/v1/health")
	if err != nil {
		return Health{}, err
	}
	if err := resp.Expect(200); err != nil {
		return Health{}, err
	}
	var h Health
	if err := resp.Decode(&h); err != nil {
		return Health{}, err
	}
	return h, nil
}

// awaitRestart polls until the service answers with a start time later than
// before and its runtimes are available.
func (r *Restarter) awaitRestart(ctx context.Context, before time.Time) (Health, error) {
	poll := r.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	deadline := time.Now().Add(r.Wait)
	for {
		h, err := r.health(ctx)
		if err == nil {
			var at time.Time
			switch at, err = time.Parse(time.RFC3339Nano, h.StartedAt); {
			case err != nil:
			case !at.After(before):
				err = errors.New("the service still reports the start time it had before the restart")
			default:
				if err = r.runtimesAvailable(ctx); err == nil {
					return h, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return Health{}, fmt.Errorf("not back within %s: %w", r.Wait, err)
		}
		time.Sleep(poll)
	}
}

func (r *Restarter) runtimesAvailable(ctx context.Context) error {
	if len(r.Runtimes) == 0 {
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	resp, err := r.Service.Get(rctx, "/v1/runtimes")
	if err != nil {
		return err
	}
	if err := resp.Expect(200); err != nil {
		return err
	}
	var rr Runtimes
	if err := resp.Decode(&rr); err != nil {
		return err
	}
	for _, want := range r.Runtimes {
		ok := false
		for _, row := range rr.Items {
			if row.Machine == r.Machine && row.Runtime == want && RuntimeAvailable(row.Status) {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("runtime %s is not available yet", want)
		}
	}
	return nil
}

// SameBuild reports whether two build stamps name the same build.
func SameBuild(a, b Build) bool {
	version := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	return a.Revision == b.Revision && a.Modified == b.Modified && a.Time == b.Time &&
		version(a.Version) == version(b.Version)
}

// ForeignSessions reads a machine's own session list before a restart and
// returns the sessions this run did not create. It returns a Skip when the
// restart must not happen: the list is incomplete, another run of the suite is
// open there, or the service holds other sessions and the run was not told it
// may restart around them (mode DisruptiveShared).
func ForeignSessions(list *SessionList, runID, mode string) ([]Session, error) {
	if !list.Complete {
		return nil, Skipf("cannot tell whose sessions are there: the session list is incomplete")
	}
	var others []Session
	for _, s := range list.Items {
		stamp, suite := s.Labels["e2e-run"]
		switch {
		case !suite:
			others = append(others, s)
		case stamp != runID:
			return nil, Skipf("another run of this suite has a session open on the machine")
		}
	}
	if len(others) > 0 && mode != DisruptiveShared {
		return nil, Skipf("the service holds %d session(s) this run did not create; set %s=%s to restart it anyway",
			len(others), EnvDisruptive, DisruptiveShared)
	}
	return others, nil
}

// CompareOthers is D0: what a restart did to the sessions this run did not
// create. A session that is gone and is not in the closed list, or one that
// reads `unknown` and did not before, is a problem. closed holds the ids the
// service lists as closed since before the restart.
func CompareOthers(before, after []Session, closed map[string]bool) []string {
	now := make(map[string]Session, len(after))
	for _, s := range after {
		now[s.ID] = s
	}
	var out []string
	for _, was := range before {
		is, ok := now[was.ID]
		switch {
		case !ok && !closed[was.ID]:
			out = append(out, fmt.Sprintf("session %s is gone and is not listed as closed", was.ID))
		case ok && is.State.Status == "unknown" && was.State.Status != "unknown":
			out = append(out, fmt.Sprintf("session %s became unknown (it was %s)", was.ID, was.State.Status))
		}
	}
	sort.Strings(out)
	return out
}
