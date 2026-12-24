package tmux

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/statusline"
)

// Plan limits for the terminal runtime, from the engine's status line (muster #577).
//
// The CLI's status line command is handed a JSON document that carries the plan's
// usage windows once the CLI has seen them (internal/statusline says how they get
// from there to a file). The only way to receive it is to be the status line, so a
// session that is to report figures is started with the service's own relay
// command in that slot. That replaces the person's own status line, which is why
// it is an OPT-IN and never the default: with it off, this file does nothing at all
// and the session's status line is exactly what the person configured.
//
// # Where the opt-in is
//
// A create may say `statusLinePlanLimits` either way, and a machine may default it
// on (WithStatusLineRelay). The create wins, so a person can opt a session out on a
// machine that opts in and the reverse.
//
// # One --settings
//
// The CLI takes ONE `--settings`: measured on 2.1.347, a command line with two
// applied neither (the permission mode and model each named in one were both
// ignored). A create may carry launch `settings` of its own (#247), so with the
// opt-in on the two are merged into one owner-only file and that file is the only
// `--settings` the session gets. A create whose settings already name `statusLine`
// is refused: which of the two should win is the caller's to say.

const (
	// statusLineDirName is where the per-session directories live, under the state
	// directory.
	statusLineDirName = "statusline"
	// statusLineDirGrace is how long a directory with no live session is kept, so a
	// session created a moment ago and not yet in the multiplexer's listing is not
	// swept from under its own launch.
	statusLineDirGrace = 10 * time.Minute
	// statusLineSweepEvery bounds how often the sweep reads the directory.
	statusLineSweepEvery = time.Minute

	// statusLineProvider is the id the terminal runtime's credential row carries.
	statusLineProvider = "anthropic"
)

// Reasons the credential row carries no figures. Each is a sentence for a person
// and names no path, token or session.
const (
	statusLineReasonOff = "this service does not configure the engine's status line, which is where the plan's usage " +
		"comes from; opt in with statusLinePlanLimits on a create, or for the whole machine in the service configuration"
	statusLineReasonNone = "no session started with statusLinePlanLimits has reported plan usage yet; the engine reports a " +
		"window once it has seen it"
	statusLineReasonOwnCredential = "the sessions started with statusLinePlanLimits run on credentials of their own; " +
		"figures are reported for the machine's own sign-in only"
)

// statusLineConfig is what WithStatusLineRelay set.
type statusLineConfig struct {
	// exe is the absolute path of the service's own binary, which the engine runs
	// as `exe statusline-relay`.
	exe string
	// defaultOn is the per-machine opt-in.
	defaultOn bool
}

// WithStatusLineRelay sets how the driver relays the engine's status line (muster
// #577): exe is the absolute path of the service's own binary (the relay is its
// `statusline-relay` subcommand) and defaultOn is the per-machine opt-in. An empty
// exe means this driver cannot relay, whatever a create asks.
func WithStatusLineRelay(exe string, defaultOn bool) Option {
	return func(d *Driver) { d.statusLine = statusLineConfig{exe: exe, defaultOn: defaultOn} }
}

// statusLineRoot is where the per-session directories live, or why this driver has
// none.
func (d *Driver) statusLineRoot() (string, string) {
	if d.store == nil || d.store.Dir() == "" {
		return "", "this driver has no state directory to keep a session's plan usage in"
	}
	return filepath.Join(d.store.Dir(), statusLineDirName), ""
}

// statusLineDirFor is a session's directory, named by a hash of the session name
// for the reason the sandbox's is.
func statusLineDirFor(root, session string) string {
	sum := sha256.Sum256([]byte(session))
	return filepath.Join(root, "s-"+hex.EncodeToString(sum[:])[:24])
}

// canRelayStatusLine is whether this driver can start a session with the relay: it
// needs the default command builder (the flag is passed through it), the service's
// own binary to run, and a state directory to keep figures in.
func (d *Driver) canRelayStatusLine() bool {
	_, why := d.statusLineRoot()
	return d.buildsClaudeArgv && d.statusLine.exe != "" && why == ""
}

// statusLineWanted is the opt-in as it applies to spec: the create's own say, else
// the conversation it resumes if that ran with the relay (muster #594), else the
// machine's.
func (d *Driver) statusLineWanted(spec fleet.SessionSpec) bool {
	if spec.StatusLinePlanLimits != nil {
		return *spec.StatusLinePlanLimits
	}
	if d.resumedStatusLineOptIn(spec) {
		return true
	}
	return d.statusLine.defaultOn
}

// checkStatusLine is the driver's refusal, made before any side effect, of an
// opt-in it cannot honour or must not. A machine default that cannot be honoured is
// not a refusal: the machine said "when you can", the create said nothing, and the
// session starts as it would with the opt-in off.
func (d *Driver) checkStatusLine(spec fleet.SessionSpec) error {
	if !d.statusLineWanted(spec) {
		return nil
	}
	if !d.canRelayStatusLine() {
		if spec.StatusLinePlanLimits != nil {
			why := "its command line is built by a replacement builder that is not known to pass the flag that sets the status line"
			if _, w := d.statusLineRoot(); w != "" {
				why = w
			} else if d.statusLine.exe == "" {
				why = "it does not know the path of the service's own binary"
			}
			return &fleet.Error{
				Kind:    fleet.ErrorUnsupported,
				Message: "create: this driver cannot relay the engine's status line (" + why + "); leave out statusLinePlanLimits (#577)",
				Machine: d.machine,
			}
		}
		return nil
	}
	if keys := fleet.LaunchSettingsKeys(spec.Settings); slices.Contains(keys, "statusLine") {
		return &fleet.Error{
			Kind: fleet.ErrorInvalid,
			Message: "create: settings names statusLine, and statusLinePlanLimits puts the service's own command in that slot; " +
				"send one of the two (#577)",
			Machine: d.machine,
		}
	}
	return nil
}

// statusLinePrep is what one create's opt-in becomes.
type statusLinePrep struct {
	dir  string
	args []string
	drop func()
}

// prepareStatusLine writes the session's settings file and returns the flag that
// loads it, or nil when this session is not relayed. built.Settings is cleared
// because the file carries them. isolated is the create's isolateConfiguration.
func (d *Driver) prepareStatusLine(spec fleet.SessionSpec, name string, built *fleet.SessionSpec) (*statusLinePrep, error) {
	if !d.statusLineWanted(spec) || !d.canRelayStatusLine() {
		return nil, nil
	}
	root, _ := d.statusLineRoot()
	dir := statusLineDirFor(root, name)
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create: preparing the status line relay: %w", err)
	}
	drop := func() { _ = os.RemoveAll(dir) }
	merged, err := statusLineSettings(spec, d.statusLine.exe, dir, credentialIdentity(spec.Env), d.credentialPath)
	if err != nil {
		drop()
		return nil, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + err.Error() + " (#577)", Machine: d.machine}
	}
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, merged, 0o600); err != nil {
		drop()
		return nil, fmt.Errorf("create: preparing the status line relay: %w", err)
	}
	built.Settings = nil
	return &statusLinePrep{dir: dir, args: []string{"--settings", path}, drop: drop}, nil
}

// statusLineSettings is the one settings document the session starts with: the
// create's own launch settings (already validated) and the relay as the status line.
func statusLineSettings(spec fleet.SessionSpec, exe, dir, credential, accountPath string) ([]byte, error) {
	doc := map[string]json.RawMessage{}
	if s, err := fleet.ValidateLaunchSettings(spec.PermissionMode, spec.Settings); err != nil {
		return nil, err
	} else if s != "" {
		if err := json.Unmarshal([]byte(s), &doc); err != nil {
			return nil, err
		}
	}
	if _, has := doc["statusLine"]; has {
		return nil, fmt.Errorf("settings names statusLine, and statusLinePlanLimits puts the service's own command in that slot")
	}
	line, err := json.Marshal(map[string]string{
		"type":    "command",
		"command": statusLineCommand(exe, dir, credential, accountPath, spec.IsolateConfiguration),
	})
	if err != nil {
		return nil, err
	}
	doc["statusLine"] = line
	return json.Marshal(doc)
}

// statusLineCommand is the shell command the engine runs for its status line. Every
// word is quoted: the binary's and the directory's paths are the service's own, but
// they may hold a space. accountPath is the engine's own account metadata file; the
// relay reads it on every run (never at create) so a login switch mid-session is
// seen, and it is passed only when the driver knows one.
func statusLineCommand(exe, dir, credential, accountPath string, isolated bool) string {
	parts := []string{shQuote(exe), "statusline-relay", "--dir", shQuote(dir), "--credential", shQuote(credential)}
	if accountPath != "" {
		parts = append(parts, "--account", shQuote(accountPath))
	}
	if isolated {
		parts = append(parts, "--isolated")
	}
	return strings.Join(parts, " ")
}

// withStatusLineGrant is a sandbox request that also lets the relay run: read the
// service's binary and settings file, write the session's own directory. Never
// mutates the caller's request.
func withStatusLineGrant(sb *fleet.SandboxSpec, exe, dir string) *fleet.SandboxSpec {
	out := *sb
	out.ReadPaths = slices.Clone(sb.ReadPaths)
	out.WritePaths = slices.Clone(sb.WritePaths)
	if !slices.Contains(out.ReadPaths, fleet.AbsolutePath(exe)) {
		out.ReadPaths = append(out.ReadPaths, fleet.AbsolutePath(exe))
	}
	if !slices.Contains(out.WritePaths, fleet.AbsolutePath(dir)) {
		out.WritePaths = append(out.WritePaths, fleet.AbsolutePath(dir))
	}
	return &out
}

// dropStatusLine removes a session's directory: it has no reader left.
func (d *Driver) dropStatusLine(session string) {
	if root, why := d.statusLineRoot(); why == "" {
		_ = os.RemoveAll(statusLineDirFor(root, session))
	}
}

// sweepStatusLines removes directories no live session owns, as sweepAgentSpecs
// does for its own.
func (d *Driver) sweepStatusLines(rows []paneRow) {
	root, why := d.statusLineRoot()
	if why != "" {
		return
	}
	now := d.now()
	d.sandboxMu.Lock()
	if now.Sub(d.statusLineSwept) < statusLineSweepEvery {
		d.sandboxMu.Unlock()
		return
	}
	d.statusLineSwept = now
	d.sandboxMu.Unlock()

	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	live := map[string]bool{}
	for _, r := range rows {
		live[statusLineDirFor(root, r.session)] = true
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		if live[dir] {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < statusLineDirGrace {
			continue
		}
		_ = os.RemoveAll(dir)
	}
}

// Credentials implements driver.CredentialReporter for the terminal runtime (muster
// #577, #632): one row per account the machine's own sign-in has reported under,
// each naming that account (email, plan) and carrying that account's figures. The
// account signed in now is always a row, even before it has reported any figures.
// It reads files this service's own relay wrote and makes no request to the engine
// or a provider.
//
// The rows are the machine's own sign-in. A session that was handed a credential of
// its own (credentialVars) runs on another account whose figures a row would
// misstate, so those sessions' figures are not used, and when they are all there is
// the single row says so.
//
// A machine whose person switches between two logins keeps two rows: the readings
// the relay stamped with the account it was signed in to when it recorded them are
// grouped by that account, never merged across a switch. A reading the relay could
// not stamp (no account metadata to read) is attributed to whoever is signed in
// now, so a build with no reader still reports one row as before.
//
// A row's plan (muster #732) is the plan the store names now for the account
// signed in now, so an idle session's older saved word never holds the row back;
// another account's row takes its newest reading that names one (rowPlan).
func (d *Driver) Credentials() []fleet.RuntimeCredential {
	if !d.buildsClaudeArgv {
		return nil
	}
	current := d.readCredentialAccount()
	root, why := d.statusLineRoot()
	if why != "" {
		return []fleet.RuntimeCredential{d.credentialRow(current, &fleet.PlanLimits{Reason: statusLineReasonOff})}
	}
	type accountFigures struct {
		account  statusline.Account
		readings []statusline.AccountReading
	}
	var order []string
	groups := map[string]*accountFigures{}
	other := false
	reporting := false
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		reporting = true
		f, err := statusline.ReadFile(filepath.Join(root, e.Name(), statusline.FileName))
		if err != nil {
			continue
		}
		if f.Credential != credentialDefault {
			// A file holding only a baseline has reported no figures (muster #772).
			other = other || len(f.Accounts) > 0
			continue
		}
		for _, r := range f.Accounts {
			account := r.Account
			if account.Email == "" {
				account = current
			}
			g := groups[account.Email]
			if g == nil {
				g = &accountFigures{account: statusline.Account{Email: account.Email}}
				groups[account.Email] = g
				order = append(order, account.Email)
			}
			g.readings = append(g.readings, r)
		}
	}
	// noFigures is the reason a row carries when the machine can attribute no
	// reading to it, by the same rule the single-row fallback used.
	noFigures := func() *fleet.PlanLimits {
		switch {
		case other:
			return &fleet.PlanLimits{Reason: statusLineReasonOwnCredential}
		case reporting || d.statusLine.defaultOn:
			return &fleet.PlanLimits{Reason: statusLineReasonNone}
		}
		return &fleet.PlanLimits{Reason: statusLineReasonOff}
	}
	// The machine's own sign-in is always a row, even before it has reported any
	// figures: naming it is the point of the row (muster #632).
	if current.Email != "" && groups[current.Email] == nil {
		groups[current.Email] = &accountFigures{account: statusline.Account{Email: current.Email}}
		order = append(order, current.Email)
	}
	if len(order) > 0 {
		rows := make([]fleet.RuntimeCredential, 0, len(order))
		for _, key := range order {
			g := groups[key]
			account := g.account
			account.Plan = rowPlan(key, g.readings, current)
			limits := noFigures()
			if len(g.readings) > 0 {
				limits = mergedPlanLimits(g.readings, d.now())
			}
			rows = append(rows, d.credentialRow(account, limits))
		}
		sort.Slice(rows, func(i, j int) bool { return accountEmail(rows[i]) < accountEmail(rows[j]) })
		return rows
	}
	return []fleet.RuntimeCredential{d.credentialRow(current, noFigures())}
}

// rowPlan is the plan a credentials row names. The account signed in now takes
// the plan the engine's store names as read now, when it names one, so a saved
// reading from before a plan change never holds the row at the old word. Any
// other account — and a signed-in account whose store names no plan — takes the
// plan of its newest reading that names one, never the order the session
// directories happen to be read in (muster #732). Newest is by the reading's
// proven read time, and by fetchedAt only between readings that have none, so a
// reading an older build re-stamped on an idle redraw ranks below a proven one
// (muster #772). Empty when nothing names one.
func rowPlan(email string, readings []statusline.AccountReading, current statusline.Account) string {
	if email == current.Email && current.Plan != "" {
		return current.Plan
	}
	var plan string
	var proven, saved time.Time
	for _, r := range readings {
		if r.Account.Plan == "" {
			continue
		}
		p := r.ProvenAt()
		if plan == "" || p.After(proven) || (p.Equal(proven) && r.FetchedAt.After(saved)) {
			plan, proven, saved = r.Account.Plan, p, r.FetchedAt
		}
	}
	return plan
}

// credentialRow is one engine-store row for an account and its figures.
func (d *Driver) credentialRow(account statusline.Account, limits *fleet.PlanLimits) fleet.RuntimeCredential {
	return fleet.RuntimeCredential{
		Provider:   statusLineProvider,
		Kind:       fleet.CredentialSubscription,
		Source:     fleet.SourceEngineStore,
		State:      fleet.CredentialUsable,
		Account:    credentialAccount(account),
		PlanLimits: limits,
	}
}

// readCredentialAccount is the account the engine's own store says this machine is
// signed in to, or the zero account when there is no store or it could not be
// read. It reads only the email and the plan, never a token.
func (d *Driver) readCredentialAccount() statusline.Account {
	if d.credentialPath == "" {
		return statusline.Account{}
	}
	return statusline.ReadAccount(d.credentialPath)
}

// mergedPlanLimits is the figures of one account across the readings that reported
// it. It is never nil: a group with no live window says so, as every row does.
func mergedPlanLimits(readings []statusline.AccountReading, now time.Time) *fleet.PlanLimits {
	windows, at, ok := statusline.Merge(readings, now)
	if !ok {
		return &fleet.PlanLimits{Reason: statusLineReasonNone}
	}
	out := &fleet.PlanLimits{Available: true}
	for _, w := range windows {
		out.Windows = append(out.Windows, fleet.PlanWindow{Window: w.Window, UsedPercent: w.UsedPercent, ResetsAt: w.ResetsAt.UTC()})
	}
	at = at.UTC().Truncate(time.Second)
	out.FetchedAt = &at
	return out
}

// credentialAccount is the account as a credential row carries it, or nil when
// nothing names one. The plan is null on the wire when the engine named none.
func credentialAccount(a statusline.Account) *fleet.RuntimeCredentialAccount {
	if a.Email == "" && a.Plan == "" {
		return nil
	}
	out := &fleet.RuntimeCredentialAccount{Email: a.Email}
	if a.Plan != "" {
		plan := a.Plan
		out.Plan = &plan
	}
	return out
}

// accountEmail is a row's account email, for a stable row order.
func accountEmail(r fleet.RuntimeCredential) string {
	if r.Account == nil {
		return ""
	}
	return r.Account.Email
}

var _ interface {
	Credentials() []fleet.RuntimeCredential
} = (*Driver)(nil)
