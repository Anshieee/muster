package opencode

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/futurelastic/muster/internal/compat"
)

// compatPack is the directory `--pack` writes: the raw evidence each check
// produced, so a tool outside this repository can replay its own decoders over
// the same answers without driving the candidate again. What those tools are is
// none of this repository's business.
//
// It is local data, created 0700. Every body is the runtime's own JSON, and a
// route or a body that named the session's private directory has that directory
// rewritten to a placeholder — the pack is not meant to leave the machine
// unread, but it should not carry a real path either.
type compatPack struct{ dir string }

// newCompatPack creates (or reuses) the directory. It refuses one that already
// holds anything else: mixing a run's evidence into a directory that has other
// contents is how a pack ends up describing two different candidates.
func newCompatPack(dir string) (*compatPack, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, compatUsagef("--pack %q: %v", dir, err)
	}
	if entries, err := os.ReadDir(abs); err == nil && len(entries) > 0 {
		return nil, compatUsagef("--pack %q already has contents; give a new or empty directory", dir)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, compatUsagef("--pack %q: %v", dir, err)
	}
	return &compatPack{dir: abs}, nil
}

// writeReport stores the finished report alongside the evidence.
func (p *compatPack) writeReport(r compat.Report) error {
	f, err := os.OpenFile(filepath.Join(p.dir, "report.json"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("writing the report into the pack: %w", err)
	}
	defer f.Close()
	return compat.WriteJSON(f, r)
}

// writeEvidence stores one file per captured answer, plus the session's own
// configuration and the serve command's argv, and a manifest listing them.
func (p *compatPack) writeEvidence(h *compatHarness) error {
	// scrub rewrites the session's private directory to a placeholder, in both
	// its raw and its URL-escaped forms, since a route carries the escaped one.
	scrub := func(s string) string {
		if h.dir == "" {
			return s
		}
		s = strings.ReplaceAll(s, h.dir, "<session>")
		s = strings.ReplaceAll(s, url.QueryEscape(h.dir), "<session>")
		s = strings.ReplaceAll(s, url.PathEscape(h.dir), "<session>")
		return s
	}

	capsDir := filepath.Join(p.dir, "captures")
	if err := os.MkdirAll(capsDir, 0o700); err != nil {
		return err
	}
	var files []string
	names := make([]string, 0, len(h.caps))
	for name := range h.caps {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		c := h.caps[name]
		rec := map[string]any{
			"method":      c.method,
			"route":       scrub(c.route),
			"status":      c.status,
			"contentType": c.contentType,
			"noFrame":     c.noFrame,
		}
		if c.err != nil {
			rec["error"] = c.err.Error()
		}
		if len(c.body) > 0 {
			b := []byte(scrub(string(c.body)))
			if json.Valid(b) {
				rec["body"] = json.RawMessage(b)
			} else {
				rec["body"] = string(b)
			}
		}
		raw, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			return err
		}
		rel := filepath.Join("captures", name+".json")
		if err := os.WriteFile(filepath.Join(p.dir, rel), append(raw, '\n'), 0o600); err != nil {
			return err
		}
		files = append(files, rel)
	}

	if len(h.configJSON) > 0 {
		rel := filepath.Join("session", "opencode.json")
		if err := os.MkdirAll(filepath.Dir(filepath.Join(p.dir, rel)), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(p.dir, rel), []byte(scrub(string(h.configJSON))), 0o600); err != nil {
			return err
		}
		files = append(files, rel)
	}
	if h.configErr != nil {
		rel := filepath.Join("session", "config-error.txt")
		if err := os.MkdirAll(filepath.Dir(filepath.Join(p.dir, rel)), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(p.dir, rel), []byte(h.configErr.Error()+"\n"), 0o600); err != nil {
			return err
		}
		files = append(files, rel)
	}
	if len(h.serveArgs) > 0 {
		raw, err := json.MarshalIndent(scrubArgs(h.serveArgs, scrub), "", "  ")
		if err != nil {
			return err
		}
		rel := filepath.Join("session", "serve-args.json")
		if err := os.MkdirAll(filepath.Dir(filepath.Join(p.dir, rel)), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(p.dir, rel), append(raw, '\n'), 0o600); err != nil {
			return err
		}
		files = append(files, rel)
	}

	sort.Strings(files)
	manifest, err := json.MarshalIndent(map[string]any{
		"schema": compat.Schema,
		"note":   "Local evidence for one compat run. Each capture is the runtime's own answer; the session's private directory is rewritten to <session>. The session's opencode.json and serve command are what this driver wrote.",
		"files":  files,
	}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(p.dir, "manifest.json"), append(manifest, '\n'), 0o600)
}

// scrubArgs copies argv with each argument scrubbed.
func scrubArgs(args []string, scrub func(string) string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = scrub(a)
	}
	return out
}
