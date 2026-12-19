// Package statusline is the two halves of muster #577: how the plan's usage
// figures get from the agent CLI's status line to the service, and how the
// person's own status line keeps working while they do.
//
// # The route
//
// The CLI hands its status line command a JSON document on standard input every
// time it redraws. When the CLI has seen a plan window it carries
// `rate_limits.<window>.{used_percentage, resets_at}` in it. That is the only
// place the figures are, and a command the CLI runs is the only way to see them,
// so a session that is to report them is started with the service's own command
// in the status line slot (Relay). The command leaves the figures in a file in
// the service's state directory (Figures, Write) and the service reads them back
// (Read). Nothing here reads a credential, and nothing but a percentage, a window
// name and a reset time is ever written: the rest of the document (the
// transcript's path, the working directory, the cost) is never kept.
//
// # The person's own status line
//
// A status line is one slot, so putting the relay in it displaces whatever
// the person had there. Relay therefore finds the command the CLI would have run
// without it (OwnCommand, over the settings layers the session still reads) and
// runs it with the same document on standard input, and what it prints is what
// the relay prints. A session with no status line of its own gets an empty one,
// which is what it had before.
//
// A relay is only ever started for a session whose creator, or whose machine,
// opted in. With the opt-in off none of this exists: the service does not touch
// the CLI's status line.
package statusline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// FileName is the one file in a session's directory that holds its figures.
const FileName = "figures.json"

// Window is one usage window as the relay recorded it. Window is the wire name
// (see WindowName), UsedPercent is 0 to 100 and may exceed 100, ResetsAt is when
// the window starts again.
type Window struct {
	Window      string    `json:"window"`
	UsedPercent float64   `json:"usedPercent"`
	ResetsAt    time.Time `json:"resetsAt"`
}

// Account is the engine account a relay run was signed in to (muster #632): the
// email the engine's own account metadata names, and the plan it reports ("pro",
// "max", …). Plan is empty when the engine names none; both are empty when no
// account metadata was read at all. It carries no token and no secret, and the
// email is never logged.
type Account struct {
	Email string `json:"email,omitempty"`
	Plan  string `json:"plan,omitempty"`
}

// Figures is what one session's relay last saw. Credential names the credential
// the session runs on (the driver's own opaque name for it), because a plan's
// figures belong to the account and sessions on two accounts report two sets.
// Account is the account the relay was signed in to when it recorded these
// windows, so a login switch mid-session leaves the old account's windows with
// the old account rather than merging them into the new one.
type Figures struct {
	Credential string    `json:"credential"`
	Account    *Account  `json:"account,omitempty"`
	Windows    []Window  `json:"windows"`
	FetchedAt  time.Time `json:"fetchedAt"`
}

// WindowName is the wire name of a window the CLI calls key: "five_hour" is
// "5h", "seven_day" is "weekly", and "seven_day_<model>" is "<model>-weekly". A
// key it has no rule for is passed on with its underscores as hyphens, so an
// unknown window is still shown and never dropped (the set is open on read).
func WindowName(key string) string {
	switch key {
	case "five_hour":
		return "5h"
	case "seven_day":
		return "weekly"
	}
	if model, ok := strings.CutPrefix(key, "seven_day_"); ok && model != "" {
		return strings.ReplaceAll(model, "_", "-") + "-weekly"
	}
	return strings.ReplaceAll(key, "_", "-")
}

// input is the part of the CLI's document this package reads.
type input struct {
	Cwd       string `json:"cwd"`
	Workspace struct {
		CurrentDir string `json:"current_dir"`
		ProjectDir string `json:"project_dir"`
	} `json:"workspace"`
	RateLimits map[string]struct {
		UsedPercentage *float64        `json:"used_percentage"`
		ResetsAt       json.RawMessage `json:"resets_at"`
	} `json:"rate_limits"`
}

// ParseFigures reads the figures out of the CLI's document, or reports that it
// carries none. A window with no percentage or no reading of its reset time is
// not a figure and is left out; the result is sorted by name so two readings of
// the same document are equal. It never fails on a document it does not
// understand: that is "no figures", and the status line goes on.
func ParseFigures(doc []byte) []Window {
	var in input
	if json.Unmarshal(doc, &in) != nil {
		return nil
	}
	var out []Window
	for key, w := range in.RateLimits {
		if w.UsedPercentage == nil || math.IsNaN(*w.UsedPercentage) || math.IsInf(*w.UsedPercentage, 0) {
			continue
		}
		at, ok := parseResetsAt(w.ResetsAt)
		if !ok {
			continue
		}
		out = append(out, Window{Window: WindowName(key), UsedPercent: *w.UsedPercentage, ResetsAt: at.UTC()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Window < out[j].Window })
	return out
}

// parseResetsAt reads a reset time given as Unix seconds (milliseconds when the
// number is that large) or as an RFC 3339 string.
func parseResetsAt(raw json.RawMessage) (time.Time, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return time.Time{}, false
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		if n <= 0 || math.IsNaN(n) || math.IsInf(n, 0) {
			return time.Time{}, false
		}
		if n > 1e11 {
			return time.UnixMilli(int64(n)), true
		}
		return time.Unix(int64(n), 0), true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ReadAccount reads the engine's own account metadata at path and returns the
// signed-in account it names, or the zero Account when the file is absent,
// unreadable, not JSON, or names no account. It reads only the account's email
// and plan, never a token: the rest of the file (tokens, project state) is never
// touched, and an email read here is never logged.
//
// The email field is the one confirmed on a real engine store
// (oauthAccount.emailAddress). The plan is read from the first field that names
// one (oauthAccount.subscriptionType, then oauthAccount.organizationType with
// the engine's "claude_" prefix removed, then a top-level subscriptionType):
// which of them a given engine build writes is not pinned here, and a build that
// names none reads as unknown.
func ReadAccount(path string) Account {
	data, err := os.ReadFile(path)
	if err != nil {
		return Account{}
	}
	var doc struct {
		OAuthAccount *struct {
			EmailAddress     string `json:"emailAddress"`
			SubscriptionType string `json:"subscriptionType"`
			OrganizationType string `json:"organizationType"`
		} `json:"oauthAccount"`
		SubscriptionType string `json:"subscriptionType"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return Account{}
	}
	var a Account
	if doc.OAuthAccount != nil {
		a.Email = strings.TrimSpace(doc.OAuthAccount.EmailAddress)
		a.Plan = planName(doc.OAuthAccount.SubscriptionType, doc.OAuthAccount.OrganizationType)
	}
	// An account is named by its email: with none there is no account to report,
	// and a bare top-level plan is not attributed to anyone.
	if a.Email == "" {
		return Account{}
	}
	if a.Plan == "" {
		a.Plan = planName(doc.SubscriptionType, "")
	}
	return a
}

// planName is the plan the engine's metadata names, as the engine spells it: a
// subscription type when it carries one, else an organization type with the
// engine's own "claude_" prefix stripped ("claude_max" -> "max"). Empty when
// neither names one.
func planName(subscription, organization string) string {
	if s := strings.TrimSpace(subscription); s != "" {
		return s
	}
	if o := strings.TrimSpace(organization); o != "" {
		return strings.TrimPrefix(o, "claude_")
	}
	return ""
}

// Write records a session's figures in dir as FileName, atomically and owner-only,
// merging with what is there: a window the document no longer carries keeps its
// last reading (the CLI sends a window only once it has seen it, and a status
// line redraw that lacks one says nothing about it). A window whose reset time
// has passed is dropped, as the reader does. Write with no windows changes nothing.
//
// account is the account this redraw was recorded under. A redraw that names a
// different account than the file's is a login switch: the old windows belong to
// the account that is gone, so they are dropped rather than merged into the new
// account's reading (muster #632). An account either side cannot name is not a
// switch: nothing is dropped when it cannot be told apart.
func Write(dir, credential string, account Account, windows []Window, now time.Time) error {
	if len(windows) == 0 {
		return nil
	}
	merged := map[string]Window{}
	if prev, err := ReadFile(filepath.Join(dir, FileName)); err == nil {
		if !accountChanged(prev.Account, account) {
			for _, w := range prev.Windows {
				if w.ResetsAt.After(now) {
					merged[w.Window] = w
				}
			}
		}
	}
	for _, w := range windows {
		merged[w.Window] = w
	}
	f := Figures{Credential: credential, Account: stampAccount(account), FetchedAt: now.UTC().Truncate(time.Second)}
	for _, w := range merged {
		f.Windows = append(f.Windows, w)
	}
	sort.Slice(f.Windows, func(i, j int) bool { return f.Windows[i].Window < f.Windows[j].Window })
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".figures-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, filepath.Join(dir, FileName)); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// stampAccount is the account as the figures file keeps it: nil when nothing
// names an account, so a file from an engine whose metadata could not be read
// carries no account rather than an empty one.
func stampAccount(a Account) *Account {
	if a.Email == "" && a.Plan == "" {
		return nil
	}
	return &a
}

// accountChanged reports whether next is a different account than the one the
// file last recorded. An account either side cannot name is not a change: the
// old windows are kept when the two cannot be told apart.
func accountChanged(prev *Account, next Account) bool {
	if prev == nil || prev.Email == "" || next.Email == "" {
		return false
	}
	return prev.Email != next.Email
}

// ReadFile reads one figures file.
func ReadFile(path string) (Figures, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Figures{}, err
	}
	var f Figures
	if err := json.Unmarshal(data, &f); err != nil {
		return Figures{}, err
	}
	return f, nil
}

// Merge is the figures of one credential across the sessions that report it: each
// window comes from the newest file that carries it, a window whose reset time has
// passed is left out (its usage is unknown until the CLI reports it again), and
// FetchedAt is the newest reading used. ok is false when nothing is left.
func Merge(files []Figures, now time.Time) (windows []Window, fetchedAt time.Time, ok bool) {
	sorted := append([]Figures(nil), files...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].FetchedAt.After(sorted[j].FetchedAt) })
	seen := map[string]bool{}
	for _, f := range sorted {
		for _, w := range f.Windows {
			if seen[w.Window] || !w.ResetsAt.After(now) {
				continue
			}
			seen[w.Window] = true
			windows = append(windows, w)
			if f.FetchedAt.After(fetchedAt) {
				fetchedAt = f.FetchedAt
			}
		}
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i].Window < windows[j].Window })
	return windows, fetchedAt, len(windows) > 0
}

// Options is what one relay run is told by its command line.
type Options struct {
	// Dir is the session's figures directory.
	Dir string
	// Credential is the name of the credential the session runs on.
	Credential string
	// AccountPath is the engine's own account metadata file, read on every run so
	// a login switch mid-session is seen: the email and plan it names stamp the
	// figures recorded. Empty records figures with no account.
	AccountPath string
	// Isolated is true for a session started with isolateConfiguration: the CLI
	// then reads only the project's own settings, so only that layer can hold the
	// person's status line.
	Isolated bool
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// OwnTimeout bounds the person's own command. Zero is OwnTimeoutDefault.
	OwnTimeout time.Duration
	// Home and ConfigDir are where the user layer lives (the CLI's own rule:
	// $CLAUDE_CONFIG_DIR, else <home>/.claude). Empty reads the environment.
	Home, ConfigDir string
}

// OwnTimeoutDefault is how long the person's own status line command may run.
const OwnTimeoutDefault = 5 * time.Second

// Relay is the status line command. It reads the CLI's document from in, records
// its figures (never failing the line for a reason of its own), and writes to out
// what the person's own status line prints for the same document.
func Relay(ctx context.Context, in io.Reader, out io.Writer, o Options) error {
	doc, err := io.ReadAll(io.LimitReader(in, 1<<20))
	if err != nil {
		return err
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	if o.Dir != "" {
		account := Account{}
		if o.AccountPath != "" {
			account = ReadAccount(o.AccountPath)
		}
		_ = Write(o.Dir, o.Credential, account, ParseFigures(doc), now())
	}
	cmd := OwnCommand(doc, o)
	if cmd == "" {
		return nil
	}
	timeout := o.OwnTimeout
	if timeout <= 0 {
		timeout = OwnTimeoutDefault
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := exec.CommandContext(ctx, "sh", "-c", cmd)
	c.Stdin = bytes.NewReader(doc)
	c.Stdout = out
	// The person's command is theirs: its errors are the CLI's to hide, as they
	// are when the CLI runs it directly.
	c.Stderr = io.Discard
	if dir := projectDir(doc); dir != "" {
		c.Dir = dir
	}
	c.WaitDelay = time.Second
	err = c.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil
	}
	return err
}

// projectDir is the working directory the CLI reports in its document.
func projectDir(doc []byte) string {
	var in input
	if json.Unmarshal(doc, &in) != nil {
		return ""
	}
	for _, d := range []string{in.Workspace.CurrentDir, in.Cwd, in.Workspace.ProjectDir} {
		if d != "" && filepath.IsAbs(d) {
			if st, err := os.Stat(d); err == nil && st.IsDir() {
				return d
			}
		}
	}
	return ""
}

// OwnCommand is the status line command the CLI would have run for this session
// had the relay not taken the slot: the highest-precedence settings layer the
// session reads that names one. The layers, strongest first, are the machine's
// managed file, the working directory's local settings, its project settings, and
// the user's. A session started with isolateConfiguration reads the managed file
// and the project settings only. A layer that is absent, unreadable, not JSON or
// names no command is passed over, so one broken file never takes the others'
// status line with it. Empty means there is none.
func OwnCommand(doc []byte, o Options) string {
	dir := projectDir(doc)
	if dir == "" {
		dir, _ = os.Getwd()
	}
	var layers []string
	layers = append(layers, managedSettingsPaths()...)
	if dir != "" {
		if !o.Isolated {
			layers = append(layers, filepath.Join(dir, ".claude", "settings.local.json"))
		}
		layers = append(layers, filepath.Join(dir, ".claude", "settings.json"))
	}
	if !o.Isolated {
		cfg := o.ConfigDir
		if cfg == "" {
			cfg = os.Getenv("CLAUDE_CONFIG_DIR")
		}
		if cfg == "" {
			home := o.Home
			if home == "" {
				home, _ = os.UserHomeDir()
			}
			if home != "" {
				cfg = filepath.Join(home, ".claude")
			}
		}
		if cfg != "" {
			layers = append(layers, filepath.Join(cfg, "settings.json"))
		}
	}
	for _, p := range layers {
		if c := statusLineCommandIn(p); c != "" {
			return c
		}
	}
	return ""
}

// managedSettingsPaths is where an administrator's managed settings live.
func managedSettingsPaths() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{"/Library/Application Support/ClaudeCode/managed-settings.json"}
	case "windows":
		return nil
	}
	return []string{"/etc/claude-code/managed-settings.json"}
}

// statusLineCommandIn is the status line command one settings file names.
func statusLineCommandIn(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var s struct {
		StatusLine *struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"statusLine"`
	}
	if json.Unmarshal(data, &s) != nil || s.StatusLine == nil {
		return ""
	}
	if s.StatusLine.Type != "" && s.StatusLine.Type != "command" {
		return ""
	}
	return strings.TrimSpace(s.StatusLine.Command)
}
