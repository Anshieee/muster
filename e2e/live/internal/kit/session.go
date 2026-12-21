package kit

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"
)

// The session-shaped wire types the lifecycle cases read. As with the other
// wire types, they are the harness's own copy of docs/api.md.
type (
	// Usage is a session's token and cost account.
	Usage struct {
		Input      int64    `json:"input"`
		Output     int64    `json:"output"`
		CacheRead  int64    `json:"cacheRead"`
		CacheWrite int64    `json:"cacheWrite"`
		Reasoning  int64    `json:"reasoning"`
		Cost       *float64 `json:"cost"`
		Credential string   `json:"credential"`
		Model      string   `json:"model"`
		Provider   string   `json:"provider"`
		Source     string   `json:"source"`
		AsOf       string   `json:"asOf"`
	}

	// State is a session's reported status.
	State struct {
		Status         string `json:"status"`
		Prompt         string `json:"prompt"`
		Usage          Usage  `json:"usage"`
		PermissionMode string `json:"permissionMode"`
	}

	// Conversation is what the driver knows about the session's conversation.
	Conversation struct {
		Known  bool   `json:"known"`
		ID     string `json:"id"`
		Source string `json:"source"`
	}

	// Session is the service's session object.
	Session struct {
		Machine      MachineID         `json:"machine"`
		ID           string            `json:"id"`
		Name         string            `json:"name"`
		Runtime      RuntimeID         `json:"runtime"`
		Cwd          string            `json:"cwd"`
		StartedAt    string            `json:"startedAt"`
		Labels       map[string]string `json:"labels"`
		Conversation Conversation      `json:"conversation"`
		State        State             `json:"state"`
	}

	// SessionList is `GET /v1/sessions`.
	SessionList struct {
		Items []Session `json:"items"`
		Next  string    `json:"next"`
	}

	// Turn is one assistant turn.
	Turn struct {
		At   string `json:"at"`
		Text string `json:"text"`
	}

	// Turns is `GET …/turns`.
	Turns struct {
		Turns []Turn `json:"turns"`
		Next  string `json:"next"`
	}

	// Delivery names how an input was routed.
	Delivery struct {
		Route string `json:"route"`
	}

	// Receipt is the answer to `POST …/input`.
	Receipt struct {
		Outcome  string   `json:"outcome"`
		Reason   string   `json:"reason"`
		Delivery Delivery `json:"delivery"`
	}
)

// UsageKnown reports whether a usage reading carries anything at all. A zero
// reading is "not reported", not "none spent": a session that has not run yet
// and one whose runtime cannot account look the same.
func UsageKnown(u Usage) bool {
	return u.Input != 0 || u.Output != 0 || u.CacheRead != 0 || u.CacheWrite != 0 ||
		u.Reasoning != 0 || u.Cost != nil || u.Model != "" || u.Provider != "" || u.Source != ""
}

// SubUsage returns the usage a session spent between two readings, or nil when
// either reading is unknown. An unknown delta must never read as zero.
func SubUsage(before, after Usage) *Usage {
	if !UsageKnown(before) || !UsageKnown(after) {
		return nil
	}
	return &Usage{
		Input:      after.Input - before.Input,
		Output:     after.Output - before.Output,
		CacheRead:  after.CacheRead - before.CacheRead,
		CacheWrite: after.CacheWrite - before.CacheWrite,
		Reasoning:  after.Reasoning - before.Reasoning,
		Model:      after.Model,
		Provider:   after.Provider,
		Source:     after.Source,
	}
}

// CreateOpts is what a lifecycle case passes to Create. Only Cell is required;
// the rest is filled from config by the caller.
type CreateOpts struct {
	Cell      Cell
	Case      string
	Attempt   int
	Cwd       string
	Model     string
	Prompt    string
	AgentSpec map[string]any
	Labels    map[string]string
	TrustCwd  bool
	// Posture asks the service to lower an attendance posture on the session
	// (the `posture` object of the create body). Nil omits it: a lifecycle
	// cell does not need a posture, FX1's unattended session does.
	Posture map[string]any
	// Resume names a conversation to continue; mutually exclusive with a new
	// conversation id, which this harness never sends.
	Resume string
	// IdempotencyKey overrides the derived one (replay uses the same value).
	IdempotencyKey string
}

// Sessions is the create/get/wait/send/close helper for one entry client. It
// remembers every session it created so teardown can close them, and caps how
// many it holds open per machine.
type Sessions struct {
	Client *Client
	RunID  string

	// MaxPerMachine caps sessions open at once per machine. Zero means 2, the
	// plan's limit; a third create is an error, not a wait.
	MaxPerMachine int

	created map[string]struct{}
	open    map[string]MachineID
}

// NewSessions binds a helper to a client and run id.
func NewSessions(client *Client, runID string) *Sessions {
	return &Sessions{
		Client:  client,
		RunID:   runID,
		created: map[string]struct{}{},
		open:    map[string]MachineID{},
	}
}

// Created returns the ids created so far, for teardown.
func (s *Sessions) Created() []string {
	out := make([]string, 0, len(s.created))
	for id := range s.created {
		out = append(out, id)
	}
	return out
}

// Forget drops a session from the teardown registry (after a confirmed close).
func (s *Sessions) Forget(id string) {
	delete(s.created, id)
	delete(s.open, id)
}

func (s *Sessions) openOn(machine MachineID) int {
	n := 0
	for _, m := range s.open {
		if m == machine {
			n++
		}
	}
	return n
}

func (s *Sessions) maxPerMachine() int {
	if s.MaxPerMachine > 0 {
		return s.MaxPerMachine
	}
	return 2
}

// IdempotencyKey derives the key a create uses when the caller does not supply
// one: it is a function of the run, the case and the attempt, so a replay in
// the same attempt is idempotent.
func (s *Sessions) IdempotencyKey(caseID string, attempt int) string {
	return fmt.Sprintf("e2e-%s-%s-%d", s.RunID, caseID, attempt)
}

// Create starts a session. The response is the session object; a 201 or 200
// is success. The session is registered for teardown, and a third open
// session on one machine is refused before the request is sent.
func (s *Sessions) Create(ctx context.Context, opts CreateOpts) (*Session, error) {
	if s.openOn(opts.Cell.Target) >= s.maxPerMachine() {
		return nil, fmt.Errorf("already %d sessions open on %s", s.maxPerMachine(), opts.Cell.Target)
	}
	body := map[string]any{
		"runtime": string(opts.Cell.Runtime),
	}
	if opts.Cwd != "" {
		body["cwd"] = opts.Cwd
	}
	if opts.Model != "" {
		body["model"] = opts.Model
	}
	if opts.Prompt != "" {
		body["prompt"] = opts.Prompt
	}
	if opts.TrustCwd {
		body["trustCwd"] = true
	}
	if opts.Resume != "" {
		body["resume"] = opts.Resume
	}
	if opts.AgentSpec != nil {
		body["agentSpec"] = opts.AgentSpec
	}
	if opts.Posture != nil {
		body["posture"] = opts.Posture
	}
	labels := map[string]string{"e2e-run": s.RunID}
	if opts.Case != "" {
		labels["e2e-case"] = opts.Case
	}
	for k, v := range opts.Labels {
		labels[k] = v
	}
	body["labels"] = labels

	key := opts.IdempotencyKey
	if key == "" {
		key = s.IdempotencyKey(opts.Case, opts.Attempt)
	}
	resp, err := s.Client.Do(ctx, "POST", sessionsPath(opts.Cell.Target),
		body, map[string]string{"Idempotency-Key": key})
	if err != nil {
		return nil, err
	}
	if resp.Status != 201 && resp.Status != 200 {
		// A StatusError, not a formatted string: a caller must be able to tell
		// a 403 (grant), a 400 (credential) and a 501 (unsupported posture)
		// apart to decide whether to skip with the service's own reason.
		return nil, resp.AsStatusError()
	}
	var sess Session
	if err := resp.Decode(&sess); err != nil {
		return nil, err
	}
	s.created[sess.ID] = struct{}{}
	s.open[sess.ID] = opts.Cell.Target
	return &sess, nil
}

// Get reads a session.
func (s *Sessions) Get(ctx context.Context, machine MachineID, id string) (*Session, error) {
	resp, err := s.Client.Get(ctx, sessionPath(machine, id))
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200); err != nil {
		return nil, err
	}
	var sess Session
	if err := resp.Decode(&sess); err != nil {
		return nil, err
	}
	return &sess, nil
}

// WaitState polls the session until pred is true or the timeout elapses,
// returning the last session and the last error. A `dead` status is returned
// at once: waiting longer cannot revive it.
func (s *Sessions) WaitState(ctx context.Context, machine MachineID, id string, pred func(State) bool, timeout time.Duration) (*Session, error) {
	deadline := time.Now().Add(timeout)
	var last *Session
	var lastErr error
	for {
		sess, err := s.Get(ctx, machine, id)
		if err != nil {
			lastErr = err
		} else {
			last = sess
			if pred(sess.State) {
				return sess, nil
			}
			if sess.State.Status == "dead" {
				return sess, fmt.Errorf("session is dead: %s", sess.State.Prompt)
			}
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return last, lastErr
			}
			if last != nil {
				return last, fmt.Errorf("timeout waiting for state: last status %q (%s)", last.State.Status, last.State.Prompt)
			}
			return nil, fmt.Errorf("timeout waiting for state: no reply read")
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Send delivers text and returns the receipt.
func (s *Sessions) Send(ctx context.Context, machine MachineID, id, text string) (*Receipt, error) {
	resp, err := s.Client.Post(ctx, sessionPath(machine, id)+"/input", map[string]any{"text": text})
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200, 202); err != nil {
		return nil, err
	}
	var r Receipt
	if err := resp.Decode(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Turns reads assistant turns after `since` (a cursor), oldest first.
func (s *Sessions) Turns(ctx context.Context, machine MachineID, id, since string) (*Turns, error) {
	u := sessionPath(machine, id) + "/turns"
	if since != "" {
		u += "?since=" + url.QueryEscape(since)
	}
	resp, err := s.Client.Get(ctx, u)
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200); err != nil {
		return nil, err
	}
	var t Turns
	if err := resp.Decode(&t); err != nil {
		return nil, err
	}
	return &t, nil
}

// Record reads the session's record (the raw, runtime-specific transcript).
func (s *Sessions) Record(ctx context.Context, machine MachineID, id string) ([]byte, error) {
	resp, err := s.Client.Get(ctx, sessionPath(machine, id)+"/record")
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200); err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Close deletes a session. A 404 is success: it is already gone. A confirmed
// close removes it from the teardown registry.
func (s *Sessions) Close(ctx context.Context, machine MachineID, id string) error {
	resp, err := s.Client.Delete(ctx, sessionPath(machine, id))
	if err != nil {
		return err
	}
	if resp.Status == 404 || resp.OK() {
		s.Forget(id)
		return nil
	}
	return resp.Expect(204, 200, 202)
}

// SweepResult counts teardown's work.
type SweepResult struct {
	Closed int
	Left   int // another run's sessions, too young to touch
	Failed []string
}

// ListFleet reads GET /v1/sessions?scope=fleet.
func (s *Sessions) ListFleet(ctx context.Context) (*SessionList, error) {
	resp, err := s.Client.Get(ctx, "/v1/sessions?scope=fleet")
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200); err != nil {
		return nil, err
	}
	var list SessionList
	if err := resp.Decode(&list); err != nil {
		return nil, err
	}
	return &list, nil
}

// Sweep closes this run's leftover sessions across the fleet, and another
// run's that are older than age. A session whose age cannot be told is
// reported and left, never guessed at. A close that failed is collected in
// Failed rather than returned, so a cleanup failure can be judged as a case.
func (s *Sessions) Sweep(ctx context.Context, runID string, age time.Duration, now time.Time) (SweepResult, error) {
	list, err := s.ListFleet(ctx)
	if err != nil {
		return SweepResult{}, err
	}
	var res SweepResult
	for _, sess := range list.Items {
		stamp, ours := sess.Labels["e2e-run"]
		if !ours {
			continue
		}
		if stamp != runID {
			at := runStampTime(stamp)
			if at.IsZero() {
				if t, err := time.Parse(time.RFC3339Nano, sess.StartedAt); err == nil {
					at = t
				}
			}
			if at.IsZero() || now.Sub(at) < age {
				res.Left++
				continue
			}
		}
		if err := s.Close(ctx, sess.Machine, sess.ID); err != nil {
			res.Failed = append(res.Failed, sess.ID+": "+err.Error())
			continue
		}
		res.Closed++
	}
	return res, nil
}

// runStampTime reads the UTC timestamp a run id starts with.
func runStampTime(stamp string) time.Time {
	head, _, _ := strings.Cut(stamp, "-")
	t, err := time.ParseInLocation("20060102T150405Z", head, time.UTC)
	if err != nil {
		return time.Time{}
	}
	return t
}

// sessionsPath is the collection path for a machine, or the fleet path when
// machine is empty.
func sessionsPath(machine MachineID) string {
	if machine == "" {
		return "/v1/sessions"
	}
	return "/v1/machines/" + url.PathEscape(string(machine)) + "/sessions"
}

func sessionPath(machine MachineID, id string) string {
	return path.Join(sessionsPath(machine), url.PathEscape(id))
}

// TurnsFor is the text of assistant turns whose `at` is after a wall-clock
// instant, for a runtime whose cursor cannot be trusted. It is a fallback for
// AwaitReply.
func TurnsFor(t *Turns, after time.Time) []string {
	var out []string
	for _, turn := range t.Turns {
		at, err := time.Parse(time.RFC3339Nano, turn.At)
		if err != nil || at.After(after) {
			out = append(out, turn.Text)
		}
	}
	return out
}

// ReplyContains reports whether any turn holds text.
func ReplyContains(t *Turns, text string) bool {
	for _, turn := range t.Turns {
		if strings.Contains(turn.Text, text) {
			return true
		}
	}
	return false
}
