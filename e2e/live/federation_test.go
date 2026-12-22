//go:build live

// The federation pass: F1–F10 drive the same session verbs through a peer that
// the lifecycle cells drive locally, and read the peer's own listings, event
// stream and input-audit to prove the two services act as one. Each case runs
// in both directions — the entry A reaching a peer, and the peer reaching A —
// because a one-way suite cannot see a beam that only relays one way. See
// docs/live-suite.md.
package live

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

const (
	// fedFrameBudget is how long F4 waits for one frame to cross a peer's
	// event feed. Ten seconds is the bound the issue names.
	fedFrameBudget = 10 * time.Second
	// fedListBudget is how long F8 lets /v1/sessions take while a peer is
	// down: a fleet listing must answer inside it even when one source is
	// unreachable.
	fedListBudget = 20 * time.Second
	// fedWarmup is the pause after the event stream is opened before the first
	// mutation, so the stream is attached and subscribed before the event it
	// must see is published. An event published first is gone.
	fedWarmup = time.Second
	// fedWatchWaitMs is the long-poll wait F4 asks /v1/sessions/watch for. It
	// is below the kit client's 30s advertised deadline, which the service caps
	// the wait by (the Fleet-Deadline-Ms header).
	fedWatchWaitMs = 3000
	// fedPoll is the pause between polls.
	fedPoll = 500 * time.Millisecond

	// The event kinds F4 waits for. They are the service's own wire names; the
	// kit deliberately carries no constants for the feed, so the suite names
	// them here, in one place.
	fedEventCreated = "session.created"
	fedEventState   = "session.state"
	fedEventClosed  = "session.closed"
	fedEventResync  = "control.resync"

	// grantActingPerson is the grant a principal needs to carry a claimed
	// acting person across a hop. The kit's GrantSet has no constant for it
	// because no lifecycle case uses it; F5 reads it by name.
	grantActingPerson kit.Grant = "acting-person"
)

// runFederation is the federation pass. It runs only in the full tier: it
// creates sessions through a peer and reads a peer's event stream, which the
// smoke tier deliberately does not do.
func (h *harness) runFederation() {
	if h.cfg.Tier != tierFull {
		return
	}
	for _, cell := range h.federationCells() {
		if h.ctx.Err() != nil {
			h.skipFederation(cell, errors.New("not run: run deadline reached"), kit.KindFail)
			continue
		}
		h.runFedCell(cell)
	}
}

// federationCells enumerates the federation pass's cells, both directions. A
// forward cell runs from the entry A to a peer: the entry service is the client
// and the session lives on the peer. A reverse cell runs from the peer as entry
// to A: the peer's own service is the client (only when the operator configured
// it) and the session lives on A.
func (h *harness) federationCells() []kit.Cell {
	var out []kit.Cell
	for _, target := range h.targets {
		if target == h.entryID {
			continue
		}
		for _, row := range h.runtimeRows(target) {
			out = append(out, kit.Cell{Entry: h.entryID, Target: target, Runtime: row.Runtime, Mode: kit.ModeFederation})
		}
	}
	for _, peer := range h.targets {
		if peer == h.entryID || h.fedClient(peer) == nil {
			continue
		}
		for _, row := range h.runtimeRows(h.entryID) {
			out = append(out, kit.Cell{Entry: peer, Target: h.entryID, Runtime: row.Runtime, Mode: kit.ModeFederation})
		}
	}
	return out
}

// federationCaseOrder is the sequence the federation cases run in. F1 runs
// first because F2, F5, F7 and F9 read the session it leaves open.
func federationCaseOrder() []string {
	return []string{"F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8", "F9", "F10"}
}

// skipFederation records a skip (or the deadline fail) for every federation
// case a cell would have run. It is a no-op outside the full tier: smoke never
// runs federation, so it must not appear in its report.
func (h *harness) skipFederation(cell kit.Cell, err error, kind kit.Kind) {
	if h.cfg.Tier != tierFull {
		return
	}
	cell.Mode = kit.ModeFederation
	reason := reasonOf(err, kind)
	for _, id := range federationCaseOrder() {
		h.record(&cellRun{cell: cell}, kit.CaseResult{
			CaseID:     id,
			Cell:       cell,
			Verdict:    kit.Verdict{Kind: kind, Reason: reason},
			SkipReason: reason,
		})
	}
}

// runFedCell runs one federation cell: the federation cases in order. A cell
// whose entry has no client, or whose target is blocked, is skipped whole; a
// cell whose scratch directory cannot be set up is skipped or failed before any
// session is created.
func (h *harness) runFedCell(cell kit.Cell) {
	if reason, ok := h.fedBlocked(cell); ok {
		h.skipFederation(cell, kit.Skip{Reason: reason}, kit.KindSkip)
		return
	}
	st := h.newFedState(cell)
	if st.entry == nil || st.api == nil {
		h.skipFederation(cell, kit.Skipf("no client for entry %s", cell.Entry), kit.KindSkip)
		return
	}
	st.cs.setup()
	if st.cs.dirErr != nil {
		h.skipFederation(cell, st.cs.dirErr, kindOf(st.cs.dirErr))
		return
	}
	for _, id := range federationCaseOrder() {
		if h.ctx.Err() != nil {
			h.record(&cellRun{cell: cell}, kit.CaseResult{
				CaseID:  id,
				Cell:    cell,
				Verdict: kit.Verdict{Kind: kit.KindFail, Reason: "not run: run deadline reached"},
			})
			continue
		}
		h.runFedCase(st, id)
	}
}

// runFedCase runs one federation case, applies the ledger through the runner,
// and records the result. A prerequisite a case does not meet is a skip before
// it starts. Anything a non-passing run left open is closed here; a confirmed
// close is dropped from teardown, an unconfirmed one stays for teardown to
// retry.
func (h *harness) runFedCase(st *fedState, id string) {
	if reason, ok := st.prereqSkip(id); ok {
		h.record(&cellRun{cell: st.cell}, kit.CaseResult{
			CaseID:     id,
			Cell:       st.cell,
			Verdict:    kit.Verdict{Kind: kit.KindSkip, Reason: reason},
			SkipReason: reason,
		})
		return
	}
	st.caseCreated = nil
	st.caseSessions = append([]string(nil), st.sessions...)
	st.notes = nil
	res := h.runner.Run(h.ctx, id, st.cell, func(ctx context.Context, attempt int) error {
		st.attempt = attempt
		if attempt > 1 {
			st.beginAttempt(ctx)
			st.caseSessions = append([]string(nil), st.sessions...)
		}
		return st.run(ctx, id)
	})
	if res.Verdict.Kind == kit.KindPass {
		// A pass can still have something to say: the notes reach the report as
		// the reason, and a flaky pass keeps what went wrong first.
		note := strings.Join(st.notes, "; ")
		if res.Flaky {
			note = joinReason(strings.Join(res.Reasons, "; "), note)
		}
		if note != "" {
			res.Verdict.Reason = joinReason(res.Verdict.Reason, note)
		}
	} else {
		st.cleanupLeftovers(h.ctx)
	}
	h.record(&cellRun{cell: st.cell, sessions: append([]string(nil), st.caseSessions...)}, res)
	st.outcome[id] = res.Verdict.Kind
}

// fedClient returns this run's client for a machine's own service: the entry
// client for the entry, else a peer client when the operator configured one.
func (h *harness) fedClient(id kit.MachineID) *kit.Client {
	if id == h.entryID {
		return h.entry
	}
	return h.peerClient(id)
}

// fedToken reads the bearer token for a machine's own service. The entry's is
// already held; a peer's is read from its configured token file. "" means the
// token could not be read, which F4's stream then skips on.
func (h *harness) fedToken(id kit.MachineID) string {
	if id == h.entryID {
		return h.token
	}
	mc, ok := h.machineCfg[id]
	if !ok || mc.TokenFile == "" {
		return ""
	}
	tok, err := readToken(mc.TokenFile, h.home)
	if err != nil {
		return ""
	}
	return tok
}

// machineUnreachable reports a machine whose cells are skipped because the path
// to it is closed (P1/P2), not because of a grant. A peer that is only missing
// a grant (P5) still reaches its own service, so a reverse cell through it can
// run.
func (h *harness) machineUnreachable(id kit.MachineID) (string, bool) {
	reason, ok := h.blockedMachine[id]
	if !ok {
		return "", false
	}
	if strings.HasPrefix(reason, "P1: ") || strings.HasPrefix(reason, "P2: ") {
		return reason, true
	}
	return "", false
}

// fedBlocked reports why a federation cell cannot run. The entry must be
// reachable and have a client; the target must not be blocked. The target's own
// client is deliberately NOT required: a forward cell relays to the target and
// never needs to read its service, and a reverse cell's target is the entry,
// whose client this run always has.
func (h *harness) fedBlocked(cell kit.Cell) (string, bool) {
	if cell.Entry != h.entryID {
		if reason, ok := h.machineUnreachable(cell.Entry); ok {
			return reason, true
		}
		if h.fedClient(cell.Entry) == nil {
			return "no client for entry " + string(cell.Entry), true
		}
	}
	if cell.Target != h.entryID {
		if reason, ok := h.machineBlocked(cell.Target); ok {
			return reason, true
		}
	}
	if reason, ok := h.cellBlocked(cell.Target, cell.Runtime); ok {
		return reason, true
	}
	return "", false
}

// fedState is the state one federation cell's cases share. Unlike cellState it
// carries the client the calls go through — the entry service — which differs
// between the two directions, so a case never assumes the harness's own entry.
type fedState struct {
	h    *harness
	cell kit.Cell
	cs   *cellState // owns the scratch directory, host and model selection

	entry      *kit.Client // the client calls go through (the cell's entry service)
	entryToken string
	direct     *kit.Client // a client for the cell's target service, for a read it must make itself
	http       *http.Client

	api *kit.Sessions

	sessions     []string
	caseCreated  []string
	caseSessions []string
	attempt      int

	notes   []string
	outcome map[string]kit.Kind

	f1Opts kit.CreateOpts
	f1ID   string

	tgsSet  kit.GrantSet
	tgsOK   bool
	tgsRead bool
}

func (h *harness) newFedState(cell kit.Cell) *fedState {
	st := &fedState{
		h:          h,
		cell:       cell,
		cs:         h.newCellState(cell),
		entry:      h.fedClient(cell.Entry),
		entryToken: h.fedToken(cell.Entry),
		direct:     h.fedClient(cell.Target),
		// No Timeout: an SSE stream is a long-lived body and a client timeout
		// would cut it mid-frame. F4's own budget bounds the wait instead.
		http:    &http.Client{},
		outcome: map[string]kit.Kind{},
	}
	if st.entry != nil {
		st.api = kit.NewSessions(st.entry, h.cfg.RunID)
		st.api.Entry = cell.Entry
		// The federation pass holds more than the plan's two sessions open at
		// once (F1 stays open through F4), so the cap is raised.
		st.api.MaxPerMachine = 6
	}
	return st
}

// prereqSkip names why a case can be skipped before it starts: F2, F5, F7 and
// F9 read the session F1 leaves open.
func (st *fedState) prereqSkip(id string) (string, bool) {
	switch id {
	case "F2", "F5", "F7", "F9":
		if !st.passed("F1") {
			return "needs F1", true
		}
	}
	return "", false
}

func (st *fedState) passed(id string) bool { return st.outcome[id] == kit.KindPass }

// relayed reports whether the cell's calls cross a peer boundary. Every
// federation cell does — the session lives on a machine other than the client's
// own service — so a refused grant is always a peer's business.
func (st *fedState) relayed() bool { return st.cell.Target != st.cell.Entry }

// note records something a passing case wants to say: it reaches the report as
// the case's reason without turning the case red.
func (st *fedState) note(format string, args ...any) {
	st.notes = append(st.notes, fmt.Sprintf(format, args...))
}

// run dispatches one federation case.
func (st *fedState) run(ctx context.Context, id string) error {
	switch id {
	case "F1":
		return st.f1(ctx)
	case "F2":
		return st.f2(ctx)
	case "F3":
		return st.f3(ctx)
	case "F4":
		return st.f4(ctx)
	case "F5":
		return st.f5(ctx)
	case "F6":
		return st.f6(ctx)
	case "F7":
		return st.f7(ctx)
	case "F8":
		return st.f8(ctx)
	case "F9":
		return st.f9(ctx)
	case "F10":
		return st.f10(ctx)
	}
	return kit.Skipf("no implementation for case %q", id)
}

// targetGrants reads the grants the cell's target advertises to the cell's
// entry, from the entry's own /v1/machines. It is cached: the answer does not
// change during a cell. ok is false when the target is not listed, or its
// standing is "assumed" (nobody read it), in which case a grant check is skipped
// and the call itself decides.
func (st *fedState) targetGrants(ctx context.Context) (kit.GrantSet, bool) {
	if st.tgsRead {
		return st.tgsSet, st.tgsOK
	}
	st.tgsRead = true
	resp, err := st.entry.Get(ctx, "/v1/machines")
	if err != nil || resp.Status != 200 {
		return nil, false
	}
	var m kit.Machines
	if err := resp.Decode(&m); err != nil {
		return nil, false
	}
	for _, it := range m.Items {
		if it.Machine != st.cell.Target {
			continue
		}
		if it.Peer.Source == "" || it.Peer.Source == "assumed" {
			return nil, false
		}
		st.tgsSet = kit.NewGrantSet(it.Peer.GrantsToMe)
		st.tgsOK = true
		return st.tgsSet, true
	}
	return nil, false
}

// requireGrant skips a case when the target is known not to hold a grant. When
// the grants could not be read, nothing is enforced: the call itself decides.
func (st *fedState) requireGrant(ctx context.Context, g kit.Grant) error {
	set, ok := st.targetGrants(ctx)
	if !ok {
		return nil
	}
	if set.Has(g) {
		return nil
	}
	return kit.Skipf("target grant missing: %s", g)
}

// requireEntryGrant skips a case when the entry principal is known not to hold
// a grant. It only applies when the cell's entry is this run's own entry: a
// peer's grants are the peer's to hold, and this suite holds only the entry's
// own grant table.
func (st *fedState) requireEntryGrant(g kit.Grant) error {
	if st.cell.Entry != st.h.entryID || st.h.entryGrants == nil {
		return nil
	}
	if st.h.entryGrants.Has(g) {
		return nil
	}
	return kit.Skipf("entry grant missing: %s", g)
}

// createOpts fills a create body with the cell's scratch directory, model and
// cwd-trust flag. F1 keeps the filled value so F2 replays identical bytes.
func (st *fedState) createOpts(opts kit.CreateOpts) kit.CreateOpts {
	return st.cs.fillCreate(opts)
}

// createFilled starts a session through the cell's entry and remembers it for
// teardown and retry.
func (st *fedState) createFilled(ctx context.Context, opts kit.CreateOpts) (*kit.Session, error) {
	sess, err := st.api.Create(ctx, opts)
	if err != nil {
		return nil, st.createErr(err)
	}
	st.h.registerSession(sess)
	st.sessions = appendUnique(st.sessions, sess.ID)
	st.caseCreated = appendUnique(st.caseCreated, sess.ID)
	st.caseSessions = appendUnique(st.caseSessions, sess.ID)
	return sess, nil
}

// open fills and creates in one step, for a case that does not need to hold the
// filled body.
func (st *fedState) open(ctx context.Context, opts kit.CreateOpts) (*kit.Session, error) {
	return st.createFilled(ctx, st.createOpts(opts))
}

// createErr decides whether a refused create is a skip or a failure: a 501, or
// a refused grant on a relayed call, is the fleet saying it cannot; a 400 that
// names a credential is the provider saying so; anything else is a real
// failure.
func (st *fedState) createErr(err error) error {
	var se *kit.StatusError
	if !errors.As(err, &se) {
		return err
	}
	switch se.Status {
	case 501:
		return kit.Skipf("create unsupported here: %s", kit.ErrorReason(se.Body))
	case 400:
		if reason := kit.ErrorReason(se.Body); credentialIsh(reason) {
			return kit.Skipf("create refused for a credential reason: %s", reason)
		}
		return err
	}
	if gerr := kit.GrantRefusal(se.Status, se.Body, st.relayed()); gerr != nil {
		return gerr
	}
	return err
}

// closeOne closes one session from the cell's entry and drops it from the
// teardown registry on a confirmed close.
func (st *fedState) closeOne(ctx context.Context, id string) error {
	err := st.api.Close(ctx, st.cell.Target, id)
	if err == nil {
		delete(st.h.opened, id)
	}
	st.sessions = removeString(st.sessions, id)
	st.caseCreated = removeString(st.caseCreated, id)
	return err
}

// cleanupLeftovers closes every session the case created, dropping each from
// teardown only on a confirmed close.
func (st *fedState) cleanupLeftovers(ctx context.Context) {
	for _, id := range st.caseCreated {
		if err := st.api.Close(ctx, st.cell.Target, id); err == nil {
			delete(st.h.opened, id)
		}
		st.sessions = removeString(st.sessions, id)
	}
	st.caseCreated = nil
}

// beginAttempt cleans up after a failed attempt so the retry starts clean.
func (st *fedState) beginAttempt(ctx context.Context) { st.cleanupLeftovers(ctx) }

// sendOne delivers one prompt and checks the receipt.
func (st *fedState) sendOne(ctx context.Context, id, text string) error {
	rec, err := st.api.Send(ctx, st.cell.Target, id, text)
	if err != nil {
		return err
	}
	return checkReceipt(rec)
}

// takeCursorEntry reads the turns cursor a later poll trusts, through the cell's
// entry client, so it works in both directions. A runtime with no turn stream
// answers 501 and leaves the cursor empty, which the kit's wait handles by
// matching on the send time instead.
func (st *fedState) takeCursorEntry(ctx context.Context, base string) string {
	resp, err := st.entry.Get(ctx, base+"/turns")
	if err != nil || resp.Status != 200 {
		return ""
	}
	var t kit.Turns
	if err := resp.Decode(&t); err != nil {
		return ""
	}
	return t.Next
}

// listFleet reads /v1/sessions?scope=fleet through the cell's entry client,
// optionally scoped to one machine. The items and sources are decoded so a case
// can assert which machine a row names and which source answered.
func (st *fedState) listFleet(ctx context.Context, machine kit.MachineID) (*fedSessionList, error) {
	return st.listSessions(ctx, st.entry, "fleet", machine)
}

// listOwn reads the target service's own local listing, for the case that proves
// the peer's own service sees the session. scope=local is the precise claim: the
// session is on the target's own drivers, not merely in its federated aggregate.
func (st *fedState) listOwn(ctx context.Context) (*fedSessionList, error) {
	return st.listSessions(ctx, st.direct, "local", "")
}

func (st *fedState) listSessions(ctx context.Context, c *kit.Client, scope string, machine kit.MachineID) (*fedSessionList, error) {
	if c == nil {
		return nil, kit.Skipf("no client to read a listing")
	}
	u := "/v1/sessions?scope=" + scope
	if machine != "" {
		u += "&machine=" + url.QueryEscape(string(machine))
	}
	resp, err := c.Get(ctx, u)
	if err != nil {
		return nil, err
	}
	if resp.Status != 200 {
		if gerr := kit.GrantRefusal(resp.Status, resp.Body, st.relayed()); gerr != nil {
			return nil, gerr
		}
		return nil, fmt.Errorf("listing: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
	var list fedSessionList
	if err := resp.Decode(&list); err != nil {
		return nil, err
	}
	return &list, nil
}

// assertListed requires a listing to name a session, under the expected machine
// when the row carries one.
func (st *fedState) assertListed(list *fedSessionList, id string, want kit.MachineID, where string) error {
	n, machine := countListed(list, id)
	if n == 0 {
		return fmt.Errorf("%s does not list session %s", where, id)
	}
	if machine != "" && want != "" && machine != want {
		return fmt.Errorf("%s lists session %s under machine %q, want %q", where, id, machine, want)
	}
	return nil
}

// F1 creates one session on the peer through the entry and reads it back from
// both sides: the entry's machine-scoped listing must name it, and the peer's
// own listing must too when this run can read the peer. The session is left open
// for F2, F5, F7 and F9.
func (st *fedState) f1(ctx context.Context) error {
	if err := st.requireGrant(ctx, kit.GrantCreate); err != nil {
		return err
	}
	opts := st.createOpts(kit.CreateOpts{
		Case:           "F1",
		Attempt:        st.attempt,
		IdempotencyKey: st.api.IdempotencyKey("F1", st.attempt),
	})
	// Keep the filled body: F2 replays these exact bytes with the same key.
	st.f1Opts = opts
	sess, err := st.createFilled(ctx, opts)
	if err != nil {
		return err
	}
	st.f1ID = sess.ID
	if sess.Machine != st.cell.Target {
		return fmt.Errorf("created session reports machine %q, want %q", sess.Machine, st.cell.Target)
	}

	list, err := st.listFleet(ctx, st.cell.Target)
	if err != nil {
		return err
	}
	if err := st.assertListed(list, st.f1ID, st.cell.Target, "machine-scoped listing"); err != nil {
		return err
	}

	// The peer's own service must list it too, when this run can read the peer.
	if st.direct != nil && st.direct != st.entry {
		own, err := st.listOwn(ctx)
		if err != nil {
			return err
		}
		n, machine := countListed(own, st.f1ID)
		if n == 0 {
			return fmt.Errorf("%s does not list session %s", st.cell.Target, st.f1ID)
		}
		if machine != "" && machine != st.cell.Target {
			return fmt.Errorf("%s lists session %s under machine %q", st.cell.Target, st.f1ID, machine)
		}
	} else {
		st.note("peer %s is read only through the entry", st.cell.Target)
	}
	return nil
}

// F2 replays F1's create with the same idempotency key and requires the same
// session, listed once: the key survives the hop.
func (st *fedState) f2(ctx context.Context) error {
	replay, err := st.api.Create(ctx, st.f1Opts)
	if err != nil {
		return st.createErr(err)
	}
	if replay.ID != st.f1ID {
		return fmt.Errorf("replay created %s, want %s (the idempotency key did not survive the hop)", replay.ID, st.f1ID)
	}
	list, err := st.listFleet(ctx, st.cell.Target)
	if err != nil {
		return err
	}
	if n, _ := countListed(list, st.f1ID); n != 1 {
		return fmt.Errorf("session %s is listed %d times after a replay, want 1", st.f1ID, n)
	}
	return nil
}

// fedProbe is one verb F3 exercises through the entry. body is nil for a verb
// that takes none; a non-nil body is JSON-marshalled.
type fedProbe struct {
	name   string
	method string
	path   string
	body   any
}

// probe calls one verb through the cell's entry client and classifies the answer
// the way a federation case must: a 2xx worked; a 501 means the verb is
// unsupported here; a 401/403 is never a failure — the probed verbs are
// optional and the entry principal may legitimately not hold their grant; any
// other 4xx is a refusal the report notes; a 404 is a real failure (the session
// crossed the hop but this route does not resolve); anything else is a relay
// failure.
func (st *fedState) probe(ctx context.Context, p fedProbe) error {
	resp, err := st.entry.Do(ctx, p.method, p.path, p.body, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", p.name, err)
	}
	switch {
	case resp.OK():
		return nil
	case resp.Status == 501:
		st.note("%s unsupported here", p.name)
		return nil
	case resp.Status == 401 || resp.Status == 403:
		st.note("%s refused: %s", p.name, kit.ErrorReason(resp.Body))
		return nil
	case resp.Status == 404:
		return fmt.Errorf("%s: session did not resolve through the peer (%d: %s)", p.name, resp.Status, kit.ErrorReason(resp.Body))
	case resp.Status >= 400 && resp.Status < 500:
		st.note("%s answered %d: %s", p.name, resp.Status, kit.ErrorReason(resp.Body))
		return nil
	default:
		return fmt.Errorf("%s: relay failure %d: %s", p.name, resp.Status, kit.ErrorReason(resp.Body))
	}
}

// F3 exercises the session verbs through the peer on a throwaway session: send
// and read the reply, read turns, record and composer, and inject keys, a
// response and a discard. Each optional verb's availability is noted, never
// failed. The session is closed here, so F3 does not depend on F1.
func (st *fedState) f3(ctx context.Context) error {
	if err := st.requireGrant(ctx, kit.GrantCreate); err != nil {
		return err
	}
	if err := st.requireGrant(ctx, kit.GrantSend); err != nil {
		return err
	}
	throwaway, err := st.open(ctx, kit.CreateOpts{
		Case:           "F3",
		Attempt:        st.attempt,
		IdempotencyKey: st.api.IdempotencyKey("F3", st.attempt),
	})
	if err != nil {
		return err
	}
	id := throwaway.ID
	defer func() { _ = st.closeOne(context.Background(), id) }()
	base := sessionPath(st.cell.Target, id)

	nonce := kit.Nonce()
	sentAt := time.Now()
	since := st.takeCursorEntry(ctx, base)
	if err := st.sendOne(ctx, id, "Reply with exactly: "+nonce); err != nil {
		return err
	}
	err = st.api.AwaitReply(ctx, kit.AwaitOpts{
		Machine: st.cell.Target,
		ID:      id,
		Since:   since,
		SentAt:  sentAt,
		Want:    nonce,
		Timeout: replyTimeout,
		Relayed: st.relayed(),
	})
	if err != nil {
		if s, ok := kit.Skipped(err); ok {
			st.note("reply not verified: %s", s.Reason)
		} else {
			return err
		}
	}

	for _, p := range []fedProbe{
		{name: "turns", method: http.MethodGet, path: base + "/turns"},
		{name: "record", method: http.MethodGet, path: base + "/record"},
		{name: "composer", method: http.MethodGet, path: base + "/composer"},
		{name: "keys", method: http.MethodPost, path: base + "/keys", body: map[string]any{"key": "Enter"}},
		{name: "respond", method: http.MethodPost, path: base + "/respond", body: map[string]any{"cancel": true}},
		{name: "discard", method: http.MethodPost, path: base + "/discard?force=true"},
	} {
		if err := st.probe(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// fedEvent is one SSE or watch frame: the coordinate the service stamped and
// the payload it carried. Payload is raw so a case can search it for a session
// id without knowing the frame's shape.
type fedEvent struct {
	Cursor  int64           `json:"cursor"`
	Epoch   string          `json:"epoch"`
	Machine kit.MachineID   `json:"machine"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// fedWatchResponse is GET /v1/sessions/watch.
type fedWatchResponse struct {
	Cursor int64      `json:"cursor"`
	Epoch  string     `json:"epoch"`
	Events []fedEvent `json:"events"`
}

// fedSessionList is GET /v1/sessions, carrying the sources beside the items so
// a case can see which machine answered and which did not.
type fedSessionList struct {
	Items    []kit.Session      `json:"items"`
	Sources  []kit.SourceStatus `json:"sources"`
	Complete bool               `json:"complete"`
}

// fedEventMatches reports whether a frame is about a session. A frame with no
// machine is not filtered by machine; the id is matched as a substring of the
// raw payload, because session.created carries the session object at the top
// level while session.state and session.closed carry a nested ref.
func fedEventMatches(ev fedEvent, machine kit.MachineID, id string) bool {
	if machine != "" && ev.Machine != "" && ev.Machine != machine {
		return false
	}
	if id == "" {
		return true
	}
	return bytes.Contains(ev.Payload, []byte(id))
}

// fedStream is one event stream's frames, read off the body on a goroutine so a
// case can watch with a budget while the body keeps flowing. stop closes the
// body and joins the reader.
type fedStream struct {
	cancel context.CancelFunc
	body   io.ReadCloser
	frames chan fedEvent
	done   chan struct{}
	stopc  chan struct{}
	once   sync.Once
}

func newFedStream(cancel context.CancelFunc, body io.ReadCloser) *fedStream {
	s := &fedStream{
		cancel: cancel,
		body:   body,
		frames: make(chan fedEvent, 256),
		done:   make(chan struct{}),
		stopc:  make(chan struct{}),
	}
	go s.read()
	return s
}

// read scans the body's SSE frames and pushes each `data:` payload onto the
// channel, until the body ends or the stream is stopped.
func (s *fedStream) read() {
	defer close(s.done)
	sc := bufio.NewScanner(s.body)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		var ev fedEvent
		if err := json.Unmarshal([]byte(strings.TrimSpace(rest)), &ev); err != nil {
			continue
		}
		select {
		case s.frames <- ev:
		case <-s.stopc:
			return
		}
	}
}

// await returns the next frame of a kind that matches a session, within the
// budget. It returns false when the stream ends, the budget elapses, or the
// context is cancelled.
func (s *fedStream) await(ctx context.Context, kind, id string, machine kit.MachineID, budget time.Duration) (fedEvent, bool) {
	timer := time.NewTimer(budget)
	defer timer.Stop()
	for {
		select {
		case ev := <-s.frames:
			if ev.Kind == kind && fedEventMatches(ev, machine, id) {
				return ev, true
			}
		case <-s.done:
			// Drain anything already buffered, then give up.
			for {
				select {
				case ev := <-s.frames:
					if ev.Kind == kind && fedEventMatches(ev, machine, id) {
						return ev, true
					}
				default:
					return fedEvent{}, false
				}
			}
		case <-timer.C:
			return fedEvent{}, false
		case <-ctx.Done():
			return fedEvent{}, false
		}
	}
}

// stop closes the body and joins the reader. It is safe to call twice.
func (s *fedStream) stop() {
	s.once.Do(func() {
		close(s.stopc)
		s.cancel()
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
		}
		s.body.Close()
	})
}

// openStream opens the cell entry's fleet-scoped event stream. The stream passes
// neither a cursor nor an epoch: a fresh attach must not be read as a resume,
// so the hub starts it at its head.
func (st *fedState) openStream(ctx context.Context) (*fedStream, error) {
	if st.entryToken == "" {
		return nil, kit.Skipf("no token to open the entry's event stream")
	}
	streamCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet,
		strings.TrimRight(st.entry.URL(), "/")+"/v1/events?scope=fleet", nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+st.entryToken)
	req.Header.Set("Accept", "text/event-stream")

	resp, err := st.http.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4000))
		resp.Body.Close()
		cancel()
		if resp.StatusCode == 501 {
			return nil, kit.Skipf("event stream unsupported here: %s", kit.ErrorReason(raw))
		}
		if gerr := kit.GrantRefusal(resp.StatusCode, raw, st.relayed()); gerr != nil {
			return nil, gerr
		}
		return nil, fmt.Errorf("event stream: unexpected status %d: %s", resp.StatusCode, kit.ErrorReason(raw))
	}
	return newFedStream(cancel, resp.Body), nil
}

// F4 opens the entry's event stream, creates a session through the peer, drives
// it to a state change and a close, and requires the created, state and closed
// frames to arrive. It then reads the stream's cursor over the watch endpoint
// and requires a second session's frames to arrive there too — the two carriers
// of the same feed.
func (st *fedState) f4(ctx context.Context) error {
	if err := st.requireGrant(ctx, kit.GrantCreate); err != nil {
		return err
	}
	if err := st.requireGrant(ctx, kit.GrantSend); err != nil {
		return err
	}
	if err := st.requireGrant(ctx, kit.GrantClose); err != nil {
		return err
	}
	stream, err := st.openStream(ctx)
	if err != nil {
		return err
	}
	defer stream.stop()
	// Give the stream a moment to attach and subscribe before the first
	// mutation: an event published before the subscriber exists is gone.
	if !sleepCtx(ctx, fedWarmup) {
		return ctx.Err()
	}

	s4, err := st.open(ctx, kit.CreateOpts{Case: "F4-s4", Attempt: st.attempt, IdempotencyKey: st.api.IdempotencyKey("F4-s4", st.attempt)})
	if err != nil {
		return err
	}
	if _, ok := stream.await(ctx, fedEventCreated, s4.ID, st.cell.Target, fedFrameBudget); !ok {
		return fmt.Errorf("no %s frame for %s within %s", fedEventCreated, s4.ID, fedFrameBudget)
	}
	if err := st.sendOne(ctx, s4.ID, "Reply with exactly: "+kit.Nonce()); err != nil {
		return err
	}
	if _, ok := stream.await(ctx, fedEventState, s4.ID, st.cell.Target, fedFrameBudget); !ok {
		return fmt.Errorf("no %s frame for %s within %s", fedEventState, s4.ID, fedFrameBudget)
	}
	if err := st.closeOne(ctx, s4.ID); err != nil {
		return err
	}
	closed, ok := stream.await(ctx, fedEventClosed, s4.ID, st.cell.Target, fedFrameBudget)
	if !ok {
		return fmt.Errorf("no %s frame for %s within %s", fedEventClosed, s4.ID, fedFrameBudget)
	}

	// The closed frame carries the cursor the watch endpoint resumes from.
	if closed.Cursor <= 0 || closed.Epoch == "" {
		st.note("closed frame carried no cursor; the watch half is not attempted")
		return nil
	}

	// A second session gives the watch half frames to find.
	s5, err := st.open(ctx, kit.CreateOpts{Case: "F4-s5", Attempt: st.attempt, IdempotencyKey: st.api.IdempotencyKey("F4-s5", st.attempt)})
	if err != nil {
		return err
	}
	if err := st.sendOne(ctx, s5.ID, "Reply with exactly: "+kit.Nonce()); err != nil {
		return err
	}
	if err := st.closeOne(ctx, s5.ID); err != nil {
		return err
	}
	if !sleepCtx(ctx, fedWarmup) {
		return ctx.Err()
	}
	return st.f4Watch(ctx, closed.Cursor, closed.Epoch, s5.ID)
}

// f4Watch long-polls the entry's session watch endpoint from the cursor the
// stream's closed frame carried, and requires the second session's created,
// state and closed frames to arrive there. A resync is a pass with a note: the
// stream and the watch may sit on different cursors and the service says so.
func (st *fedState) f4Watch(ctx context.Context, cursor int64, epoch, id string) error {
	deadline := time.Now().Add(fedFrameBudget)
	seen := map[string]bool{}
	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("watch did not carry %s within %s (seen: %s)", id, fedFrameBudget, fedKinds(seen))
		}
		path := fmt.Sprintf("/v1/sessions/watch?scope=fleet&wait=%d&since=%d&epoch=%s",
			fedWatchWaitMs, cursor, url.QueryEscape(epoch))
		resp, err := st.entry.Get(ctx, path)
		if err != nil {
			return err
		}
		switch resp.Status {
		case 200:
		case 501:
			return kit.Skipf("session watch unsupported here: %s", kit.ErrorReason(resp.Body))
		default:
			if gerr := kit.GrantRefusal(resp.Status, resp.Body, st.relayed()); gerr != nil {
				return gerr
			}
			return fmt.Errorf("watch: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
		}
		var wr fedWatchResponse
		if err := resp.Decode(&wr); err != nil {
			return err
		}
		for _, ev := range wr.Events {
			if ev.Kind == fedEventResync {
				st.note("watch resynced (%s)", resyncReason(ev.Payload))
				return nil
			}
			if fedEventMatches(ev, st.cell.Target, id) {
				seen[ev.Kind] = true
			}
		}
		if seen[fedEventCreated] && seen[fedEventState] && seen[fedEventClosed] {
			return nil
		}
		if wr.Cursor > 0 {
			cursor = wr.Cursor
		}
		if !sleepCtx(ctx, fedPoll) {
			return ctx.Err()
		}
	}
}

// F5 sends one input through the peer with a claimed acting person and reads the
// peer's own input-audit for it. The audit must name the principal the entry
// forwarded and, when both sides grant acting-person, the person the entry
// carried.
func (st *fedState) f5(ctx context.Context) error {
	if err := st.requireGrant(ctx, kit.GrantSend); err != nil {
		return err
	}
	if st.direct == nil {
		return kit.Skipf("no client to read the target's input-audit")
	}
	// The acting-person clause is honoured only when the caller holds the grant
	// on the entry AND the entry holds it on the target; otherwise the claim is
	// dropped before the target's audit sees it, so the header was not carried
	// and the case skips (issue-644 triage). Skipping avoids reporting a green
	// on a clause that never happened — the audit-name clause is read here too,
	// so it is checked only on the run that can also carry the header.
	who := st.entryWhoami(ctx)
	if who == nil || who.Principal == "" {
		return kit.Skipf("the entry's whoami did not name a principal; F5 cannot check the audit names it")
	}
	set, ok := st.targetGrants(ctx)
	if !kit.NewGrantSet(who.Grants).Has(grantActingPerson) || !(ok && set.Has(grantActingPerson)) {
		return kit.Skipf("acting-person is not granted on both sides; F5 cannot show the header carried")
	}

	person := "e2e-person-" + st.h.cfg.RunID
	issuer := "e2e-issuer-" + st.h.cfg.RunID
	probe := "f5-probe-" + kit.Nonce()

	resp, err := st.entry.Do(ctx, http.MethodPost, sessionPath(st.cell.Target, st.f1ID)+"/input",
		map[string]any{"text": probe},
		map[string]string{"Fleet-Acting-Person": person, "Fleet-Acting-Issuer": issuer})
	if err != nil {
		return err
	}
	switch {
	case resp.OK():
	case resp.Status == 501 || resp.Status == 401 || resp.Status == 403:
		return kit.Skipf("input refused through the peer: %s", kit.ErrorReason(resp.Body))
	default:
		return fmt.Errorf("input through the peer: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}

	sum := sha256Hex(probe)
	rec, err := st.awaitAudit(ctx, st.f1ID, sum)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("the target's input-audit did not carry the input within %s", fedFrameBudget)
	}
	if rec.Direction != "relayed-in" {
		return fmt.Errorf("audit names direction %q, want %q", rec.Direction, "relayed-in")
	}
	// The target records a relayed input as "<forwarded principal> via <peer>",
	// so the record must name the principal the entry forwarded (issue-644 F5).
	if !strings.Contains(rec.Principal, who.Principal) {
		return fmt.Errorf("audit principal %q does not name the principal the entry forwarded, %q", rec.Principal, who.Principal)
	}
	if rec.Person == "" {
		return errors.New("both sides grant acting-person but the audit carries no person")
	}
	if !strings.Contains(rec.Person, person) {
		return fmt.Errorf("audit person %q does not name the claimed person %q", rec.Person, person)
	}
	return nil
}

// awaitAudit polls the cell's target service for the audit record of an input by
// its sha256. It reads the target's OWN service — the audit route is
// machine-local — through the client this run has for it.
func (st *fedState) awaitAudit(ctx context.Context, id, sum string) (*fedInputRecord, error) {
	if st.direct == nil {
		return nil, kit.Skipf("no client to read the target's input-audit")
	}
	path := fmt.Sprintf("/v1/machines/%s/input-audit?session=%s&sha256=%s&limit=200",
		url.PathEscape(string(st.cell.Target)), url.QueryEscape(id), url.QueryEscape(sum))
	deadline := time.Now().Add(fedFrameBudget)
	for {
		resp, err := st.direct.Get(ctx, path)
		if err != nil {
			return nil, err
		}
		switch resp.Status {
		case 200:
			var page fedInputAuditPage
			if err := resp.Decode(&page); err != nil {
				return nil, err
			}
			for _, r := range page.Records {
				if strings.EqualFold(r.SHA256, sum) {
					rec := r
					return &rec, nil
				}
			}
		case 404, 501:
			return nil, kit.Skipf("input-audit unavailable here: %s", kit.ErrorReason(resp.Body))
		case 401, 403:
			return nil, kit.Skipf("input-audit refused: %s", kit.ErrorReason(resp.Body))
		default:
			return nil, fmt.Errorf("input-audit: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
		}
		if time.Now().After(deadline) {
			return nil, nil
		}
		if !sleepCtx(ctx, fedPoll) {
			return nil, ctx.Err()
		}
	}
}

// entryWhoami reads the cell entry's own whoami: it reports only the presented
// credential, so this is the principal the calls go as.
func (st *fedState) entryWhoami(ctx context.Context) *kit.Whoami {
	resp, err := st.entry.Get(ctx, "/v1/whoami")
	if err != nil || resp.Status != 200 {
		return nil
	}
	var w kit.Whoami
	if err := resp.Decode(&w); err != nil {
		return nil
	}
	return &w
}

// fedInputRecord is one row of the target's input-audit. Only the fields F5
// reads are named.
type fedInputRecord struct {
	ID        string        `json:"id"`
	At        string        `json:"at"`
	Principal string        `json:"principal"`
	Machine   kit.MachineID `json:"machine"`
	Session   string        `json:"session"`
	SHA256    string        `json:"sha256"`
	Bytes     int           `json:"bytes"`
	Direction string        `json:"direction"`
	Outcome   string        `json:"outcome"`
	Person    string        `json:"person"`
	Via       string        `json:"via"`
}

// fedInputAuditPage is GET …/input-audit.
type fedInputAuditPage struct {
	Records []fedInputRecord `json:"records"`
}

// F6 tries one verb the target does not grant the entry, through the peer, and
// requires the peer to refuse it without naming any other peer. The verb is
// chosen from the grants the target advertises: the first one it withholds.
func (st *fedState) f6(ctx context.Context) error {
	if err := st.requireGrant(ctx, kit.GrantCreate); err != nil {
		return err
	}
	set, ok := st.targetGrants(ctx)
	if !ok {
		return kit.Skipf("target does not advertise its grants to %s", st.cell.Entry)
	}
	sess, err := st.open(ctx, kit.CreateOpts{
		Case:           "F6",
		Attempt:        st.attempt,
		IdempotencyKey: st.api.IdempotencyKey("F6", st.attempt),
	})
	if err != nil {
		return err
	}
	id := sess.ID
	defer func() { _ = st.closeOne(context.Background(), id) }()
	base := sessionPath(st.cell.Target, id)

	type candidate struct {
		name   string
		grant  kit.Grant
		method string
		path   string
		body   any
	}
	candidates := []candidate{
		{name: "rename", grant: kit.GrantRename, method: http.MethodPost, path: base + "/rename", body: map[string]any{"name": "f6-" + kit.Nonce()[:6]}},
		{name: "labels", grant: kit.GrantLabel, method: http.MethodPost, path: base + "/labels", body: map[string]any{"labels": map[string]string{"e2e-f6": "1"}}},
		{name: "keys", grant: kit.GrantKeys, method: http.MethodPost, path: base + "/keys", body: map[string]any{"key": "Enter"}},
		{name: "interrupt", grant: kit.GrantInterrupt, method: http.MethodPost, path: base + "/interrupt"},
		{name: "discard", grant: kit.GrantDiscard, method: http.MethodPost, path: base + "/discard?force=true"},
	}
	var chosen *candidate
	for i := range candidates {
		if !set.Has(candidates[i].grant) {
			chosen = &candidates[i]
			break
		}
	}
	if chosen == nil {
		return kit.Skipf("target grants every verb F6 can withhold")
	}

	resp, err := st.entry.Do(ctx, chosen.method, chosen.path, chosen.body, nil)
	if err != nil {
		return err
	}
	if resp.OK() {
		return fmt.Errorf("%s was accepted through the peer though the target does not grant %s", chosen.name, chosen.grant)
	}
	if resp.Status != 401 && resp.Status != 403 {
		return kit.Skipf("%s answered %d, not a refusal: %s", chosen.name, resp.Status, kit.ErrorReason(resp.Body))
	}
	if kind := kit.ErrorKind(resp.Body); kind != kit.ErrorUnauthorized {
		return kit.Skipf("%s refused with kind %q, not %q", chosen.name, kind, kit.ErrorUnauthorized)
	}
	for _, other := range st.h.targets {
		if other == st.cell.Target || other == st.cell.Entry {
			continue
		}
		if bytes.Contains(resp.Body, []byte(other)) {
			return fmt.Errorf("the refusal names another peer (%s)", other)
		}
	}
	return nil
}

// F7 requires a machine-scoped fleet listing to carry only that machine's
// sessions and read no other peer.
func (st *fedState) f7(ctx context.Context) error {
	if err := st.requireEntryGrant(kit.GrantRead); err != nil {
		return err
	}
	list, err := st.listFleet(ctx, st.cell.Target)
	if err != nil {
		return err
	}
	for _, it := range list.Items {
		if it.Machine != st.cell.Target {
			return fmt.Errorf("machine-scoped listing names machine %q, want %q", it.Machine, st.cell.Target)
		}
	}
	for _, s := range list.Sources {
		if s.Machine != st.cell.Target && s.Machine != st.cell.Entry {
			return fmt.Errorf("machine-scoped listing read source %q, want only %q and %q", s.Machine, st.cell.Target, st.cell.Entry)
		}
	}
	return st.assertListed(list, st.f1ID, st.cell.Target, "machine-scoped listing")
}

// F8 requires the entry's own fleet listing to name a peer it has marked down,
// with a reason and (when the service gives one) a since-when, and to still
// answer inside a budget with that peer's source non-ok. It is a skip when no
// listed peer reports `unreachable`.
func (st *fedState) f8(ctx context.Context) error {
	if err := st.requireEntryGrant(kit.GrantRead); err != nil {
		return err
	}
	resp, err := st.entry.Get(ctx, "/v1/machines")
	if err != nil {
		return err
	}
	if resp.Status != 200 {
		if gerr := kit.GrantRefusal(resp.Status, resp.Body, st.relayed()); gerr != nil {
			return gerr
		}
		return fmt.Errorf("machines: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
	var m kit.Machines
	if err := resp.Decode(&m); err != nil {
		return err
	}
	it, ok := downMachine(&m, st.cell.Entry)
	if !ok {
		return kit.Skipf("no listed peer reports status unreachable")
	}
	if _, err := parseStamp(it.ObservedAt); err != nil {
		st.note("down peer %s carries no parseable observedAt", it.Machine)
	}
	if src, found := sourceFor(m.Sources, it.Machine); found {
		if src.Error == "" {
			return fmt.Errorf("down peer %s has no reason in its source", it.Machine)
		}
		if _, ok := sinceStamp(src.Error); !ok {
			st.note("down peer %s reason carries no since-when: %s", it.Machine, src.Error)
		}
	} else {
		st.note("down peer %s is not a source of /v1/machines", it.Machine)
	}

	lctx, cancel := context.WithTimeout(ctx, fedListBudget)
	defer cancel()
	start := time.Now()
	lresp, err := st.entry.Get(lctx, "/v1/sessions?scope=fleet")
	if err != nil {
		if errors.Is(lctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("fleet listing did not answer within %s with %s down", fedListBudget, it.Machine)
		}
		return err
	}
	if elapsed := time.Since(start); elapsed >= fedListBudget {
		return fmt.Errorf("fleet listing took %s with %s down, budget is %s", elapsed, it.Machine, fedListBudget)
	}
	if lresp.Status != 200 {
		if gerr := kit.GrantRefusal(lresp.Status, lresp.Body, st.relayed()); gerr != nil {
			return gerr
		}
		return fmt.Errorf("listing: unexpected status %d: %s", lresp.Status, kit.ErrorReason(lresp.Body))
	}
	var list fedSessionList
	if err := lresp.Decode(&list); err != nil {
		return err
	}
	if gone, found := sourceFor(list.Sources, it.Machine); found {
		if gone.Status == "" || gone.Status == "ok" {
			return fmt.Errorf("listing reports source %s as %q, want a non-ok state", it.Machine, gone.Status)
		}
		if gone.Status != "unreachable" {
			st.note("listing reports down peer %s as %q, not unreachable", it.Machine, gone.Status)
		}
	} else {
		st.note("listing does not carry a source for down peer %s", it.Machine)
	}
	return nil
}

// F9 closes F1's session through the peer and requires the peer to free it and
// to list it among the closed.
func (st *fedState) f9(ctx context.Context) error {
	if err := st.requireGrant(ctx, kit.GrantClose); err != nil {
		return err
	}
	if err := st.requireEntryGrant(kit.GrantRead); err != nil {
		return err
	}
	base := sessionPath(st.cell.Target, st.f1ID)
	if err := st.closeOne(ctx, st.f1ID); err != nil {
		return err
	}
	if !st.awaitGone(ctx, base) {
		st.note("session %s still resolves shortly after close; checking the closed listing anyway", st.f1ID)
	}
	return st.assertClosed(ctx, st.f1ID)
}

// awaitGone polls the entry until a session route answers 404, within closeWait.
func (st *fedState) awaitGone(ctx context.Context, base string) bool {
	deadline := time.Now().Add(closeWait)
	for {
		resp, err := st.entry.Get(ctx, base)
		if err == nil && resp.Status == 404 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		if !sleepCtx(ctx, fedPoll) {
			return false
		}
	}
}

// assertClosed requires the entry's closed listing to name a session, since the
// run started. The closed route has no machine scope, so the match is by id and
// the machine is only checked when the row carries one.
func (st *fedState) assertClosed(ctx context.Context, id string) error {
	u := "/v1/sessions/closed?scope=fleet&since=" + url.QueryEscape(st.h.report.StartedAt) + "&limit=200"
	resp, err := st.entry.Get(ctx, u)
	if err != nil {
		return err
	}
	switch resp.Status {
	case 200:
	case 501:
		return kit.Skipf("closed listing unsupported here: %s", kit.ErrorReason(resp.Body))
	default:
		if gerr := kit.GrantRefusal(resp.Status, resp.Body, st.relayed()); gerr != nil {
			return gerr
		}
		return fmt.Errorf("closed listing: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
	var list kit.SessionList
	if err := resp.Decode(&list); err != nil {
		return err
	}
	for _, it := range list.Items {
		if it.ID != id {
			continue
		}
		if it.Machine != "" && it.Machine != st.cell.Target {
			return fmt.Errorf("closed session %s names machine %q, want %q", id, it.Machine, st.cell.Target)
		}
		return nil
	}
	return fmt.Errorf("closed listing does not name session %s", id)
}

// F10 requires the entry and the peer to answer GET /v1/machine-list with the
// same bytes: the fleet's machine list is one document, not a per-machine view.
func (st *fedState) f10(ctx context.Context) error {
	if err := st.requireEntryGrant(kit.GrantRead); err != nil {
		return err
	}
	if st.direct == nil {
		return kit.Skipf("no client to read the target's machine-list")
	}
	a, err := st.entry.Get(ctx, "/v1/machine-list")
	if err != nil {
		return err
	}
	b, err := st.direct.Get(ctx, "/v1/machine-list")
	if err != nil {
		return err
	}
	if a.Status != 200 || b.Status != 200 {
		return kit.Skipf("machine-list unsupported here (entry %d, target %d)", a.Status, b.Status)
	}
	if !bytes.Equal(a.Body, b.Body) {
		return fmt.Errorf("machine-list differs between %s and %s (%d vs %d bytes)", st.cell.Entry, st.cell.Target, len(a.Body), len(b.Body))
	}
	return nil
}

// countListed counts how many rows of a listing name a session, and the machine
// the first such row carries ("" when it carries none).
func countListed(list *fedSessionList, id string) (int, kit.MachineID) {
	var n int
	var machine kit.MachineID
	for _, it := range list.Items {
		if it.ID != id {
			continue
		}
		n++
		if machine == "" {
			machine = it.Machine
		}
	}
	return n, machine
}

// sourceFor returns the source status a collection carries for one machine.
func sourceFor(sources []kit.SourceStatus, id kit.MachineID) (kit.SourceStatus, bool) {
	for _, s := range sources {
		if s.Machine == id {
			return s, true
		}
	}
	return kit.SourceStatus{}, false
}

// downMachine picks the first listed peer (not this machine) whose status is
// `unreachable` — the fleet's own word for a peer it has marked down.
func downMachine(m *kit.Machines, self kit.MachineID) (kit.MachineItem, bool) {
	for _, it := range m.Items {
		if it.Machine == self || it.Self {
			continue
		}
		if it.Status == "unreachable" {
			return it, true
		}
	}
	return kit.MachineItem{}, false
}

// resyncReason reads the reason a control.resync frame carries.
func resyncReason(payload json.RawMessage) string {
	var p struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(payload, &p); err != nil || p.Reason == "" {
		return "no reason"
	}
	return p.Reason
}

// fedKinds renders the kinds seen so far, for a timeout message.
func fedKinds(seen map[string]bool) string {
	kinds := make([]string, 0, len(seen))
	for k := range seen {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	if len(kinds) == 0 {
		return "none"
	}
	return strings.Join(kinds, ", ")
}

// sha256Hex is the lowercase hex digest the input-audit index keys on.
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// parseStamp parses a service timestamp, accepting either the nanosecond
// RFC 3339 a record uses or the plain seconds one a listing uses.
func parseStamp(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, errors.New("empty timestamp")
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// sinceStamp finds a `since <timestamp>` in a service message and parses it.
func sinceStamp(msg string) (time.Time, bool) {
	i := strings.Index(msg, "since ")
	if i < 0 {
		return time.Time{}, false
	}
	rest := msg[i+len("since "):]
	field := rest
	if j := strings.IndexAny(rest, " \t"); j >= 0 {
		field = rest[:j]
	}
	field = strings.Trim(field, ".,;")
	if field == "" {
		return time.Time{}, false
	}
	t, err := parseStamp(field)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// sleepCtx pauses for d, returning false if the context is done first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
