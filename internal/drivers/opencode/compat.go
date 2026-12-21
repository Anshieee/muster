package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/futurelastic/muster/internal/compat"
)

// muster #658: `muster compat --opencode`.
//
// # What this is
//
// The opencode driver does not read a terminal — it reads JSON from the
// runtime's HTTP API, and none of that JSON is a published contract. A new
// runtime release can rename or retype any of it, and the first sign is a fleet
// whose sessions stopped being created, joined to their directory, confirmed or
// classified. This asks before the fleet takes the build.
//
// # Why it lives in this package
//
// The checks call unexported driver code — the wire types, the session
// configuration writer, the serve-command builder, the environment builder —
// so they sit beside it, exactly as the tmux driver's checks do. This file
// exports exactly two names: CompatOptions and RunCompat. The report contract
// itself (types, catalogue, runner, exit codes) is in internal/compat, which
// imports nothing from this repository.
//
// # What it can and cannot assert
//
// The runtime's JSON is not a contract, so a check certifies the one thing it
// can: that the candidate still answers in the shape this driver's wire structs
// decode (compat_shape.go). A field renamed or retyped on the wire leaves the
// struct zero, and this catches it by name and path before the fleet does.
//
// Two things it cannot do without a model turn, and says so rather than
// guessing: a message list is read from a session that has run none, so
// O-MESSAGE pins the envelope but sees no assistant message in it; and no probe
// can make the runtime park on a permission ask, so O-PERMISSION pins the ask
// shape on an empty list. O-SESSIONCONFIG asserts what this driver WRITES (the
// session's own opencode.json and the serve command's argv), not what the
// runtime echoes back: whether the runtime merges that file into GET /config is
// a fact about an interface this check cannot read locally.
//
// The command only reports. It never installs, pins, switches or promotes a
// build; that decision belongs to whoever reads the report.

// CompatOptions configures RunCompat.
type CompatOptions struct {
	// Bin is the candidate binary: an absolute path. It is launched by that
	// path — resolved through symlinks first — and never looked up on PATH,
	// because a login shell's PATH would silently put the installed build back
	// in front of the candidate.
	Bin string
	// Only restricts the run to these check IDs (already validated by the
	// caller, or refused here). Empty runs every check.
	Only []string
	// PackDir, when set, receives the raw evidence each check produced.
	PackDir string
	// Build identifies the muster code running the checks.
	Build compat.Build
	// Log receives progress lines. Nil discards.
	Log io.Writer
	// Getenv reads the environment; nil means os.Getenv. Injectable so a test
	// cannot be influenced by the machine it runs on.
	Getenv func(string) string

	// BaseURL, Username and Password, when set, point the checks at an
	// already-running server instead of starting one from Bin. It is the test
	// seam: the synthetic runtime a test builds answers the pinned shapes (or a
	// changed one), and Bin then only names the candidate in the report. In a
	// real run BaseURL is empty and every check drives the binary itself.
	BaseURL  string
	Username string
	Password string
}

// compatRequestTimeout bounds one ordinary request against the runtime. The
// event stream is not bounded by it (it is long-lived); readEvent has its own
// window.
const compatRequestTimeout = 30 * time.Second

// compatEventWindow is how long the event probe waits for one frame. An event
// arrives only when something happens, and a check does not make anything
// happen, so a window with nothing in it is a pass, not a failure.
const compatEventWindow = 8 * time.Second

// compatCaptureLimit caps one response body read into memory.
const compatCaptureLimit = 8 << 20

// RunCompat checks the candidate and returns the schema 1 report.
//
// The error is for an invocation that cannot be run at all — the path is not an
// absolute path to an executable file, or --only names a check this build has
// no implementation for. Those produce no report. Every other problem,
// including a candidate that cannot be identified or a server that cannot
// start, is a REPORT whose checks are error:true, because "could not run" must
// reach the caller as something it can retry, not as a disappearing act.
//
// A non-nil error may accompany a non-zero report: a --pack that could not be
// written is reported as an error, but never hides the verdict it belongs to.
func RunCompat(ctx context.Context, o CompatOptions) (compat.Report, error) {
	started := time.Now()
	getenv := o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	only, err := compat.ResolveOnly(o.Only)
	if err != nil {
		return compat.Report{}, err
	}
	shared := o.BaseURL != ""
	var resolved string
	if shared {
		if o.Bin == "" {
			o.Bin = o.BaseURL
		}
	} else {
		if resolved, err = resolveOpencodeCandidate(o.Bin); err != nil {
			return compat.Report{}, err
		}
	}

	h := &compatHarness{
		getenv:   getenv,
		log:      o.Log,
		client:   &http.Client{Timeout: compatRequestTimeout},
		stream:   &http.Client{},
		shared:   shared,
		resolved: resolved,
		baseURL:  o.BaseURL,
		username: o.Username,
		password: o.Password,
		caps:     map[string]opencodeCapture{},
	}
	// Teardown is deferred as soon as the harness exists, so a panic anywhere
	// below still removes the private server and its directory; it is also
	// called explicitly before the report is built so that a cleanup problem
	// can be reported. It is idempotent, and does nothing when no server was
	// ever started.
	defer h.teardown()
	suite := newOpencodeCompatSuite(h)
	// Validate the suite and --only before any expensive work, so a typo costs
	// nothing.
	if err := suite.Validate(); err != nil {
		return compat.Report{}, fmt.Errorf("internal: the opencode compat suite is inconsistent: %w", err)
	}
	if _, err := compat.ErroredAll(suite, only, ""); err != nil {
		return compat.Report{}, err
	}

	var pack *compatPack
	if o.PackDir != "" {
		if pack, err = newCompatPack(o.PackDir); err != nil {
			return compat.Report{}, err
		}
	}

	rep := compat.Report{ColabFleet: o.Build, Only: only, Runtime: compat.RuntimeOpencode}
	var results []compat.Result
	if shared {
		cand := compat.Candidate{Path: o.Bin}
		rep.Opencode = &cand
		results, err = compat.Run(ctx, suite, compat.RunOptions{Only: only, Log: o.Log})
	} else {
		cand, ierr := describeOpencodeCandidate(ctx, o.Bin, resolved, getenv)
		rep.Opencode = &cand
		if ierr != nil {
			// Nothing can be judged about a build that cannot even say what it is.
			results, err = compat.ErroredAll(suite, only, "could not identify the candidate: "+ierr.Error())
		} else {
			results, err = compat.Run(ctx, suite, compat.RunOptions{Only: only, Log: o.Log})
		}
	}
	// Everything the run made goes away before the verdict is assembled.
	h.teardown()
	if err != nil {
		return compat.Report{}, err
	}
	rep.Checks = results
	rep.DurationMs = time.Since(started).Milliseconds()
	rep.Finalize()

	var problems []error
	if pack != nil {
		if perr := pack.writeEvidence(h); perr != nil {
			problems = append(problems, fmt.Errorf("--pack evidence: %w", perr))
		}
		if perr := pack.writeReport(rep); perr != nil {
			problems = append(problems, fmt.Errorf("--pack: %w", perr))
		}
	}
	// A cleanup that could not finish is reported, not swallowed: the verdict
	// is still returned, but the caller must know something may be left behind.
	problems = append(problems, h.tearErrs...)
	return rep, errors.Join(problems...)
}

// compatHarness holds what one run learns. Probes write into it; check
// evaluators read from it. Nothing in it is shared between runs.
type compatHarness struct {
	getenv func(string) string
	log    io.Writer

	// client bounds an ordinary request; stream is for the long-lived event
	// connection and has no timeout of its own (readEvent's window bounds it).
	client *http.Client
	stream *http.Client

	// shared is true when the checks talk to an already-running server
	// (CompatOptions.BaseURL) rather than starting one from the binary.
	shared bool

	// resolved is the symlink-resolved candidate path, empty in shared mode.
	resolved string
	baseURL  string
	username string
	password string

	// dir is the session-scoped directory the config probe made, removed with
	// the server. sessionID is what the create answered, when it answered one.
	dir       string
	sessionID string
	srv       *server

	// caps is what the probes recorded, keyed by probe id; the checks read it.
	caps map[string]opencodeCapture
	// configJSON is the session's own opencode.json as written, and configErr
	// why it could not be written; serveArgs the argv the bypass serve command
	// would carry. Both are O-SESSIONCONFIG's evidence.
	configJSON []byte
	configErr  error
	serveArgs  []string

	tearOnce sync.Once
	tearErrs []error
}

// teardown stops the private server and removes its session directory. Safe to
// call any number of times, and does nothing when neither was ever made.
func (h *compatHarness) teardown() {
	h.tearOnce.Do(func() {
		if h.srv != nil {
			h.srv.teardown()
		}
		if h.dir != "" {
			if err := os.RemoveAll(h.dir); err != nil {
				h.tearErrs = append(h.tearErrs, fmt.Errorf("removing the session directory: %w", err))
			}
		}
	})
}

// newOpencodeCompatSuite assembles every probe and check this build implements.
// A step that adds checks adds its probes and checks here, together with their
// catalogue rows and their rows in docs/compat.md.
func newOpencodeCompatSuite(h *compatHarness) compat.Suite {
	var s compat.Suite
	h.addStatic(&s)
	h.addServer(&s)
	h.addSession(&s)
	h.addReads(&s)
	h.addChecks(&s)
	return s
}

// opencodeCapture is one request's raw answer, kept for the checks to judge and
// for --pack to write.
type opencodeCapture struct {
	method      string
	route       string
	status      int
	contentType string
	body        []byte
	// err is a transport failure: the request never got an answer. A non-2xx
	// answer is a status, not an error.
	err error
	// noFrame is set by the event probe when the window closed with nothing on
	// the stream, which is evidence, not a failure.
	noFrame bool
}

// label names the request for a report detail, without its query.
func (c opencodeCapture) label() string {
	route := c.route
	if i := strings.IndexByte(route, '?'); i >= 0 {
		route = route[:i]
	}
	if c.method == "" {
		return route
	}
	return c.method + " " + route
}

// record stores one capture under its probe id.
func (h *compatHarness) record(name string, c opencodeCapture) {
	h.caps[name] = c
}

// request sends one authenticated JSON request to the runtime and reads its
// bounded body. It is the one place a check's HTTP goes through, so the
// credential and the Accept header cannot be forgotten at a call site.
func (h *compatHarness) request(ctx context.Context, method, route string, body any, accept string) opencodeCapture {
	c := opencodeCapture{method: method, route: route}
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			c.err = err
			return c
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.baseURL+route, rdr)
	if err != nil {
		c.err = err
		return c
	}
	req.SetBasicAuth(h.username, h.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		c.err = err
		return c
	}
	defer resp.Body.Close()
	c.status = resp.StatusCode
	c.contentType = resp.Header.Get("Content-Type")
	raw, err := io.ReadAll(io.LimitReader(resp.Body, compatCaptureLimit))
	if err != nil {
		c.err = err
		return c
	}
	c.body = raw
	return c
}

// readEvent opens the event stream and captures the first frame, cancelling as
// soon as one arrives so a long-lived connection does not hold the probe open.
// A window that closes with nothing on the stream leaves body empty and err
// nil: the caller reads that as noFrame.
func (h *compatHarness) readEvent(ctx context.Context) opencodeCapture {
	c := opencodeCapture{method: http.MethodGet, route: "/event"}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, h.baseURL+"/event", nil)
	if err != nil {
		c.err = err
		return c
	}
	req.SetBasicAuth(h.username, h.password)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := h.stream.Do(req)
	if err != nil {
		c.err = err
		return c
	}
	defer resp.Body.Close()
	c.status = resp.StatusCode
	c.contentType = resp.Header.Get("Content-Type")
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, compatCaptureLimit))
		c.body = raw
		return c
	}
	var frame []byte
	serr := readSSE(resp.Body, compatCaptureLimit, func(data []byte) {
		if frame == nil {
			frame = append([]byte(nil), data...)
			cancel() // one frame is enough; stop reading
		}
	})
	if len(frame) > 0 {
		c.body = frame
		return c
	}
	// No frame. The window closing is a pass — the stream is not a poll — but a
	// stream that ended on its own before any frame is a server that dropped a
	// connection it should have held open.
	if errors.Is(serr, context.DeadlineExceeded) || errors.Is(serr, context.Canceled) {
		c.noFrame = true
		return c
	}
	if serr == nil {
		serr = io.EOF
	}
	c.err = serr
	return c
}

// addStatic registers the probe that writes and reads back the session's own
// configuration and builds the bypass serve command, and the check that reads
// its result.
func (h *compatHarness) addStatic(s *compat.Suite) {
	const probe = "static.config"
	s.Probes = append(s.Probes, compat.Probe{
		ID: probe, Stage: 0, Budget: 30 * time.Second,
		Run: func(ctx context.Context) error {
			dir, err := os.MkdirTemp("", "muster-opencode-compat-")
			if err != nil {
				return fmt.Errorf("creating the session directory: %w", err)
			}
			for _, sub := range sessionSubdirs() {
				if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
					_ = os.RemoveAll(dir)
					return fmt.Errorf("creating the session directory: %w", err)
				}
			}
			h.dir = dir
			// A bypass session's configuration, with an agent, an instruction
			// file and a tool server, so every key this driver writes is
			// exercised. The plan is the session directory itself.
			plan := &sandboxPlan{read: []string{dir}, write: []string{dir}}
			agents := operatorAgents{"probe": json.RawMessage(`{"model":"probe/model"}`)}
			instructions := []string{filepath.Join(dir, "AGENTS.md")}
			toolServers := map[string]any{"probe": map[string]any{"type": "local", "command": []string{"true"}}}
			if err := writeSessionConfig(dir, true, plan, providerPolicy{}, agents, instructions, withToolServers(toolServers)); err != nil {
				// The file this driver writes is the thing under test, so a
				// failure to write it is evidence for O-SESSIONCONFIG to
				// report, not an environment failure that skips the run.
				h.configErr = err
				return nil
			}
			raw, err := os.ReadFile(filepath.Join(dir, permissionConfigRel))
			if err != nil {
				h.configErr = err
				return nil
			}
			h.configJSON = raw
			h.serveArgs = buildServeCmd("opencode", dir, 1234, "muster-compat", "secret", nil, nil, bypassArgs()...).Args
			return nil
		},
	})
}

// addServer registers the probe that starts the candidate's own server.
func (h *compatHarness) addServer(s *compat.Suite) {
	const probe = "server.up"
	s.Probes = append(s.Probes, compat.Probe{
		ID: probe, Stage: 1, Needs: []string{"static.config"}, Budget: 2 * time.Minute,
		Run: func(ctx context.Context) error {
			if h.shared {
				return nil // already running; the checks talk to it
			}
			srv, err := startServer(ctx, h.resolved, h.dir, "muster-compat", opencodeCompatEnv(h.dir, h.getenv), nil, bypassArgs()...)
			if err != nil {
				return err
			}
			h.srv = srv
			h.baseURL = srv.baseURL
			h.username = srv.username
			h.password = srv.password
			return nil
		},
	})
}

// addSession registers the probe that creates one session.
func (h *compatHarness) addSession(s *compat.Suite) {
	const probe = "session.create"
	s.Probes = append(s.Probes, compat.Probe{
		ID: probe, Stage: 2, Needs: []string{"server.up"}, Budget: 30 * time.Second,
		Run: func(ctx context.Context) error {
			route := "/session?directory=" + url.QueryEscape(h.dir)
			c := h.request(ctx, http.MethodPost, route, map[string]any{}, "")
			h.record(probe, c)
			if c.err == nil && c.status < 400 {
				var out struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(c.body, &out) == nil {
					h.sessionID = out.ID
				}
			}
			return nil
		},
	})
}

// addReads registers the probes that read every endpoint a check judges.
func (h *compatHarness) addReads(s *compat.Suite) {
	reads := []struct{ id, method, route string }{
		{"session.status", http.MethodGet, "/session/status"},
		{"permission.list", http.MethodGet, "/permission"},
		{"agent.list", http.MethodGet, "/agent?directory=" + url.QueryEscape(h.dir)},
		{"providers", http.MethodGet, "/config/providers"},
		{"config", http.MethodGet, "/config?directory=" + url.QueryEscape(h.dir)},
	}
	for _, r := range reads {
		r := r
		s.Probes = append(s.Probes, compat.Probe{
			ID: r.id, Stage: 3, Needs: []string{"server.up"}, Budget: 30 * time.Second,
			Run: func(ctx context.Context) error {
				h.record(r.id, h.request(ctx, r.method, r.route, nil, ""))
				return nil
			},
		})
	}
	// The session-scoped reads need an id; a create that answered none is
	// recorded as evidence so the check reports "could not run" rather than
	// reading a route with an empty id.
	for _, r := range []struct{ id, route string }{
		{"session.get", "/session/"},
		{"session.message", "/session/"},
	} {
		r := r
		s.Probes = append(s.Probes, compat.Probe{
			ID: r.id, Stage: 3, Needs: []string{"session.create"}, Budget: 30 * time.Second,
			Run: func(ctx context.Context) error {
				if h.sessionID == "" {
					h.record(r.id, opencodeCapture{
						method: http.MethodGet, route: r.route + "<id>",
						err: errors.New("the session create returned no id to read"),
					})
					return nil
				}
				route := r.route + url.PathEscape(h.sessionID)
				if r.id == "session.message" {
					route += "/message"
				}
				h.record(r.id, h.request(ctx, http.MethodGet, route, nil, ""))
				return nil
			},
		})
	}
	s.Probes = append(s.Probes, compat.Probe{
		ID: "event.frame", Stage: 3, Needs: []string{"server.up"}, Budget: compatEventWindow + 5*time.Second,
		Run: func(ctx context.Context) error {
			ectx, cancel := context.WithTimeout(ctx, compatEventWindow)
			defer cancel()
			h.record("event.frame", h.readEvent(ectx))
			return nil
		},
	})
}

// addChecks registers every check this build implements, one per opencode
// catalogue row.
func (h *compatHarness) addChecks(s *compat.Suite) {
	s.Checks = append(s.Checks,
		compat.Check{ID: "O-SESSION", Probes: []string{"session.create", "session.get"}, Eval: func() compat.Verdict {
			return firstNotPassed(h.judgeOne("session.create", shapeSession), h.judgeOne("session.get", shapeSession))
		}},
		compat.Check{ID: "O-STATUS", Probes: []string{"session.status"}, Eval: func() compat.Verdict {
			return h.judgeStatus("session.status")
		}},
		compat.Check{ID: "O-MESSAGE", Probes: []string{"session.message"}, Eval: func() compat.Verdict {
			return h.judgeOne("session.message", shapeMessageList)
		}},
		compat.Check{ID: "O-PERMISSION", Probes: []string{"permission.list"}, Eval: func() compat.Verdict {
			return h.judgeOne("permission.list", shapePermissionList)
		}},
		compat.Check{ID: "O-AGENT", Probes: []string{"agent.list"}, Eval: func() compat.Verdict {
			return h.judgeOne("agent.list", shapeAgentList)
		}},
		compat.Check{ID: "O-CONFIG", Probes: []string{"providers", "config"}, Eval: func() compat.Verdict {
			return firstNotPassed(h.judgeOne("providers", shapeProviders), h.judgeOne("config", shapeConfig))
		}},
		compat.Check{ID: "O-EVENT", Probes: []string{"event.frame"}, Eval: func() compat.Verdict {
			return h.judgeEvent("event.frame")
		}},
		compat.Check{ID: "O-SESSIONCONFIG", Probes: []string{"static.config"}, Eval: func() compat.Verdict {
			return h.judgeSessionConfig()
		}},
	)
}

// judgeOne decodes one capture and holds it to a pinned shape.
func (h *compatHarness) judgeOne(name string, want shapeNode) compat.Verdict {
	c, ok := h.caps[name]
	if !ok {
		return compat.Errored("no evidence was recorded for " + name)
	}
	if c.err != nil {
		return compat.Errored(c.label() + ": " + c.err.Error())
	}
	if c.status >= 400 {
		return compat.Failed(fmt.Sprintf("%s answered %d", c.label(), c.status))
	}
	v, err := decodeShapeJSON(c.body)
	if err != nil {
		return compat.Failed(c.label() + ": the body is not JSON: " + err.Error())
	}
	if d := validateShape(want, v, ""); d != nil {
		return compat.Failed(c.label() + ": " + d.String())
	}
	return compat.Passed(c.label() + ": the shape is unchanged")
}

// judgeStatus holds GET /session/status's map to the status shape, one value at
// a time. A map with no entries is a pass: the shape of a value cannot be read
// from an empty map, and an idle session is simply absent.
func (h *compatHarness) judgeStatus(name string) compat.Verdict {
	c, ok := h.caps[name]
	if !ok {
		return compat.Errored("no evidence was recorded for " + name)
	}
	if c.err != nil {
		return compat.Errored(c.label() + ": " + c.err.Error())
	}
	if c.status >= 400 {
		return compat.Failed(fmt.Sprintf("%s answered %d", c.label(), c.status))
	}
	v, err := decodeShapeJSON(c.body)
	if err != nil {
		return compat.Failed(c.label() + ": the body is not JSON: " + err.Error())
	}
	m, ok := v.(map[string]any)
	if !ok {
		return compat.Failed(c.label() + ": want object, got " + jsonKind(v))
	}
	for _, id := range sortedKeys(m) {
		if d := validateShape(shapeStatus, m[id], "["+id+"]"); d != nil {
			return compat.Failed(c.label() + ": " + d.String())
		}
	}
	return compat.Passed(c.label() + ": the shape is unchanged")
}

// judgeEvent holds the event stream to its frame shape. Nothing arriving in the
// window is a pass — the stream is not a poll — but a frame that arrives with
// the wrong shape is a failure.
func (h *compatHarness) judgeEvent(name string) compat.Verdict {
	c, ok := h.caps[name]
	if !ok {
		return compat.Errored("no evidence was recorded for " + name)
	}
	if c.err != nil {
		return compat.Errored(c.label() + ": " + c.err.Error())
	}
	if c.status >= 400 {
		return compat.Failed(fmt.Sprintf("%s answered %d", c.label(), c.status))
	}
	if c.noFrame {
		return compat.Passed(c.label() + ": no event arrived within the window")
	}
	if !strings.Contains(c.contentType, "text/event-stream") {
		return compat.Failed(c.label() + ": answered " + c.contentType + ", not an event stream")
	}
	v, err := decodeShapeJSON(c.body)
	if err != nil {
		return compat.Failed(c.label() + ": the frame is not JSON: " + err.Error())
	}
	if d := validateShape(shapeEvent, v, ""); d != nil {
		return compat.Failed(c.label() + ": " + d.String())
	}
	return compat.Passed(c.label() + ": the frame shape is unchanged")
}

// judgeSessionConfig asserts what this driver writes for a session: the
// configuration file it puts under the session's own XDG_CONFIG_HOME, and the
// argv a bypass serve command carries. It reads the file back from disk and
// builds the command through the driver's own code, so it cannot disagree with
// what a session would actually get.
func (h *compatHarness) judgeSessionConfig() compat.Verdict {
	if h.configErr != nil {
		return compat.Errored("the session configuration could not be written: " + h.configErr.Error())
	}
	var cfg map[string]any
	if err := json.Unmarshal(h.configJSON, &cfg); err != nil {
		return compat.Failed("the written session configuration is not JSON: " + err.Error())
	}
	for _, key := range []string{"$schema", "permission", "agent", "instructions", "mcp"} {
		if _, ok := cfg[key]; !ok {
			return compat.Failed("the written session configuration has no " + key + " entry")
		}
	}
	perm, ok := cfg["permission"].(map[string]any)
	if !ok {
		return compat.Failed("the written session configuration's permission is not an object")
	}
	for _, k := range []string{"edit", "bash", "webfetch"} {
		if perm[k] != "allow" {
			return compat.Failed("the written permission does not allow " + k)
		}
	}
	if _, ok := perm["external_directory"]; !ok {
		return compat.Failed("the written permission carries no external_directory rules")
	}
	if !containsArg(h.serveArgs, pureFlag) {
		return compat.Failed("the serve command does not carry " + pureFlag)
	}
	if containsArg(h.serveArgs, "--mdns") {
		return compat.Failed("the serve command carries --mdns")
	}
	return compat.Passed("the session configuration and the serve command carry what the driver writes")
}

// firstNotPassed returns the first verdict that did not pass, or the last one
// when all passed. It lets a check that reads two captures report the first
// thing wrong rather than the second.
func firstNotPassed(vs ...compat.Verdict) compat.Verdict {
	for _, v := range vs {
		if !v.Pass {
			return v
		}
	}
	return vs[len(vs)-1]
}

// sortedKeys returns a map's keys in order, so a report names the same value
// every run.
func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// containsArg reports whether args holds want.
func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// compatUsagef builds the error for an invocation that cannot be run. It is a
// plain error on purpose: the caller prints it and exits 2, and no other
// package needs to tell it apart from a runtime failure.
func compatUsagef(format string, a ...any) error {
	return fmt.Errorf(format, a...)
}

// trimLine returns the first non-empty line of s, trimmed.
func trimLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return ""
}
