package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/humanproof"
)

// Trusting an issuer's key list without hand-editing JSON (muster #742).
//
// humanProof.trust names the files of keys whose signed human proofs a machine
// believes (#565). An installer had no supported way to add one: the only route
// was editing the config by hand, with no check that the file holds a key and
// no backup. This is the same kind of local subcommand as `principal grant`: it
// edits the file the operator could already edit, so it gives nobody anything
// they did not have, and there is no HTTP route for it.
//
// It writes humanProof.trust and nothing else. humanRelay, every principal's
// grants and humanProof.people stay as they are.
//
// Which files are listed is read when the service starts (reload.go,
// restartOnly), so the command cannot make a running service pick a change up.
// It says whether a restart is needed instead.

// maxKeyListBytes bounds the file the command reads. A key list is a few
// hundred bytes per key.
const maxKeyListBytes = 1 << 20

func usageHumanProof() string {
	return strings.Join([]string{
		"usage: muster human-proof trust   <absolute path> [--config=PATH]   trust the signed proofs of a key list",
		"       muster human-proof untrust <absolute path> [--config=PATH]   stop trusting it",
		"       muster human-proof list    [--config=PATH]                   the trusted lists and how many keys each holds",
		"",
		"The config is FLEET_CONFIG or --config=PATH. A change is written atomically after a dated backup",
		"beside it. Which files are trusted is read when the service starts, so a change takes a restart.",
	}, "\n")
}

// runHumanProof handles `muster human-proof ...` and reports whether it
// consumed the invocation.
func runHumanProof(args []string, getenv func(string) string, out io.Writer) (handled bool, err error) {
	if len(args) == 0 || args[0] != "human-proof" {
		return false, nil
	}
	cfgPath := getenv("FLEET_CONFIG")
	var positional []string
	for _, a := range args[1:] {
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(out, usageHumanProof())
			return true, nil
		case strings.HasPrefix(a, "--config="):
			cfgPath = strings.TrimPrefix(a, "--config=")
		case strings.HasPrefix(a, "-") && len(a) > 1:
			return true, fmt.Errorf("unknown flag %q\n%s", a, usageHumanProof())
		default:
			positional = append(positional, a)
		}
	}
	verb := ""
	if len(positional) > 0 {
		verb = positional[0]
	}
	switch {
	case verb == "list" && len(positional) == 1:
	case (verb == "trust" || verb == "untrust") && len(positional) == 2:
	default:
		return true, errors.New(usageHumanProof())
	}
	if cfgPath == "" {
		return true, errors.New("no config: set FLEET_CONFIG or pass --config=PATH")
	}
	if verb == "list" {
		return true, listTrust(cfgPath, out)
	}
	path := positional[1]
	if !filepath.IsAbs(path) {
		return true, fmt.Errorf("%q is not an absolute path", path)
	}
	return true, editTrust(trustEdit{
		cfgPath: cfgPath, path: path, remove: verb == "untrust",
		stateDir: getenv("FLEET_STATE_DIR"), now: time.Now(),
	}, out)
}

type trustEdit struct {
	cfgPath  string
	path     string
	remove   bool
	stateDir string
	now      time.Time
}

func editTrust(e trustEdit, out io.Writer) error {
	keys := 0
	if !e.remove {
		// Read BEFORE the config is touched: a list that cannot be read or holds
		// no key would trust nothing, which is not what was asked for.
		n, err := keyListCount(e.path)
		switch {
		case err != nil:
			return fmt.Errorf("not trusting %s: %w; nothing written", e.path, err)
		case n == 0:
			return fmt.Errorf("not trusting %s: it holds no usable Ed25519 key; nothing written", e.path)
		}
		keys = n
	}

	raw, err := os.ReadFile(e.cfgPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", e.cfgPath, err)
	}
	doc, err := decodeConfigDoc(e.cfgPath, raw)
	if err != nil {
		return err
	}
	blockKey, err := foldKey(doc, "humanProof")
	if err != nil {
		return err
	}
	block, ok := doc[blockKey].(map[string]any)
	if !ok && doc[blockKey] != nil {
		return fmt.Errorf("%s: humanProof is not an object; fix that by hand first", e.cfgPath)
	}
	if block == nil {
		block = map[string]any{}
	}
	trustKey, err := foldKey(block, "trust")
	if err != nil {
		return err
	}
	list, ok := block[trustKey].([]any)
	if !ok && block[trustKey] != nil {
		return fmt.Errorf("%s: humanProof.trust is not a list; fix that by hand first", e.cfgPath)
	}

	kept := []any{}
	listed := false
	for _, entry := range list {
		p, ok := entry.(string)
		if !ok {
			return fmt.Errorf("%s: humanProof.trust holds an entry that is not a string; fix that by hand first", e.cfgPath)
		}
		if filepath.Clean(p) == filepath.Clean(e.path) {
			listed = true
			continue
		}
		kept = append(kept, p)
	}

	switch {
	case !e.remove && listed:
		fmt.Fprintf(out, "no change: %s is already trusted (%d key(s))\n", e.path, keys)
		fmt.Fprint(out, trustServiceLine(e.stateDir, raw, false))
		return nil
	case e.remove && !listed:
		fmt.Fprintf(out, "no change: %s is not in humanProof.trust\n", e.path)
		fmt.Fprint(out, trustServiceLine(e.stateDir, raw, false))
		return nil
	case !e.remove:
		block[trustKey] = append(list, e.path)
		doc[blockKey] = block
	case len(kept) > 0:
		block[trustKey] = kept
	default:
		// The last list. An empty humanProof.trust does not load, so the whole
		// block goes, unless that would take something else with it.
		peopleKey, err := foldKey(block, "people")
		if err != nil {
			return err
		}
		if p, _ := block[peopleKey].(string); p != "" {
			return fmt.Errorf("%s is the last trusted list and humanProof.people is set; removing the block would drop "+
				"that setting too. Trust another list first, or remove humanProof by hand; nothing written", e.path)
		}
		relayKey, err := foldKey(doc, "humanRelay")
		if err != nil {
			return err
		}
		if doc[relayKey] == humanRelayModeProofOnly {
			return fmt.Errorf("%s is the last trusted list and humanRelay is %q, which needs one: no input could ever be "+
				"a person's own turn. Trust another list first, or change humanRelay; nothing written", e.path, humanRelayModeProofOnly)
		}
		delete(doc, blockKey)
	}

	backup, err := replaceConfig(e.cfgPath, raw, doc, e.now)
	if err != nil {
		return err
	}
	if e.remove {
		fmt.Fprintf(out, "removed %s from humanProof.trust (backup: %s)\n", e.path, backup)
	} else {
		fmt.Fprintf(out, "trusted %s, %d key(s) (backup: %s)\n", e.path, keys, backup)
	}
	written, err := os.ReadFile(e.cfgPath)
	if err != nil {
		return fmt.Errorf("the change is written, but %s cannot be read back: %w", e.cfgPath, err)
	}
	fmt.Fprint(out, trustServiceLine(e.stateDir, written, true))
	return nil
}

// foldKey is the key of m that the config loader would read as name. The loader
// matches keys without regard to case, so a file that says "humanproof" has a
// humanProof block, and writing a second one beside it would lose an entry. Two
// spellings at once are refused.
func foldKey(m map[string]any, name string) (string, error) {
	found := ""
	for k := range m {
		if !strings.EqualFold(k, name) {
			continue
		}
		if found != "" {
			return "", fmt.Errorf("the config spells %q twice; fix that by hand first", name)
		}
		found = k
	}
	if found == "" {
		return name, nil
	}
	return found, nil
}

// keyListCount reads a key list the way the service does and counts its usable
// keys. Anything that is not a regular file is refused before it is opened: a
// pipe would block the command.
func keyListCount(path string) (int, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, errors.New(redactPathErr(err))
	}
	if !st.Mode().IsRegular() {
		return 0, errors.New("it is not a regular file")
	}
	if st.Size() > maxKeyListBytes {
		return 0, fmt.Errorf("it is larger than %d bytes, which no key list is", maxKeyListBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, errors.New(redactPathErr(err))
	}
	return len(humanproof.ParseKeyList(raw)), nil
}

func listTrust(cfgPath string, out io.Writer) error {
	c, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	if c.HumanProof == nil {
		fmt.Fprintln(out, "no key list is trusted: no signed human proof verifies on this machine")
		return nil
	}
	for _, p := range c.HumanProof.Trust {
		n, err := keyListCount(p)
		if err != nil {
			fmt.Fprintf(out, "%s  0 keys, cannot be read: %v\n", p, err)
			continue
		}
		fmt.Fprintf(out, "%s  %d key(s)\n", p, n)
	}
	return nil
}

// trustServiceLine says whether the running service has the config that is on
// disk. changed is whether this run wrote it.
//
// The service records the hash of the config it applied (reload.go). A matching
// hash is the only proof that it has this list; a different one means it does
// not. With no record at all the command cannot tell, and says so.
func trustServiceLine(stateDir string, onDisk []byte, changed bool) string {
	var st reloadStatus
	known := false
	if stateDir != "" {
		if raw, err := os.ReadFile(filepath.Join(stateDir, reloadStatusFile)); err == nil {
			known = json.Unmarshal(raw, &st) == nil && st.AppliedHash != ""
		}
	}
	hash := contentHash(onDisk)
	restart := restartCommand(runtime.GOOS, os.Getuid())
	switch {
	case known && st.AppliedHash == hash:
		return "the running service has applied the config as it is on disk; no restart is needed\n"
	case !known && !changed:
		return "cannot tell whether the running service has this list (no reload status: FLEET_STATE_DIR unset, or the " +
			"service never started with it). If it has not been restarted since the list last changed, " + restart + "\n"
	}
	line := "restart needed: which key files are trusted is read when the service starts, so a running service keeps " +
		"the list it started with. Until the restart it also refuses the config file as a whole, so principal and " +
		"peer edits wait for it too.\nTo apply it, " + restart + "\n"
	if st.Error != "" && st.RefusedHash == hash {
		line += "the running service said: " + st.Error + "\n"
	}
	return line
}

// restartCommand names the restart for a service that `muster service install`
// set up; a service run another way is restarted its own way.
func restartCommand(goos string, uid int) string {
	switch goos {
	case "linux":
		return "restart the service (as `muster service install` set it up: systemctl --user restart " + svcUnitName + ")"
	case "darwin":
		return fmt.Sprintf("restart the service (as `muster service install` set it up: launchctl kickstart -k user/%d/%s)", uid, svcLabel)
	}
	return "restart the service"
}
