//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #699: the MESSAGE translator against a REAL 2.x server. The unit
// tests in wire2_message_test.go pin the translation on the recorded shapes;
// these drive it through the driver's own seam and reader (d.do and
// d.turnVerdict) against a server that actually ran the turns, so a green here
// is the whole read path — request translation, response unwrap, the idle drop,
// the reversal to 1.x order, and the reader that consumes it — not just the
// translator's own word.
//
// A full `Create` is deliberately NOT exercised: a 2.x create also reads the
// model catalog (`GET /config/providers`), which the plan on #575 places in a
// separate part. So the session is created and prompted over the runtime's raw
// 2.x routes (v2Create2x / v2Prompt2x), and only the message READ goes through
// the seam. The driver's provider allow-list names the stub, so a turn that ran
// on it is judged on-policy and turnVerdict reports the turn's own outcome
// rather than an off-policy refusal.
//
// Opt-in and skips cleanly, exactly as the probe does:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)

// seamMessage is the 1.x {info, parts} shape the seam must hand back, decoded
// only as far as these tests read it.
type seamMessage struct {
	Info struct {
		ID         string `json:"id"`
		Role       string `json:"role"`
		ModelID    string `json:"modelID"`
		ProviderID string `json:"providerID"`
		Time       struct {
			Created   int64 `json:"created"`
			Completed int64 `json:"completed"`
		} `json:"time"`
		Error *struct {
			Name string `json:"name"`
			Data struct {
				Message string `json:"message"`
			} `json:"data"`
		} `json:"error"`
		// Tokens and Cost are the runtime's account of what the message spent, read
		// by the usage test (wire2_record_integration_test.go).
		Tokens struct {
			Input  int64 `json:"input"`
			Output int64 `json:"output"`
		} `json:"tokens"`
		Cost *float64 `json:"cost"`
	} `json:"info"`
	Parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"parts"`
}

func seamMessages(t *testing.T, raw []json.RawMessage) []seamMessage {
	t.Helper()
	out := make([]seamMessage, 0, len(raw))
	for _, r := range raw {
		var m seamMessage
		if err := json.Unmarshal(r, &m); err != nil {
			t.Fatalf("the seam handed back a message that is not the 1.x {info,parts} shape: %v (%s)", err, truncate(r, 200))
		}
		out = append(out, m)
	}
	return out
}

func seamText(m seamMessage) string {
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// seamRead asks the driver's own seam for a session's messages, the way every
// reader does, and returns the translated list.
func seamRead(t *testing.T, ctx context.Context, d *Driver, srv *server, id, query string) []seamMessage {
	t.Helper()
	var raw []json.RawMessage
	if err := d.do(ctx, srv, "GET", "/session/"+id+"/message"+query, nil, &raw); err != nil {
		t.Fatalf("seam read %q: %v", query, err)
	}
	return seamMessages(t, raw)
}

// rawMessageCount is the runtime's own count of the session's messages, the
// number the seam must match once idle markers are dropped.
func rawMessageCount(t *testing.T, srv *server, id string) (total, idle int) {
	t.Helper()
	d, _ := jsonGet(v2OK(t, srv, "GET", "/api/session/"+id+"/message", nil), "data").([]any)
	for _, e := range d {
		m, _ := e.(map[string]any)
		if m["type"] == "idle" {
			idle++
		}
	}
	return len(d), idle
}

// v2MessageDriver starts a driver whose allow-list names the stub provider, so
// turns that ran on it are on-policy.
func v2MessageDriver(t *testing.T, bin string) *Driver {
	t.Helper()
	d, _ := v2LaunchDriver(t, bin, WithProviders([]string{"stub"}))
	return d
}

// A turn that succeeded reads through the seam as one assistant message: the
// newest read (?limit=1) is that assistant, and turnVerdict — the reader that
// decides how a session ended — settles on it with no error.
func TestWire2Message_RealTurnReadsThroughTheSeam(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d := v2MessageDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 message read",
		Env:  v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)
	v2Prompt2x(t, srv, id, "say done")
	v2WaitIdle2x(t, srv, id, 60*time.Second)

	newest := seamRead(t, ctx, d, srv, id, "?limit=1")
	if len(newest) != 1 {
		t.Fatalf("the newest read returned %d messages, want exactly 1", len(newest))
	}
	m := newest[0]
	if m.Info.Role != "assistant" {
		t.Errorf("the newest message's role = %q, want assistant (an idle marker was not dropped, or the order is wrong)", m.Info.Role)
	}
	if got := seamText(m); !strings.Contains(got, "done ok") {
		t.Errorf("the assistant text = %q, want it to carry %q", got, "done ok")
	}
	if m.Info.ModelID != "m" || m.Info.ProviderID != "stub" {
		t.Errorf("the assistant model = %q/%q, want m/stub", m.Info.ProviderID, m.Info.ModelID)
	}
	if m.Info.Error != nil {
		t.Errorf("a successful turn's assistant carries an error: %+v", m.Info.Error)
	}
	if m.Info.Time.Completed == 0 {
		t.Error("the assistant's time.completed is unset, so resume would read the turn as interrupted")
	}

	// The reader that decides how a session ended reads the same newest message.
	if v := d.turnVerdict(ctx, srv, id); !v.settled || v.err != nil || v.turn != nil {
		t.Errorf("turnVerdict on a succeeded turn = %+v, want settled with no failure", v)
	}

	// The whole list, and the runtime's own count: the seam must not page or
	// truncate, and the idle marker must be gone.
	whole := seamRead(t, ctx, d, srv, id, "")
	total, idle := rawMessageCount(t, srv, id)
	if len(whole) != total-idle {
		t.Fatalf("the seam read %d messages, want the runtime's %d minus %d idle", len(whole), total, idle)
	}
	if len(whole) < 2 || whole[0].Info.Role != "user" {
		t.Fatalf("the whole read is not oldest-first: first role = %q, want user", whole[0].Info.Role)
	}
	if got := seamText(whole[0]); !strings.Contains(got, "say done") {
		t.Errorf("the oldest message's text = %q, want the prompt %q", got, "say done")
	}
}

// A turn the provider refused reads through the seam as an assistant carrying
// the error, and turnVerdict reports the turn as failed — the reader that keeps
// a refused turn from reading as a plain idle.
func TestWire2Message_FailedTurnReadsItsErrorThroughTheSeam(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d := v2MessageDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 failed turn",
		Env:  v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)
	v2Prompt2x(t, srv, id, "FAILTURN")
	v2WaitIdle2x(t, srv, id, 60*time.Second)

	newest := seamRead(t, ctx, d, srv, id, "?limit=1")
	if len(newest) != 1 {
		t.Fatalf("the newest read returned %d messages, want exactly 1", len(newest))
	}
	m := newest[0]
	if m.Info.Role != "assistant" {
		t.Fatalf("the newest message's role = %q, want assistant", m.Info.Role)
	}
	if m.Info.Error == nil {
		t.Fatal("a refused turn's assistant carries no error, so the seam lost it")
	}
	if m.Info.Error.Name != "provider.invalid-request" {
		t.Errorf("the error name = %q, want the runtime's own type %q", m.Info.Error.Name, "provider.invalid-request")
	}
	if !strings.Contains(m.Info.Error.Data.Message, "stub provider refused") {
		t.Errorf("the error message = %q, want it to carry the runtime's words", m.Info.Error.Data.Message)
	}

	if v := d.turnVerdict(ctx, srv, id); v.err != nil || v.turn == nil || v.turn.Outcome != "failed" {
		t.Errorf("turnVerdict on a refused turn = %+v, want a failed turn", v)
	}
}

// TestWire2Message_LongHistoryIsReadWhole_OnARealServer is the half of the
// unit test of the same name that needs a server: a history longer than the
// widest fixed read is still read whole. The seam asks for every message and
// reverses it, so the oldest turn is present and the count matches the
// runtime's own.
func TestWire2Message_LongHistoryIsReadWhole_OnARealServer(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d := v2MessageDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 long history",
		Env:  v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)

	// Two translated messages per turn (user + assistant; the idle is dropped),
	// so this many turns outgrow the driver's smallest fixed read window
	// (turnsWindowStart), which is the point of the test.
	turns := turnsWindowStart/2 + 2
	first := "turn 0"
	for i := 0; i < turns; i++ {
		text := first
		if i > 0 {
			text = "turn " + strconv.Itoa(i)
		}
		v2Prompt2x(t, srv, id, text)
		v2WaitIdle2x(t, srv, id, 60*time.Second)
	}

	whole := seamRead(t, ctx, d, srv, id, "")
	// Two translated messages per prompt (the idle marker is dropped). Compare the
	// seam's count with that, not with the list route's own answer: the runtime
	// serves that route as a single default page, so its count stops short of the
	// history the seam's paging reaches. rawMessageCount remains the yardstick for
	// the single-turn test above, where one page is the whole record.
	if want := 2 * turns; len(whole) != want {
		t.Fatalf("the seam read %d messages, want %d (two per prompt, the idle dropped)", len(whole), want)
	}
	if len(whole) <= turnsWindowStart {
		t.Fatalf("the history is %d messages, not longer than the window %d; the test proves nothing", len(whole), turnsWindowStart)
	}
	if got := seamText(whole[0]); !strings.Contains(got, first) {
		t.Errorf("the oldest message = %q, want the first prompt %q; the oldest turns were lost", got, first)
	}
}
