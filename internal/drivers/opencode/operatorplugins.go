package opencode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
)

// Operator plugins (muster #631).
//
// A runtime plugin is code the runtime runs inside itself, with a say over every
// tool call. An agent that needs one — a guard that denies what it must never do —
// cannot bring it: only the machine's operator says which files may be loaded, in
// `opencode.plugins` of the file FLEET_CONFIG names, and a definition only NAMES
// one (`agentSpec.plugins`). A plugin no definition names is loaded by no session.
//
// The point of naming a guard is that the session is under it, so every doubt
// refuses the start rather than start without it:
//
//   - a name the operator has not configured;
//   - a bypass session (the runtime is then started with --pure, which keeps
//     the plugin out). The pre-approved mode that keeps it is `auto` (muster
//     #656, permission.go), which in turn is refused without one;
//   - the 2.x line, whose plugin interface is another one;
//   - a sandbox that allows loopback only (the runtime cannot fetch the package
//     its plugins are built against);
//   - a file that cannot be read, or one this session could replace: a guard the
//     guarded session can rewrite is not one;
//   - a plugin that did not report that it loaded.
//
// The session is given a COPY, taken at every start into its own directory, so no
// read grant is added to a sandbox and a relaunch takes the operator's file as it
// then stands. What the configuration lists is a small loader written by this
// driver, which imports the copy, calls its one exported function and writes a
// receipt carrying this start's nonce. The runtime does not say whether a plugin
// loaded; the receipt does. It also says whether the hooks that function returned
// include the one that runs before a tool call, which an `auto` session requires
// of at least one of its plugins (muster #656).
//
// What this is not: a boundary against the project the session works in (a
// project's own plugins load too, muster #692), nor against a session set on
// defeating it — it can write its own directory, where the copy and the loader
// are.

// operatorPluginMaxBytes bounds a plugin file. A plugin is one hand-written or
// bundled module; this is far past either, and keeps a wrong path (a log, a disk
// image) from being read into memory and copied into every session.
const operatorPluginMaxBytes = 1 << 20

var operatorPluginExtensions = map[string]bool{".js": true, ".mjs": true, ".ts": true}

const (
	pluginsDirName  = "plugins"         // under the session's agentspec directory
	pluginsReceipts = "plugin-receipts" // the same
)

// How long a start waits, once the runtime has answered for the session's agents,
// for a plugin's receipt. The runtime loads plugins before it answers, so this is
// slack for a slow disk and not the time a plugin is given.
const (
	pluginReceiptWait  = 3 * time.Second
	pluginReceiptPause = 50 * time.Millisecond
)

type operatorPlugin struct{ name, path string }

// OperatorPlugins are the operator's plugin files by name, parsed and checked. The
// zero value is "none".
type OperatorPlugins struct {
	plugins []operatorPlugin // sorted by name
}

// Len is how many plugins are defined.
func (o OperatorPlugins) Len() int { return len(o.plugins) }

func (o OperatorPlugins) lookup(name string) (operatorPlugin, bool) {
	for _, p := range o.plugins {
		if p.name == name {
			return p, true
		}
	}
	return operatorPlugin{}, false
}

// ParseOperatorPlugins reads the `opencode.plugins` object of the config file: a
// name for each plugin file, by absolute path. It is called at start, by the
// doctor and by a reload, so the three agree. It does not open a file: a file is
// judged by the start that needs it, as it then stands. Nil or an empty input
// means none.
func ParseOperatorPlugins(raw json.RawMessage) (OperatorPlugins, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return OperatorPlugins{}, nil
	}
	members, err := decodeObject(raw)
	if err != nil {
		return OperatorPlugins{}, fmt.Errorf("opencode.plugins must be an object of plugin files keyed by name: %w", err)
	}
	out := OperatorPlugins{plugins: make([]operatorPlugin, 0, len(members))}
	for _, kv := range members {
		if !toolServerNameRe.MatchString(kv.key) {
			return OperatorPlugins{}, fmt.Errorf("opencode.plugins: the name %q is not 1 to 64 letters, digits, '-' and '_'", kv.key)
		}
		var path string
		if err := json.Unmarshal(kv.value, &path); err != nil {
			return OperatorPlugins{}, fmt.Errorf("opencode.plugins.%s must be a string: the plugin file's absolute path", kv.key)
		}
		if !filepath.IsAbs(path) {
			return OperatorPlugins{}, fmt.Errorf("opencode.plugins.%s must be an absolute path", kv.key)
		}
		if !operatorPluginExtensions[filepath.Ext(path)] {
			return OperatorPlugins{}, fmt.Errorf("opencode.plugins.%s must name a .js, .mjs or .ts file", kv.key)
		}
		out.plugins = append(out.plugins, operatorPlugin{name: kv.key, path: path})
	}
	sort.Slice(out.plugins, func(i, j int) bool { return out.plugins[i].name < out.plugins[j].name })
	return out, nil
}

// WithOperatorPlugins gives the driver the operator's plugin files. A session is
// given one only when its agent definition names it.
func WithOperatorPlugins(p OperatorPlugins) Option { return func(d *Driver) { d.plugins = p } }

// declaresPlugins is whether this driver translates `agentSpec.plugins`: on the
// 1.x line only. It reads the last version verdict and never probes — it is
// asked on every capabilities read — and says yes where there is no verdict,
// because a start judges the runtime itself.
func (d *Driver) declaresPlugins() bool {
	if d.shared != nil {
		return false
	}
	if d.baseURL != "" {
		return true
	}
	g := &d.runtimeGate
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.judged || !fingerprintOf(d.bin).same(g.probed) {
		return true
	}
	return wireForVersion(g.version) == wire1
}

// startPlugin is one plugin a definition names, as this start read it.
type startPlugin struct {
	name string
	ext  string
	data []byte
	// through is every path by which a write could change what the next start
	// reads: the configured path, each link it goes through, and the file itself.
	through []string
}

// pluginRefusal says why a named plugin cannot be given to this session. The text
// names the plugin and never a path. No Reason is set on purpose: a client that
// reads agent-spec-unsupported falls back to naming an agent the runtime has,
// which would run the session without the plugin it asked for.
func (d *Driver) pluginRefusal(name, why string) error {
	return &fleet.Error{
		Kind:    fleet.ErrorUnsupported,
		Machine: d.machine,
		Message: fmt.Sprintf("create: the plugin %q cannot be given to this session: %s (#631)", name, why),
	}
}

// namedPlugins reads the plugins a definition names and judges everything that
// needs no sandbox plan, before anything of the session is made. The files are
// read here, into memory, because a relaunch rebuilds the directory the previous
// copies are in.
func (d *Driver) namedPlugins(def fleet.AgentSpec, spec fleet.SessionSpec, wire wireProtocol) ([]startPlugin, error) {
	if len(def.Plugins) == 0 {
		return nil, nil
	}
	chosen := make([]operatorPlugin, 0, len(def.Plugins))
	for _, name := range def.Plugins {
		p, ok := d.plugins.lookup(name)
		if !ok {
			return nil, d.agentSpecInvalid("agentSpec.plugins names %q, which this machine's operator has not configured", name)
		}
		chosen = append(chosen, p)
	}
	first := chosen[0].name
	if spec.PermissionMode == fleet.PermissionModeBypass {
		return nil, d.pluginRefusal(first, "a bypass session is started with --pure, which keeps the plugin out")
	}
	if wire == wire2 {
		return nil, d.pluginRefusal(first, "this machine's runtime is on the 2.x line, which loads no plugin for a definition yet")
	}
	own := []string{string(spec.Cwd)}
	if k := def.Knowledge; k != nil && k.Write {
		own = append(own, string(k.Home))
	}
	out := make([]startPlugin, 0, len(chosen))
	for _, p := range chosen {
		data, err := readPluginFile(p.path)
		if err != nil {
			return nil, d.pluginRefusal(p.name, err.Error())
		}
		through := pathsThrough(p.path)
		if writableThrough(through, own) {
			return nil, d.pluginRefusal(p.name, "this session can replace its file, so it would not be a guard: "+
				"keep plugin files outside every directory a session works in")
		}
		out = append(out, startPlugin{name: p.name, ext: filepath.Ext(p.path), data: data, through: through})
	}
	return out, nil
}

// checkPluginsSandbox is the half of the judgement that needs the sandbox plan.
func (d *Driver) checkPluginsSandbox(plugins []startPlugin, plan *sandboxPlan) error {
	if len(plugins) == 0 || plan == nil {
		return nil
	}
	if plan.network == fleet.SandboxNetworkClosed {
		return d.pluginRefusal(plugins[0].name, "this session's sandbox allows loopback only, and the runtime "+
			"cannot fetch the package its plugins need")
	}
	for _, p := range plugins {
		if writableThrough(p.through, plan.write) {
			return d.pluginRefusal(p.name, "this session's sandbox lets it replace the file, so it would not be a guard")
		}
	}
	return nil
}

// readPluginFile reads a configured plugin, bounded. Its errors are written for
// the refusal and carry no path.
func readPluginFile(path string) ([]byte, error) {
	unreadable := errors.New("its file is missing or cannot be read; the operator has to repair it")
	// Judged before the open: opening a named pipe waits for a writer.
	info, err := os.Stat(path)
	if err != nil {
		return nil, unreadable
	}
	irregular := errors.New("it is not a regular file; the operator has to repair it")
	if !info.Mode().IsRegular() {
		return nil, irregular
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, unreadable
	}
	defer f.Close()
	if info, err = f.Stat(); err != nil {
		return nil, unreadable
	}
	if !info.Mode().IsRegular() {
		return nil, irregular
	}
	data, err := io.ReadAll(io.LimitReader(f, operatorPluginMaxBytes+1))
	if err != nil {
		return nil, unreadable
	}
	if len(data) > operatorPluginMaxBytes {
		return nil, fmt.Errorf("its file is larger than %d bytes", operatorPluginMaxBytes)
	}
	return data, nil
}

// pathsThrough lists path as written, every symbolic link it goes through (a
// directory on the way as much as the file), and where it ends up. Whoever can
// write at any of them can change what the path reads.
func pathsThrough(path string) []string {
	out := []string{filepath.Clean(path)}
	split := func(p string) (string, []string) {
		root := filepath.VolumeName(p) + string(filepath.Separator)
		rest := strings.TrimPrefix(filepath.Clean(p), root)
		if rest == "" {
			return root, nil
		}
		return root, strings.Split(rest, string(filepath.Separator))
	}
	at, rest := split(path)
	for hops := 0; len(rest) > 0 && hops < 40; {
		next := filepath.Join(at, rest[0])
		rest = rest[1:]
		info, err := os.Lstat(next)
		if err != nil {
			break
		}
		if info.Mode()&os.ModeSymlink == 0 {
			at = next
			continue
		}
		hops++
		out = append(out, next)
		target, err := os.Readlink(next)
		if err != nil {
			break
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(at, target)
		}
		target = filepath.Join(append([]string{target}, rest...)...)
		out = append(out, target)
		at, rest = split(target)
	}
	return append(out, sandbox.ResolvePath(path))
}

// writableThrough reports whether any of the paths is one of the roots or lies in
// one. Roots are compared as written and resolved, and by the directory itself
// too, so a file system that ignores case does not hide a match.
func writableThrough(paths, roots []string) bool {
	for _, root := range roots {
		if root == "" {
			continue
		}
		info, statErr := os.Stat(root)
		for _, p := range paths {
			if sandbox.CoversOrIs(filepath.Clean(root), p) || sandbox.CoversOrIs(sandbox.ResolvePath(root), p) {
				return true
			}
			if statErr != nil {
				continue
			}
			for at := p; ; at = filepath.Dir(at) {
				if here, err := os.Stat(at); err == nil && os.SameFile(info, here) {
					return true
				}
				if at == filepath.Dir(at) {
					break
				}
			}
		}
	}
	return false
}

// pluginCheck is what a started server is asked about before the session is
// answered: each named plugin's receipt, carrying this start's nonce.
type pluginCheck struct {
	cwd   string
	nonce string
	names []string // names[i] writes receipts/NN, NN = i+1
	dir   string   // the receipts directory
	// needsGuard is an auto session's demand (muster #656): at least one of the
	// plugins must have the hook that sees a tool call before it runs.
	needsGuard bool
}

// guardHook is the runtime's hook that runs before every tool call and can deny
// it. A plugin without it checks nothing, whatever else it does (muster #656).
const guardHook = "tool.execute.before"

// What a loader writes after the nonce: whether the plugin's hooks include
// guardHook. Both are spelled out, so a receipt read short is neither.
const (
	receiptGuard   = " guard"
	receiptNoGuard = " no-guard"
)

func pluginNumber(i int) string { return fmt.Sprintf("%02d", i+1) }

// writePlugins puts this start's copies, loaders and receipt directory in the
// session's agentspec directory. It runs after writeAgentSpecFiles, which rebuilds
// that directory, so no earlier start's receipt is there. It returns what the
// configuration lists and what afterStart must see.
func writePlugins(dir, cwd string, plugins []startPlugin) ([]string, *pluginCheck, error) {
	if len(plugins) == 0 {
		return nil, nil, nil
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, nil, fmt.Errorf("opencode: making a plugin receipt: %w", err)
	}
	base := filepath.Join(dir, agentSpecDirName)
	check := &pluginCheck{cwd: cwd, nonce: hex.EncodeToString(raw), dir: filepath.Join(base, pluginsReceipts)}
	code := filepath.Join(base, pluginsDirName)
	for _, d := range []string{code, check.dir} {
		if err := privfs.MkdirAll(d); err != nil {
			return nil, nil, fmt.Errorf("opencode: creating the session's plugin directory: %w", err)
		}
	}
	var urls []string
	for i, p := range plugins {
		n := pluginNumber(i)
		copyPath := filepath.Join(code, n+"-plugin"+p.ext)
		loader := filepath.Join(code, n+".js")
		if err := privfs.WriteFile(copyPath, p.data); err != nil {
			return nil, nil, fmt.Errorf("opencode: copying the plugin %q: %w", p.name, err)
		}
		source := pluginLoader(fileURL(copyPath), filepath.Join(check.dir, n), check.nonce)
		if err := privfs.WriteFile(loader, []byte(source)); err != nil {
			return nil, nil, fmt.Errorf("opencode: writing the loader of the plugin %q: %w", p.name, err)
		}
		urls = append(urls, fileURL(loader))
		check.names = append(check.names, p.name)
	}
	return urls, check, nil
}

func fileURL(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

// jsString is s as a JavaScript string literal. JSON's is one.
func jsString(s string) string {
	b, _ := json.Marshal(s) // a string always encodes
	return string(b)
}

// pluginLoader is the module the runtime is given in the plugin's place. It
// exports one function only: the runtime calls every function a module exports.
func pluginLoader(module, receipt, nonce string) string {
	return "// Written by the service for this start (muster #631).\n" +
		"import * as plugin from " + jsString(module) + ";\n" +
		"import { writeFileSync } from \"node:fs\";\n" +
		"\n" +
		"export default async function (input, options) {\n" +
		"  const found = [...new Set(Object.values(plugin).filter((v) => typeof v === \"function\"))];\n" +
		"  if (found.length !== 1 || typeof plugin.default?.server === \"function\")\n" +
		"    throw new Error(\"muster: the plugin file must export exactly one function\");\n" +
		"  const hooks = await found[0](input, options);\n" +
		"  if (hooks === null || typeof hooks !== \"object\")\n" +
		"    throw new Error(\"muster: the plugin function returned no hooks\");\n" +
		"  const guard = typeof hooks[" + jsString(guardHook) + "] === \"function\";\n" +
		"  writeFileSync(" + jsString(receipt) + ", " + jsString(nonce) + " + (guard ? " + jsString(receiptGuard) +
		" : " + jsString(receiptNoGuard) + "), { mode: 0o600 });\n" +
		"  return hooks;\n" +
		"}\n"
}

// checkPlugins asks the started server for the session's agents, which makes the
// runtime load the session's configuration and its plugins, and then requires
// every named plugin's receipt.
func (d *Driver) checkPlugins(ctx context.Context, srv *server) error {
	c := srv.plugins
	if c == nil {
		return nil
	}
	if srv.wire == wire2 {
		return d.pluginRefusal(c.names[0], "this machine's runtime is on the 2.x line, which loads no plugin for a definition yet")
	}
	var agents json.RawMessage
	if err := d.do(ctx, srv, "GET", "/agent?directory="+url.QueryEscape(c.cwd), nil, &agents); err != nil {
		if isUnreachable(err) || isCtxErr(err) {
			// A runtime that did not answer is not a plugin that did not load
			// (the same rule as the tool servers', muster #687): retryable.
			return err
		}
		return d.pluginRefusal(c.names[0], "the runtime could not load the session, and a session is not started on a guess")
	}
	deadline := time.Now().Add(pluginReceiptWait)
	for {
		missing, guarded := "", false
		for i, name := range c.names {
			loaded, guard := readReceipt(filepath.Join(c.dir, pluginNumber(i)), c.nonce)
			if !loaded {
				missing = name
				break
			}
			guarded = guarded || guard
		}
		if missing == "" {
			if c.needsGuard && !guarded {
				return d.permissionModeRefusal(permissionModeAuto, "none of the plugins its definition names has a "+
					guardHook+" hook, so nothing would check a tool call (#656)")
			}
			return nil
		}
		if time.Now().After(deadline) {
			return d.pluginRefusal(missing, "it did not load: the file must load on this runtime and export "+
				"exactly one function, which returns its hooks")
		}
		select {
		case <-time.After(pluginReceiptPause):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// readReceipt reports whether path holds this start's receipt, and whether the
// plugin that wrote it has guardHook.
func readReceipt(path, nonce string) (loaded, guard bool) {
	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	got, err := io.ReadAll(io.LimitReader(f, int64(len(nonce)+len(receiptNoGuard))+1))
	if err != nil {
		return false, false
	}
	switch string(got) {
	case nonce + receiptGuard:
		return true, true
	case nonce + receiptNoGuard:
		return true, false
	}
	return false, false
}

// addNamedPluginHint tells the reader of a readiness timeout that this start also
// had the runtime fetching what the named plugins are built against.
func addNamedPluginHint(err error, plugins []startPlugin) {
	var st *driver.StepTimeout
	if len(plugins) == 0 || !errors.As(err, &st) || st.Step != stepReady {
		return
	}
	hint := "the runtime also fetches support files for the named plugins, so the package registry " +
		"must be reachable on a session's first start"
	if st.Hint != "" {
		hint = st.Hint + "; " + hint
	}
	st.Hint = hint
}
