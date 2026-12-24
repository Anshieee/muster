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
// (Read). Nothing here reads a credential. What is written is each window's name,
// percentage, reset time and read time, the signed-in account's email and plan,
// and the two values that tell a new answer from a redraw (the document's
// session_id and its API time counter). The rest of the document (the
// transcript's path, the working directory, the cost in money) is never kept.
//
// # A redraw is not a reading
//
// The document carries the figures of the session's last API answer, and the
// status line is redrawn without one: a mode key, a timer, a `/clear`. So a
// redraw's figures are saved only when it proves a new answer (muster #772):
// cost.total_api_duration_ms grew since the last redraw of the same session_id
// under the same signed-in account. The counter grows with an answer only, stays
// put on an idle redraw and is 0 again after a `/clear`, which also starts a new
// session_id, while the old figures stay in the document. Each saved window keeps
// the time it was proven, and that time, not the time of the last redraw, orders
// two readings.
//
// Two cases need more than the counter (muster #777). A refused request changes
// the figures and leaves the counter where it was, so at an unchanged counter the
// windows that moved up since the last redraw are saved too, except between a
// login switch and the first answer after it. And two relays of
// one session can overlap, so inside a conversation the counter never moves back
// except to 0: a lower one is a relay that finished late.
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
	"slices"
	"sort"
	"strings"
	"time"
)

// FileName is the one file in a session's directory that holds its figures.
const FileName = "figures.json"

// Window is one usage window as the relay recorded it. Window is the wire name
// (see WindowName), UsedPercent is 0 to 100 and may exceed 100, ResetsAt is when
// the window starts again. ReadAt is when a redraw proving a new reading last
// carried this window; it is zero on a window ParseRedraw returns, on one in
// Baseline.Seen and on one saved by a build that did not record it (muster #772).
type Window struct {
	Window      string    `json:"window"`
	UsedPercent float64   `json:"usedPercent"`
	ResetsAt    time.Time `json:"resetsAt"`
	ReadAt      time.Time `json:"readAt,omitzero"`
}

// Account is the engine account a relay run was signed in to (muster #632): the
// email the engine's own account metadata names, and the plan it reports ("pro",
// "max", "ultra", "max_5x", "max_20x", …). Plan is empty when the engine names
// none; both are empty when no account metadata was read at all. It carries no
// token and no secret, and the email is never logged.
type Account struct {
	Email string `json:"email,omitempty"`
	Plan  string `json:"plan,omitempty"`
}

// AccountReading is one account's figures as a session's relay last saw them: the
// account it recorded under and the windows it held then. A machine that switches
// between two logins keeps one of these per account, so a switch leaves the old
// account's windows with the old account rather than merging them into the new
// one (muster #632). Account is the zero Account for a relay that could read no
// account metadata; the reader attributes such a reading to whoever is signed in.
type AccountReading struct {
	Account Account  `json:"account"`
	Windows []Window `json:"windows"`
	// FetchedAt is when this account's reading was last saved. A build before
	// muster #772 stamped it on every redraw, so it is not a read time: each
	// window's ReadAt is.
	FetchedAt time.Time `json:"fetchedAt"`
}

// ProvenAt is the newest read time among the reading's windows, zero when a build
// that recorded none saved them all.
func (r AccountReading) ProvenAt() time.Time {
	var at time.Time
	for _, w := range r.Windows {
		if w.ReadAt.After(at) {
			at = w.ReadAt
		}
	}
	return at
}

// Baseline is what the relay has seen up to now: the conversation the last redraw
// was for, that conversation's API time counter and the email of the account then
// signed in (empty when none was read). The next redraw is compared with it to
// tell a new answer from a redraw of an old one (muster #772).
type Baseline struct {
	SessionID     string  `json:"sessionId"`
	APIDurationMS float64 `json:"apiDurationMs"`
	Account       string  `json:"account,omitempty"`
	// Seen is the figures the redraws carried, saved or not. It is nil only in a
	// file written before muster #777, and empty when no redraw carried any.
	Seen []Window `json:"seen"`
	// Switched says the signed-in account changed and no answer has been proven
	// since, so a figure that moves may still be the old login's.
	Switched bool `json:"switched,omitempty"`
	// Left is where the last conversation or counter left behind stood: what a
	// `/clear` moved away from. A redraw that says exactly that is a relay from
	// before the move.
	Left Position `json:"left,omitzero"`
}

// Position is one conversation at one value of its API time counter.
type Position struct {
	SessionID     string  `json:"sessionId"`
	APIDurationMS float64 `json:"apiDurationMs"`
}

// advance compares a redraw under account with the baseline b, nil before the
// first one. next is the baseline to keep and proven the windows the redraw
// carries that are a new reading. ok is false when there is nothing to write: the
// redraw repeats what b holds, or its relay finished late.
func (b *Baseline) advance(redraw Redraw, account string, now time.Time) (next Baseline, proven []Window, ok bool) {
	id, counter := redraw.SessionID, *redraw.APIDurationMS
	next = Baseline{SessionID: id, APIDurationMS: counter, Account: account}
	if b == nil {
		next.Seen = overlay(nil, redraw.Windows)
		return next, nil, true
	}
	same := b.SessionID == id
	// A counter goes back inside a conversation only to 0.
	late := same && counter > 0 && counter < b.APIDurationMS
	if late || b.Left == (Position{SessionID: id, APIDurationMS: counter}) {
		return Baseline{}, nil, false
	}
	next.Left = b.Left
	if (!same || counter < b.APIDurationMS) && b.APIDurationMS > 0 {
		next.Left = Position{SessionID: b.SessionID, APIDurationMS: b.APIDurationMS}
	}
	next.Seen = overlay(b.Seen, redraw.Windows)
	next.Switched = b.Switched || b.Account != account
	switch {
	case !same || b.Account != account:
		// Another conversation or login: the figures may be the one before's.
	case counter > b.APIDurationMS:
		proven, next.Switched = redraw.Windows, false
	case counter == b.APIDurationMS && b.Seen != nil && !b.Switched:
		// An idle redraw carries what the last one did. A refused request does not.
		proven = movedUp(b.Seen, redraw.Windows, now)
		next.Seen = overlay(b.Seen, proven)
	}
	return next, proven, len(proven) > 0 || !next.equal(*b)
}

func (b Baseline) equal(o Baseline) bool {
	return b.SessionID == o.SessionID && b.APIDurationMS == o.APIDurationMS && b.Account == o.Account &&
		b.Switched == o.Switched && b.Left == o.Left && (b.Seen == nil) == (o.Seen == nil) &&
		slices.EqualFunc(b.Seen, o.Seen, func(x, y Window) bool {
			return x.Window == y.Window && x.UsedPercent == y.UsedPercent && x.ResetsAt.Equal(y.ResetsAt)
		})
}

// movedUp is the windows of carried that say more than seen did: one seen did not
// have, a higher percentage or a later reset time. A window whose reset time has
// passed says nothing.
func movedUp(seen, carried []Window, now time.Time) []Window {
	var out []Window
	for _, w := range carried {
		i := slices.IndexFunc(seen, func(s Window) bool { return s.Window == w.Window })
		if w.ResetsAt.After(now) && (i < 0 || w.UsedPercent > seen[i].UsedPercent || w.ResetsAt.After(seen[i].ResetsAt)) {
			out = append(out, w)
		}
	}
	return out
}

// overlay is seen with carried laid over it, window by window. It is never nil.
func overlay(seen, carried []Window) []Window {
	out := append([]Window{}, seen...)
	for _, w := range carried {
		if i := slices.IndexFunc(out, func(s Window) bool { return s.Window == w.Window }); i >= 0 {
			out[i] = w
		} else {
			out = append(out, w)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Window < out[j].Window })
	return out
}

// Figures is what one session's relay last saw. Credential names the credential
// the session runs on (the driver's own opaque name for it), because a plan's
// figures belong to the account and sessions on two accounts report two sets.
// Accounts holds one reading per account the session has recorded under, so a
// login switch mid-session keeps both accounts' figures rather than erasing the
// account that is gone (muster #632).
// Baseline is absent until a redraw carried a conversation and a counter. A file
// may hold a baseline and no account reading: the session has redrawn but no
// answer is proven yet.
type Figures struct {
	Credential string           `json:"credential"`
	Baseline   *Baseline        `json:"baseline,omitempty"`
	Accounts   []AccountReading `json:"accounts"`
}

// UnmarshalJSON reads both the current shape (accounts, one reading per account)
// and the shape a build before the per-account change wrote (a single account, its
// windows and fetchedAt at the top level), so a figures file left by either reads
// (muster #632).
func (f *Figures) UnmarshalJSON(data []byte) error {
	var doc struct {
		Credential string           `json:"credential"`
		Baseline   *Baseline        `json:"baseline"`
		Accounts   []AccountReading `json:"accounts"`
		Account    *Account         `json:"account,omitempty"`
		Windows    []Window         `json:"windows"`
		FetchedAt  time.Time        `json:"fetchedAt"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return err
	}
	f.Credential = doc.Credential
	f.Baseline = doc.Baseline
	if len(doc.Accounts) > 0 {
		f.Accounts = doc.Accounts
		return nil
	}
	// The legacy single-account shape: an account, its windows and its fetchedAt
	// sat at the top level.
	if doc.Account != nil || len(doc.Windows) > 0 {
		a := Account{}
		if doc.Account != nil {
			a = *doc.Account
		}
		f.Accounts = []AccountReading{{Account: a, Windows: doc.Windows, FetchedAt: doc.FetchedAt}}
	}
	return nil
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

// Redraw is what one status line document says that the figures depend on: the
// conversation it is for, that conversation's API time counter (nil when the
// document has none) and the plan windows it carries.
type Redraw struct {
	SessionID     string
	APIDurationMS *float64
	Windows       []Window
}

// ParseRedraw reads a Redraw out of the CLI's document. A field the document
// lacks, or that is not of the expected kind, is absent from the result; it never
// fails on a document it does not understand.
func ParseRedraw(doc []byte) Redraw {
	r := Redraw{Windows: ParseFigures(doc)}
	// Each field on its own, so one of an unexpected kind does not hide the other.
	var id struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(doc, &id) == nil {
		r.SessionID = id.SessionID
	}
	var cost struct {
		Cost struct {
			TotalAPIDurationMS *float64 `json:"total_api_duration_ms"`
		} `json:"cost"`
	}
	if json.Unmarshal(doc, &cost) == nil {
		r.APIDurationMS = cost.Cost.TotalAPIDurationMS
	}
	return r
}

// input is the part of the CLI's document this package reads for its windows and
// its working directory.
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
// one: oauthAccount.subscriptionType, then oauthAccount.organizationType with the
// engine's "claude_" prefix removed, then a top-level subscriptionType, except
// that an oauthAccount.planDisplayName of "Ultra" (any case) names the plan
// outright. A real engine store carries "claude_max" under
// oauthAccount.organizationType and no subscriptionType, so it reads as "max";
// when that base word is "max" the engine's rate-limit tier names the tier
// ("max_5x", "max_20x"), see maxTier. A build that names none reads as unknown.
func ReadAccount(path string) Account {
	data, err := os.ReadFile(path)
	if err != nil {
		return Account{}
	}
	a, _ := ParseAccount(data)
	return a
}

// ParseAccount is ReadAccount for a caller that has read the file itself and
// has to tell a file that names no account from one that is not JSON.
func ParseAccount(data []byte) (Account, error) {
	var doc struct {
		OAuthAccount *struct {
			EmailAddress              string `json:"emailAddress"`
			SubscriptionType          string `json:"subscriptionType"`
			OrganizationType          string `json:"organizationType"`
			PlanDisplayName           string `json:"planDisplayName"`
			UserRateLimitTier         string `json:"userRateLimitTier"`
			OrganizationRateLimitTier string `json:"organizationRateLimitTier"`
		} `json:"oauthAccount"`
		SubscriptionType string `json:"subscriptionType"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return Account{}, err
	}
	var a Account
	var display, userTier, orgTier string
	if doc.OAuthAccount != nil {
		a.Email = strings.TrimSpace(doc.OAuthAccount.EmailAddress)
		display = doc.OAuthAccount.PlanDisplayName
		userTier = doc.OAuthAccount.UserRateLimitTier
		orgTier = doc.OAuthAccount.OrganizationRateLimitTier
	}
	// An account is named by its email: with none there is no account to report,
	// and a bare top-level plan is not attributed to anyone.
	if a.Email == "" {
		return Account{}, nil
	}
	var base string
	if doc.OAuthAccount != nil {
		base = planName(display, doc.OAuthAccount.SubscriptionType, doc.OAuthAccount.OrganizationType)
	}
	if base == "" {
		base = planName("", doc.SubscriptionType, "")
	}
	a.Plan = maxTier(base, userTier, orgTier)
	return a, nil
}

// planName is the base plan word the engine's metadata names, as the engine
// spells it: an oauthAccount.planDisplayName of "Ultra" (trimmed, any case) is
// "ultra"; otherwise a subscription type when it carries one, else an
// organization type with the engine's own "claude_" prefix stripped ("claude_max"
// -> "max"). Empty when none names one. maxTier refines a "max" it returns.
func planName(display, subscription, organization string) string {
	if strings.EqualFold(strings.TrimSpace(display), "ultra") {
		return "ultra"
	}
	if s := strings.TrimSpace(subscription); s != "" {
		return s
	}
	if o := strings.TrimSpace(organization); o != "" {
		return strings.TrimPrefix(o, "claude_")
	}
	return ""
}

// maxTier refines a base plan word of "max" with the engine's rate-limit tier: a
// tier ending in "max_5x" or "max_20x" names the tier ("max_5x", "max_20x"). The
// user's tier is read first when it is a non-empty string, then the
// organization's; any other tier leaves a bare "max", which means the tier is not
// known. A base word that is not "max" is returned untouched, so a tier never
// turns a team, enterprise or pro plan into a Max one.
func maxTier(base, userTier, organizationTier string) string {
	if base != "max" {
		return base
	}
	tier := strings.TrimSpace(userTier)
	if tier == "" {
		tier = strings.TrimSpace(organizationTier)
	}
	switch {
	case strings.HasSuffix(tier, "max_5x"):
		return "max_5x"
	case strings.HasSuffix(tier, "max_20x"):
		return "max_20x"
	}
	return base
}

// Write records one redraw in dir as FileName, atomically and owner-only. A
// redraw that names a conversation and carries a counter moves the baseline; its
// windows are saved only when it proves a new reading since the last one
// (Baseline.advance; muster #772, #777). One that names no conversation or carries
// no counter proves nothing and changes nothing, as does an exact repeat of the
// last redraw and one whose relay finished late.
//
// Saved windows are kept one reading per account (muster #632). Within one account
// they merge with what is there: a window the document no longer carries keeps its
// last value and read time (the CLI sends a window only once it has seen it, and a
// document that lacks one says nothing about it). A window whose reset time has
// passed is dropped, as the reader does, and an account left with no live window
// is dropped with it. account is the account signed in at this redraw.
func Write(dir, credential string, account Account, redraw Redraw, now time.Time) error {
	if redraw.SessionID == "" || redraw.APIDurationMS == nil {
		return nil
	}
	var prev Figures
	if f, err := ReadFile(filepath.Join(dir, FileName)); err == nil {
		prev = f
	}
	next, proven, ok := prev.Baseline.advance(redraw, account.Email, now)
	if !ok {
		return nil
	}

	// Drop windows past their reset, and any account they leave empty.
	readings := prev.Accounts[:0]
	for _, r := range prev.Accounts {
		r.Windows = liveWindows(r.Windows, now)
		if len(r.Windows) > 0 {
			readings = append(readings, r)
		}
	}
	if len(proven) > 0 {
		readings = record(readings, account, proven, now.UTC())
	}
	sort.Slice(readings, func(i, j int) bool { return readings[i].Account.Email < readings[j].Account.Email })

	f := Figures{Credential: credential, Baseline: &next, Accounts: readings}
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

// record merges windows proven at now into account's reading, adding the reading
// when the account has none.
func record(readings []AccountReading, account Account, windows []Window, now time.Time) []AccountReading {
	idx := -1
	for i, r := range readings {
		if sameAccount(r.Account, account) {
			idx = i
			break
		}
	}
	if idx < 0 {
		readings = append(readings, AccountReading{})
		idx = len(readings) - 1
	}
	merged := map[string]Window{}
	for _, w := range readings[idx].Windows {
		merged[w.Window] = w
	}
	for _, w := range windows {
		w.ReadAt = now
		merged[w.Window] = w
	}
	r := AccountReading{Account: account, FetchedAt: now.Truncate(time.Second)}
	for _, w := range merged {
		r.Windows = append(r.Windows, w)
	}
	sort.Slice(r.Windows, func(i, j int) bool { return r.Windows[i].Window < r.Windows[j].Window })
	readings[idx] = r
	return readings
}

// liveWindows is the windows whose reset time has not passed.
func liveWindows(windows []Window, now time.Time) []Window {
	out := windows[:0]
	for _, w := range windows {
		if w.ResetsAt.After(now) {
			out = append(out, w)
		}
	}
	return out
}

// sameAccount reports whether two readings are of the same account: they are when
// they name the same email. Two unnamed accounts are the same account, so a build
// whose metadata could not be read still keeps one reading.
func sameAccount(a, b Account) bool {
	return a.Email == b.Email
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

// Merge is the figures of one account across the sessions that reported it: each
// window comes from the reading that proved it last, never the one redrawn last
// (muster #772). A window saved with no read time, by a build that recorded none,
// ranks below any proven one, and among themselves those are ordered by their
// reading's FetchedAt. A window whose reset time has passed is left out (its usage
// is unknown until the CLI reports it again). fetchedAt is the newest read time
// among the windows used, or the newest FetchedAt when none of them has one. ok is
// false when nothing is left.
func Merge(readings []AccountReading, now time.Time) (windows []Window, fetchedAt time.Time, ok bool) {
	type candidate struct {
		window Window
		saved  time.Time
	}
	newerThan := func(a, b candidate) bool {
		if !a.window.ReadAt.Equal(b.window.ReadAt) {
			return a.window.ReadAt.After(b.window.ReadAt)
		}
		return a.saved.After(b.saved)
	}
	best := map[string]candidate{}
	for _, r := range readings {
		for _, w := range r.Windows {
			if !w.ResetsAt.After(now) {
				continue
			}
			c := candidate{window: w, saved: r.FetchedAt}
			if held, has := best[w.Window]; !has || newerThan(c, held) {
				best[w.Window] = c
			}
		}
	}
	var saved time.Time
	for _, c := range best {
		windows = append(windows, c.window)
		if c.window.ReadAt.After(fetchedAt) {
			fetchedAt = c.window.ReadAt
		}
		if c.saved.After(saved) {
			saved = c.saved
		}
	}
	if fetchedAt.IsZero() {
		fetchedAt = saved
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
		_ = Write(o.Dir, o.Credential, account, ParseRedraw(doc), now())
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
