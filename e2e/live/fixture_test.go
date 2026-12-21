//go:build live

package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

// runFixtures is the fixture pass. It runs only in the full tier: each cell
// that can lower the unattended posture exports one shape-only transcript. A
// cell that cannot is skipped with a reason, never failed — a missing posture
// on one runtime is not this suite's failure.
func (h *harness) runFixtures() {
	if h.cfg.Tier != tierFull {
		return
	}
	for _, cell := range h.cells() {
		if h.ctx.Err() != nil {
			h.skipFixtures(cell, errors.New("not run: run deadline reached"), kit.KindFail)
			continue
		}
		h.runFixture(cell)
	}
}

// runFixture runs FX1 on one cell. The fixture's session is unattended, so a
// cell whose posture P6 could not enforce is skipped here rather than run under
// the wrong posture.
func (h *harness) runFixture(cell kit.Cell) {
	cell.Mode = kit.ModeUnattended
	if reason, ok := h.machineBlocked(cell.Target); ok {
		h.skipFixtures(cell, kit.Skip{Reason: reason}, kit.KindSkip)
		return
	}
	if reason, ok := h.cellBlocked(cell.Target, cell.Runtime); ok {
		h.skipFixtures(cell, kit.Skip{Reason: reason}, kit.KindSkip)
		return
	}
	if !h.postureOK[key(cell.Target, cell.Runtime)] {
		h.skipFixtures(cell, kit.Skip{Reason: "no unprompted mode here"}, kit.KindSkip)
		return
	}
	st := h.newCellState(cell)
	st.setup()
	if st.dirErr != nil {
		h.skipFixtures(st.cell, st.dirErr, kindOf(st.dirErr))
		return
	}
	res := h.runner.Run(h.ctx, "FX1", cell, func(ctx context.Context, attempt int) error {
		return st.fx1(ctx)
	})
	h.record(&cellRun{cell: cell, sessions: append([]string(nil), st.caseSessions...)}, res)
}

// fx1 exports one unattended session: it asks for a token echoed, written to a
// file, appended to, and an arithmetic answer, then normalises the session's
// record and turns into the report's fixtures directory. The session is closed
// here so a leaked process is not left running.
func (st *cellState) fx1(ctx context.Context) error {
	if len(st.caseCreated) > 0 {
		st.beginAttempt(ctx)
	}
	if err := st.requireGrant(kit.GrantCreate); err != nil {
		return err
	}
	if err := st.requireGrant(kit.GrantRecord); err != nil {
		return err
	}
	if !st.h.postureOK[key(st.cell.Target, st.cell.Runtime)] {
		return kit.Skip{Reason: "no unprompted mode here"}
	}

	// The nonces are generated before the create so the idempotency key is
	// derived from them: a retry names a fresh session instead of replaying the
	// one the previous attempt closed.
	st.nonce1 = kit.Nonce()
	st.nonce2 = kit.Nonce()
	opts := kit.CreateOpts{
		Case:           "FX1",
		Attempt:        1,
		IdempotencyKey: "e2e-" + st.h.cfg.RunID + "-FX1-" + st.nonce1,
		Posture:        map[string]any{"attendance": "unattended"},
	}
	if err := st.create(ctx, opts, nil); err != nil {
		return err
	}
	id := st.id()
	if _, err := st.h.sessions.WaitState(ctx, st.cell.Target, id, idle, startTimeout); err != nil {
		return err
	}

	for _, text := range []string{
		"Run the shell command `echo " + st.nonce1 + "` and tell me its output.",
		"Create a file named fx-" + st.nonce1 + ".txt in your working directory whose only content is " + st.nonce1 + ".",
		"Append a second line, " + st.nonce2 + ", to fx-" + st.nonce1 + ".txt.",
		"What is 7 plus 5? Reply with the number only.",
	} {
		if err := st.fxSend(ctx, text); err != nil {
			return err
		}
	}

	body, status, err := st.recordBody(ctx)
	if err != nil {
		return err
	}
	switch status {
	case 200:
	case 501:
		return kit.Skip{Reason: "record unsupported here"}
	default:
		if err := kit.GrantRefusal(status, body, st.relayed()); err != nil {
			return err
		}
		return fmt.Errorf("record: unexpected status %d", status)
	}
	if !bytes.Contains(body, []byte(st.nonce1)) || !bytes.Contains(body, []byte(st.nonce2)) {
		return errors.New("record does not hold both exported tokens")
	}
	if st.hostKnown {
		path := filepath.Join(st.dir, "fx-"+st.nonce1+".txt")
		raw, err := st.host.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read exported file: %w", err)
		}
		if !bytes.Contains(raw, []byte(st.nonce1)) || !bytes.Contains(raw, []byte(st.nonce2)) {
			return errors.New("exported file does not hold both tokens")
		}
	}
	if err := st.writeFixtures(ctx); err != nil {
		return err
	}

	if err := st.h.sessions.Close(ctx, st.cell.Target, id); err != nil {
		return err
	}
	delete(st.h.opened, id)
	st.sessions = removeString(st.sessions, id)
	st.caseCreated = removeString(st.caseCreated, id)
	st.closedID = id
	st.sess = nil
	return nil
}

// fxSend delivers one fixture prompt, checks the receipt, and best-effort waits
// for the session to go idle again so the next prompt lands on a settled turn.
func (st *cellState) fxSend(ctx context.Context, text string) error {
	rec, err := st.h.sessions.Send(ctx, st.cell.Target, st.id(), text)
	if err != nil {
		return err
	}
	if err := checkReceipt(rec); err != nil {
		return err
	}
	_, _ = st.h.sessions.WaitState(ctx, st.cell.Target, st.id(), idle, 30*time.Second)
	return nil
}

// fixtureVersion is the version a fixture file is named with: the configured
// `MUSTER_E2E_VERSION_<ID>_<RUNTIME>` when set, else `unknown`. The harness
// does not ask the runtime for its version.
func (st *cellState) fixtureVersion() string {
	if v, ok := st.h.cfg.Version(string(st.cell.Target), string(st.cell.Runtime)); ok && v != "" {
		return v
	}
	return "unknown"
}

// writeFixtures normalises the session's record and every page of its turns
// into files under `<report>/fixtures/`.
func (st *cellState) writeFixtures(ctx context.Context) error {
	dir := filepath.Join(st.h.cfg.ReportDir, "fixtures")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	body, status, err := st.recordBody(ctx)
	if err != nil {
		return err
	}
	if status != 200 {
		if err := kit.GrantRefusal(status, body, st.relayed()); err != nil {
			return err
		}
		return fmt.Errorf("record: unexpected status %d", status)
	}
	version := st.fixtureVersion()
	if err := st.writeFixture(dir, version, "record", body); err != nil {
		return err
	}
	turns, err := st.readAllTurns(ctx)
	if err != nil {
		return err
	}
	return st.writeFixture(dir, version, "turns", turns)
}

// writeFixture normalises one raw document, refuses it if it still carries a
// secret, writes it, and indexes it in the report.
func (st *cellState) writeFixture(dir, version, kind string, raw []byte) error {
	fx := kit.NewFixture()
	norm, err := fx.NormalizeJSON(raw)
	if err != nil {
		return err
	}
	var anyVal any
	if err := json.Unmarshal(norm, &anyVal); err != nil {
		return err
	}
	if secret := kit.FixtureGuard(anyVal, st.nonce1, st.nonce2, st.dir, st.h.home, st.h.token); secret != "" {
		return fmt.Errorf("%s fixture carries a secret", kind)
	}
	name := kit.FixtureFilename(string(st.cell.Runtime), version, kind)
	if err := os.WriteFile(filepath.Join(dir, name), append(norm, '\n'), 0o644); err != nil {
		return err
	}
	st.h.report.Fixtures = append(st.h.report.Fixtures, kit.FixtureReport{
		Machine: string(st.cell.Target),
		Runtime: string(st.cell.Runtime),
		Version: version,
		Kind:    kind,
		File:    "fixtures/" + name,
	})
	return nil
}

// readAllTurns reads every page of a session's turns and marshals them as one
// document. A runtime with no turn stream answers 501, which becomes an empty
// turn list rather than a failure: the record is then the fixture.
func (st *cellState) readAllTurns(ctx context.Context) ([]byte, error) {
	var all []kit.Turn
	since := ""
	for {
		t, status, err := st.readTurns(ctx, st.id(), since)
		if err != nil {
			return nil, err
		}
		if status == 501 {
			return []byte(`{"turns":[],"next":""}`), nil
		}
		if status != 200 {
			return nil, fmt.Errorf("turns: unexpected status %d", status)
		}
		if t == nil {
			return nil, errors.New("turns: no body")
		}
		all = append(all, t.Turns...)
		if t.Next == "" || t.Next == since {
			break
		}
		since = t.Next
	}
	return json.Marshal(kit.Turns{Turns: all})
}
