// Package accountfolder prepares one configuration folder per account for the
// agent runtime, and keeps the answers a person gives once in step between them
// (muster #790).
//
// # The shape, as measured
//
// The runtime keeps its sign-in, its state file and its per-process session
// records inside one configuration folder, and pointing it at a second folder
// is a second account (muster #719). Everything that is not the sign-in or the
// state file is the same person's and is shared with the default folder as
// links:
//
//	<root>/<name>/projects        -> the record root the service reads
//	<root>/<name>/sessions        -> the per-process record root the service reads
//	<root>/<name>/settings.json   -> the default folder's, and so on
//	<root>/<name>/.claude.json    a copy, without the first account's identity
//	<root>/<name>/.credentials.json  the account's own; never linked, never copied
//
// The per-process records are shared because the service, and any delivery
// module it runs, read them from the default folder: a session whose record is
// elsewhere is never found and nothing is delivered to it.
//
// # The state file
//
// The runtime remembers one-time answers (a trusted folder, an approved
// external import, a question it asked once) in its state file, which is per
// folder. Sync copies the answers between the default state file and every
// account's. It only ever adds: an answer is never removed, a "no" the person
// gave is never turned into "yes", and a write is abandoned when the file has
// changed since it was read, because running sessions rewrite it whole.
package accountfolder

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/futurelastic/muster/internal/trustseed"
)

// stateFileName is the runtime's state file inside a configuration folder, and
// credentialsName the file it keeps a sign-in in where it keeps one in a file.
const (
	stateFileName   = ".claude.json"
	credentialsName = ".credentials.json"
)

// Entries of a configuration folder that are shared with the default folder.
// sharedRequired hold history and the per-process records: a folder that holds
// its own, non-empty copy would split them silently, so it is refused. The
// others are the person's own configuration; a real entry in their place is
// left as it is.
var (
	sharedRequired = []string{"projects", "sessions"}
	sharedConfig   = []string{
		"settings.json", "settings.local.json", "CLAUDE.md",
		"agents", "commands", "skills", "rules", "plugins", "hooks",
	}
	sharedDirs = []string{"agents", "commands", "skills", "rules", "plugins", "hooks"}
)

// private are names of a configuration folder that an instruction file's import
// can never make shared: the sign-in, the state file and what belongs to one
// account or one run.
var private = map[string]bool{
	"cache": true, "backups": true, "state": true, "statsig": true, "telemetry": true,
	"history.jsonl": true, "file-history": true, "session-env": true, "shell-snapshots": true,
	"todos": true, "daemon": true, "downloads": true, "paste-cache": true, "plans": true,
	"ide": true, "logs": true,
}

// Options says where the folders are and what they share.
type Options struct {
	// Root is the directory holding one folder per account.
	Root string
	// ConfigDir is the default configuration folder the entries link to.
	ConfigDir string
	// StateFile is the default folder's state file.
	StateFile string
	// ProjectsDir is the transcript directory the service reads.
	ProjectsDir string
	// SessionsDir is the per-process record directory the service reads; empty
	// means it reads none, and no link is made.
	SessionsDir string
}

// Folders prepares account folders and keeps their answers in step. A nil one is
// valid and does nothing, so a driver that was not configured never branches.
type Folders struct {
	o Options

	// mu serialises this value's own preparations and syncs.
	mu sync.Mutex
	// synced is the state files' size and time as the last completed Sync left
	// them, so an unchanged set costs one stat each.
	synced string

	counters   sync.Mutex
	counterMap map[string]int64

	// afterRead is a test hook: called once a Sync has read every file, so a test
	// can change one in the window the lost-race check exists for.
	afterRead func()
}

// Counter names.
const (
	CounterPrepared = "account_folder.prepared"
	CounterUnshared = "account_folder.unshared"
	CounterSynced   = "account_folder.answers_synced"
	CounterLostRace = "account_folder.lost_race"
)

// New returns nil when there is nowhere to keep folders or nothing to share.
func New(o Options) *Folders {
	if o.Root == "" || o.ConfigDir == "" || o.ProjectsDir == "" {
		return nil
	}
	o.Root = filepath.Clean(o.Root)
	o.ConfigDir = filepath.Clean(o.ConfigDir)
	return &Folders{o: o, counterMap: map[string]int64{}}
}

// Root is the directory holding the account folders, or "".
func (f *Folders) Root() string {
	if f == nil {
		return ""
	}
	return f.o.Root
}

// Counters returns a snapshot of the counts.
func (f *Folders) Counters() map[string]int64 {
	if f == nil {
		return nil
	}
	f.counters.Lock()
	defer f.counters.Unlock()
	out := make(map[string]int64, len(f.counterMap))
	for k, v := range f.counterMap {
		out[k] = v
	}
	return out
}

func (f *Folders) add(name string, n int) {
	if n <= 0 {
		return
	}
	f.counters.Lock()
	defer f.counters.Unlock()
	f.counterMap[name] += int64(n)
}

// Folder says whether dir names an account folder. ok is false, with no error,
// for a directory outside the root: that one is the caller's own and is left
// alone. A directory inside the root that is not one folder with a usable name
// is an error, since preparing it, or not preparing it, would both be guesses.
func (f *Folders) Folder(dir string) (path string, ok bool, err error) {
	if f == nil || dir == "" || !filepath.IsAbs(dir) {
		return "", false, nil
	}
	dir = filepath.Clean(dir)
	parent := filepath.Dir(dir)
	root := resolve(f.o.Root)
	switch {
	case parent == f.o.Root || resolve(parent) == root:
	case dir == f.o.Root || within(dir, f.o.Root) || within(resolve(dir), root):
		return "", false, fmt.Errorf("%q is inside the account folders but is not one of them; an account folder is a direct child of %q", dir, f.o.Root)
	default:
		return "", false, nil
	}
	name := filepath.Base(dir)
	if !validName(name) {
		return "", false, fmt.Errorf("%q is not a usable account folder name (letters, digits, dot, dash and underscore, starting with a letter or digit, at most 64)", name)
	}
	return filepath.Join(f.o.Root, name), true, nil
}

func validName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '-' || r == '_'):
		default:
			return false
		}
	}
	return true
}

// Forbidden says why a session on own (an account folder, or "" for the default
// one) may not be granted path: a grant that takes in the account folders, or
// one inside another account's, would give it a sign-in that is not its own.
func (f *Folders) Forbidden(path, own string) string {
	if f == nil {
		return ""
	}
	p, root := resolve(path), resolve(f.o.Root)
	if p == root || within(root, p) {
		return "it takes in the account folders"
	}
	if !within(p, root) {
		return ""
	}
	if own != "" {
		if o := resolve(own); p == o || within(p, o) {
			return ""
		}
	}
	return "it is inside another account's folder"
}

// Links are the paths of the links in the folder at path, for a sandbox that
// has to let the program follow them.
func (f *Folders) Links(path string) []string {
	if f == nil {
		return nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink != 0 {
			out = append(out, filepath.Join(path, e.Name()))
		}
	}
	return out
}

// Report is what one Prepare found.
type Report struct {
	// Unshared are configuration entries the folder holds its own real copy of.
	Unshared []string
	// StateCopied is true when this call made the folder's state file.
	StateCopied bool
}

// Prepare makes the folder at path ready for a session: the folder, its links
// and its state file. It is safe to repeat, and it never writes a sign-in, never
// removes a file that holds anything and never overwrites a state file.
func (f *Folders) Prepare(path string) (Report, error) {
	var rep Report
	if f == nil {
		return rep, errors.New("account folders are not configured")
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := os.MkdirAll(f.o.Root, 0o700); err != nil {
		return rep, fmt.Errorf("making the account folders: %w", err)
	}
	switch info, err := os.Lstat(path); {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return rep, fmt.Errorf("making the account folder: %w", err)
		}
	case err != nil:
		return rep, fmt.Errorf("account folder: %w", err)
	case !info.IsDir():
		return rep, fmt.Errorf("%q is a link or a file, not an account folder", path)
	}
	// A linked sign-in would let a sign-in for this account overwrite the one it
	// points at.
	if info, err := os.Lstat(filepath.Join(path, credentialsName)); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return rep, fmt.Errorf("the sign-in in %q is a link; an account folder holds its own sign-in, so remove the link", path)
	}

	for _, name := range sharedRequired {
		target := f.o.ProjectsDir
		if name == "sessions" {
			target = f.o.SessionsDir
		}
		if target == "" {
			continue
		}
		if err := os.MkdirAll(target, 0o700); err != nil {
			return rep, fmt.Errorf("making the shared %s directory: %w", name, err)
		}
		shared, err := link(filepath.Join(path, name), target)
		if err != nil {
			return rep, fmt.Errorf("linking %s: %w", name, err)
		}
		if !shared {
			return rep, fmt.Errorf("%q holds its own %s, so sessions on it would not be found; move its contents into the default folder's and remove it", path, name)
		}
	}
	// The shared directories are made in the default folder when it has none, so
	// what is added under either account afterwards lands in one place.
	for _, name := range sharedDirs {
		if err := os.MkdirAll(filepath.Join(f.o.ConfigDir, name), 0o700); err != nil {
			return rep, fmt.Errorf("making the shared %s directory: %w", name, err)
		}
	}
	for _, name := range append(append([]string(nil), sharedConfig...), f.imports()...) {
		target := filepath.Join(f.o.ConfigDir, name)
		if _, err := os.Lstat(target); err != nil {
			continue // a file there is nothing to share yet; a later Prepare links it
		}
		shared, err := link(filepath.Join(path, name), target)
		if err != nil {
			return rep, fmt.Errorf("linking %s: %w", name, err)
		}
		if !shared {
			rep.Unshared = append(rep.Unshared, name)
		}
	}

	copied, err := f.copyState(filepath.Join(path, stateFileName))
	if err != nil {
		return rep, fmt.Errorf("preparing the state file: %w", err)
	}
	rep.StateCopied = copied
	f.add(CounterPrepared, 1)
	f.add(CounterUnshared, len(rep.Unshared))
	return rep, nil
}

// link makes at a link to target. shared is false when a real entry that holds
// something is already there, which is left as it is. An empty directory, or a
// link that points somewhere else, is replaced.
func link(at, target string) (shared bool, err error) {
	info, err := os.Lstat(at)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, err
	case info.Mode()&fs.ModeSymlink != 0:
		if have, err := os.Readlink(at); err == nil && have == target {
			return true, nil
		}
		if err := os.Remove(at); err != nil {
			return false, err
		}
	case info.IsDir():
		// Remove fails on a directory that holds anything.
		if err := os.Remove(at); err != nil {
			return false, nil
		}
	default:
		return false, nil
	}
	if err := os.Symlink(target, at); err != nil {
		if errors.Is(err, fs.ErrExist) {
			if have, rerr := os.Readlink(at); rerr == nil && have == target {
				return true, nil
			}
		}
		return false, err
	}
	return true, nil
}

// imports are the top-level entries of the default folder that its instruction
// file imports by a relative path, directly or through another imported file.
func (f *Folders) imports() []string {
	found := map[string]bool{}
	seen := map[string]bool{}
	var walk func(file string, depth int)
	walk = func(file string, depth int) {
		if depth > 5 || seen[file] {
			return
		}
		seen[file] = true
		info, err := os.Stat(file)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return
		}
		b, err := os.ReadFile(file)
		if err != nil {
			return
		}
		for _, ref := range importRefs(string(b)) {
			if filepath.IsAbs(ref) || strings.HasPrefix(ref, "~") {
				continue // names the same file from any folder
			}
			target := filepath.Join(filepath.Dir(file), ref)
			rel, err := filepath.Rel(f.o.ConfigDir, target)
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			top, _, _ := strings.Cut(rel, string(filepath.Separator))
			if strings.HasPrefix(top, ".") || private[top] || isShared(top) {
				continue
			}
			if _, err := os.Stat(target); err != nil {
				continue
			}
			found[top] = true
			walk(target, depth+1)
		}
	}
	walk(filepath.Join(f.o.ConfigDir, "CLAUDE.md"), 0)
	out := make([]string, 0, len(found))
	for name := range found {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func isShared(name string) bool {
	for _, list := range [][]string{sharedRequired, sharedConfig} {
		for _, s := range list {
			if s == name {
				return true
			}
		}
	}
	return false
}

// importRefs are the "@path" references of an instruction file, outside code.
func importRefs(text string) []string {
	var out []string
	fenced := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		// Every other piece between backticks is a code span.
		for i, part := range strings.Split(line, "`") {
			if i%2 == 1 {
				continue
			}
			for _, word := range strings.Fields(part) {
				if ref, ok := strings.CutPrefix(word, "@"); ok {
					if ref = strings.TrimRight(ref, ".,;:)]"); ref != "" {
						out = append(out, ref)
					}
				}
			}
		}
	}
	return out
}

// accountScoped says whether a top-level key of the state file belongs to the
// account that signed in: its identity, or something cached about it.
func accountScoped(key string) bool {
	switch key {
	case "oauthAccount", "userID", "knownAccounts", "approvedAccountMoves", "primaryApiKey",
		"claudeCodeFirstTokenDate", "claudeAiMcpEverConnected", "hasAvailableSubscription",
		"hasOpusPlanDefault", "recommendedSubscription", "subscriptionNoticeCount", "hasVisitedPasses":
		return true
	}
	return strings.HasPrefix(key, "cached") || strings.HasPrefix(key, "passes") || strings.Contains(key, "Cache")
}

// identifiers are the values that name the account a state file is signed in
// as, for the check that none of them is copied.
func identifiers(top map[string]json.RawMessage) [][]byte {
	var out [][]byte
	add := func(raw json.RawMessage) {
		var s string
		if json.Unmarshal(raw, &s) == nil && len(s) >= 8 {
			out = append(out, []byte(s))
		}
	}
	add(top["userID"])
	var account map[string]json.RawMessage
	if json.Unmarshal(top["oauthAccount"], &account) == nil {
		add(account["accountUuid"])
		add(account["organizationUuid"])
		add(account["emailAddress"])
	}
	return out
}

func carries(raw []byte, ids [][]byte) bool {
	for _, id := range ids {
		if bytes.Contains(raw, id) {
			return true
		}
	}
	return false
}

// copyState writes the folder's state file from the default one, without the
// default account's identity, when the folder has none. It never replaces one.
func (f *Folders) copyState(dst string) (bool, error) {
	if _, err := os.Lstat(dst); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	raw, err := os.ReadFile(f.o.StateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	top, err := object(raw)
	if err != nil {
		return false, fmt.Errorf("the default state file is not the expected object shape: %w", err)
	}
	ids := identifiers(top)
	for key, val := range top {
		switch {
		case accountScoped(key):
			delete(top, key)
		case key == "projects" || key == "mcpServers":
			// The person's own configuration; projects are filtered below.
		case carries(val, ids) || carries([]byte(key), ids):
			delete(top, key)
		}
	}
	if raw, ok := top["projects"]; ok {
		projects, err := object(raw)
		if err != nil {
			return false, fmt.Errorf("the default state file's projects are not the expected object shape: %w", err)
		}
		for dir, entry := range projects {
			fields, err := object(entry)
			if err != nil {
				continue
			}
			for key, val := range fields {
				if key != "mcpServers" && carries(val, ids) {
					delete(fields, key)
				}
			}
			if projects[dir], err = json.Marshal(fields); err != nil {
				return false, err
			}
		}
		if top["projects"], err = json.Marshal(projects); err != nil {
			return false, err
		}
	}
	out, err := json.Marshal(top)
	if err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".state-*.tmp")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(out)
	if err := errors.Join(werr, tmp.Sync(), tmp.Close()); err != nil {
		return false, err
	}
	// A link, not a rename: it fails when the file appeared meanwhile.
	if err := os.Link(tmp.Name(), dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// object decodes a JSON object; a null or anything else is refused or empty.
func object(raw []byte) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

// List are the account folders that exist.
func (f *Folders) List() []string {
	if f == nil {
		return nil
	}
	entries, err := os.ReadDir(f.o.Root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && validName(e.Name()) {
			out = append(out, filepath.Join(f.o.Root, e.Name()))
		}
	}
	return out
}

// SyncResult is what one Sync did.
type SyncResult struct {
	// Files is how many state files were written.
	Files int
	// LostRace is how many writes were abandoned because the file changed.
	LostRace int
	// Unreadable is how many state files could not be read as one.
	Unreadable int
}

type stateDoc struct {
	path     string
	info     os.FileInfo
	top      map[string]json.RawMessage
	projects map[string]json.RawMessage
}

// Sync copies the one-time answers between the default state file and every
// account's. With no account folder it reads nothing.
func (f *Folders) Sync() (SyncResult, error) {
	var res SyncResult
	if f == nil {
		return res, nil
	}
	folders := f.List()
	if len(folders) == 0 {
		return res, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	paths := []string{f.o.StateFile}
	for _, dir := range folders {
		paths = append(paths, filepath.Join(dir, stateFileName))
	}
	signature := stamp(paths)
	if signature == f.synced {
		return res, nil
	}

	var docs []*stateDoc
	var readErr error
	for _, p := range paths {
		d, err := readState(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			res.Unreadable++
			readErr = errors.Join(readErr, err)
			continue
		}
		docs = append(docs, d)
	}
	if f.afterRead != nil {
		f.afterRead()
	}
	if len(docs) < 2 {
		return res, readErr
	}

	answers := collect(docs)
	for _, d := range docs {
		out, changed, err := answers.apply(d, d.path == f.o.StateFile)
		if err != nil {
			readErr = errors.Join(readErr, fmt.Errorf("%s: %w", d.path, err))
			continue
		}
		if !changed {
			continue
		}
		now, err := os.Stat(d.path)
		if err != nil || !now.ModTime().Equal(d.info.ModTime()) || now.Size() != d.info.Size() {
			res.LostRace++
			continue
		}
		if err := trustseed.WriteFileAtomic(d.path, out, d.info.Mode()); err != nil {
			readErr = errors.Join(readErr, fmt.Errorf("writing %s: %w", d.path, err))
			continue
		}
		res.Files++
	}
	f.add(CounterSynced, res.Files)
	f.add(CounterLostRace, res.LostRace)
	if res.LostRace == 0 && readErr == nil {
		f.synced = stamp(paths)
	} else {
		f.synced = ""
	}
	return res, readErr
}

// stamp is the size and time of every path, for "nothing changed".
func stamp(paths []string) string {
	var b strings.Builder
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			fmt.Fprintf(&b, "%s -\n", p)
			continue
		}
		fmt.Fprintf(&b, "%s %d %d\n", p, info.Size(), info.ModTime().UnixNano())
	}
	return b.String()
}

func readState(path string) (*stateDoc, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d := &stateDoc{path: path, info: info, projects: map[string]json.RawMessage{}}
	if d.top, err = object(raw); err != nil {
		return nil, fmt.Errorf("%s is not the expected object shape: %w", path, err)
	}
	if p, ok := d.top["projects"]; ok {
		if d.projects, err = object(p); err != nil {
			return nil, fmt.Errorf("%s#projects is not the expected object shape: %w", path, err)
		}
	}
	return d, nil
}

// The keys of a project entry that record an answer.
const (
	trustKey           = trustseed.TrustKey
	importsApprovedKey = trustseed.ImportsApprovedKey
	importsShownKey    = trustseed.ImportsShownKey
	onboardedKey       = "hasCompletedProjectOnboarding"
	allServersKey      = "enableAllProjectMcpServers"
	enabledKey         = "enabledMcpjsonServers"
	disabledKey        = "disabledMcpjsonServers"
)

var projectFlags = []string{trustKey, importsShownKey, importsApprovedKey, onboardedKey, allServersKey}

// answerKey says whether a true value under a top-level key records that the
// person was asked something once.
func answerKey(key string) bool {
	if accountScoped(key) {
		return false
	}
	if len(key) > 3 && strings.HasPrefix(key, "has") && key[3] >= 'A' && key[3] <= 'Z' {
		return true
	}
	for _, suffix := range []string{"Accepted", "Acknowledged", "Dismissed", "Seen", "Complete", "Completed"} {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}
	return false
}

// fillKeys are top-level values that are not flags but whose absence brings a
// question back.
var fillKeys = []string{"theme", "lastOnboardingVersion", "remoteControlAtStartup"}

// apiKeysKey records, for each API key met in the environment, whether the
// person said to use it: two lists of key endings.
const (
	apiKeysKey  = "customApiKeyResponses"
	approvedKey = "approved"
	rejectedKey = "rejected"
)

type projectAnswers struct {
	flags             map[string]bool
	enabled, disabled map[string]bool
}

// mergeChoices adds to the two lists of fields, under yes and no, what another
// file holds. A name this file already lists on either side keeps its side, so
// an answer is never turned into the opposite one.
func mergeChoices(fields map[string]json.RawMessage, yes, no string, addYes, addNo map[string]bool) (bool, error) {
	had, not := names(fields[yes]), names(fields[no])
	changed := false
	for _, l := range []struct {
		key         string
		have, other []string
		want        map[string]bool
	}{
		{yes, had, not, addYes},
		{no, not, had, addNo},
	} {
		merged := append([]string(nil), l.have...)
		for _, n := range sortedKeys(l.want) {
			if !contains(merged, n) && !contains(l.other, n) {
				merged = append(merged, n)
			}
		}
		if len(merged) == len(l.have) {
			continue
		}
		b, err := json.Marshal(merged)
		if err != nil {
			return false, err
		}
		fields[l.key], changed = b, true
	}
	return changed, nil
}

type answerSet struct {
	flags    map[string]bool
	fill     map[string]json.RawMessage
	projects map[string]*projectAnswers
	// servers are the user's own tool servers, from the default file only.
	servers map[string]json.RawMessage
	// useKey and notKey are the API keys answered for.
	useKey, notKey map[string]bool
}

func collect(docs []*stateDoc) *answerSet {
	a := &answerSet{flags: map[string]bool{}, fill: map[string]json.RawMessage{}, projects: map[string]*projectAnswers{},
		useKey: map[string]bool{}, notKey: map[string]bool{}}
	for i, d := range docs {
		for key, val := range d.top {
			if answerKey(key) && isTrue(val) {
				a.flags[key] = true
			}
		}
		for _, key := range fillKeys {
			if val, ok := d.top[key]; ok && a.fill[key] == nil {
				a.fill[key] = val
			}
		}
		if keys, err := object(orEmpty(d.top[apiKeysKey])); err == nil {
			for _, n := range names(keys[approvedKey]) {
				a.useKey[n] = true
			}
			for _, n := range names(keys[rejectedKey]) {
				a.notKey[n] = true
			}
		}
		if i == 0 {
			if m, err := object(d.top["mcpServers"]); err == nil {
				a.servers = m
			}
		}
		for dir, raw := range d.projects {
			entry, err := object(raw)
			if err != nil {
				continue
			}
			p := a.projects[dir]
			if p == nil {
				p = &projectAnswers{flags: map[string]bool{}, enabled: map[string]bool{}, disabled: map[string]bool{}}
			}
			found := false
			for _, key := range projectFlags {
				if isTrue(entry[key]) {
					p.flags[key], found = true, true
				}
			}
			for _, n := range names(entry[enabledKey]) {
				p.enabled[n], found = true, true
			}
			for _, n := range names(entry[disabledKey]) {
				p.disabled[n], found = true, true
			}
			if found {
				a.projects[dir] = p
			}
		}
	}
	return a
}

// apply adds to d every answer it lacks and returns the file to write.
func (a *answerSet) apply(d *stateDoc, isDefault bool) ([]byte, bool, error) {
	changed := false
	for key := range a.flags {
		if !isTrue(d.top[key]) {
			d.top[key], changed = json.RawMessage("true"), true
		}
	}
	for key, val := range a.fill {
		if _, ok := d.top[key]; !ok {
			d.top[key], changed = val, true
		}
	}
	if !isDefault && len(a.servers) > 0 {
		have, err := object(orEmpty(d.top["mcpServers"]))
		if err == nil {
			added := false
			for name, def := range a.servers {
				if _, ok := have[name]; !ok {
					have[name], added = def, true
				}
			}
			if added {
				b, err := json.Marshal(have)
				if err != nil {
					return nil, false, err
				}
				d.top["mcpServers"], changed = b, true
			}
		}
	}

	if len(a.useKey)+len(a.notKey) > 0 {
		keys, err := object(orEmpty(d.top[apiKeysKey]))
		if err == nil {
			added, err := mergeChoices(keys, approvedKey, rejectedKey, a.useKey, a.notKey)
			if err != nil {
				return nil, false, err
			}
			if added {
				b, err := json.Marshal(keys)
				if err != nil {
					return nil, false, err
				}
				d.top[apiKeysKey], changed = b, true
			}
		}
	}

	projectsChanged := false
	for dir, p := range a.projects {
		entry, err := object(orEmpty(d.projects[dir]))
		if err != nil {
			continue // a shape not understood is left alone
		}
		// An entry that was shown the imports question and holds no approval is
		// a "no" the person gave here.
		declined := isTrue(entry[importsShownKey]) && !isTrue(entry[importsApprovedKey])
		entryChanged := false
		for key := range p.flags {
			if isTrue(entry[key]) || (key == importsApprovedKey && declined) {
				continue
			}
			entry[key], entryChanged = json.RawMessage("true"), true
		}
		servers, err := mergeChoices(entry, enabledKey, disabledKey, p.enabled, p.disabled)
		if err != nil {
			return nil, false, err
		}
		entryChanged = entryChanged || servers
		if !entryChanged {
			continue
		}
		b, err := json.Marshal(entry)
		if err != nil {
			return nil, false, err
		}
		d.projects[dir], projectsChanged = b, true
	}
	if projectsChanged {
		b, err := json.Marshal(d.projects)
		if err != nil {
			return nil, false, err
		}
		d.top["projects"], changed = b, true
	}
	if !changed {
		return nil, false, nil
	}
	out, err := json.Marshal(d.top)
	return out, true, err
}

func orEmpty(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("{}")
	}
	return raw
}

func isTrue(raw json.RawMessage) bool {
	var b bool
	return len(raw) > 0 && json.Unmarshal(raw, &b) == nil && b
}

func names(raw json.RawMessage) []string {
	var out []string
	_ = json.Unmarshal(raw, &out)
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func resolve(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// within reports whether p is strictly below root.
func within(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
