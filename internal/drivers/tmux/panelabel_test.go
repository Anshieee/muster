package tmux

import (
	"context"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// newPaneTestDriver mirrors newProcessIdentityTestDriver (processidentity_test.go).
// mux and ps stay separate test doubles: a fake built for the multiplexer must
// not silently answer for the OS process table.
func newPaneTestDriver(mux *fakeMux, ps *fakePS, extra ...Option) *Driver {
	opts := []Option{
		withExec(mux.exec),
		withPSExec(ps.exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
	}
	opts = append(opts, extra...)
	return New("testbox", opts...)
}

// muster #158: the terminal path has no envelope, so the sender label goes on
// as the first line of the pasted text.
func TestSend_PaneCarriesTheSenderLabelAsFirstLine(t *testing.T) {
	f := twoSessions()
	ps := &fakePS{}
	ps.set(100, time.Now())
	ps.set(200, time.Now())
	// A successful submit empties the fake's composer, taking the pasted text
	// with it; a swallowed submit leaves it where this test can read it.
	f.swallowSubmit = true
	d := newPaneTestDriver(f, ps)

	from := &fleet.MessageFrom{Agent: "agent-a", Session: "s-158", Machine: "entrybox", RelayOfHuman: true}
	got, err := d.Send(context.Background(), testCaller,
		fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, "hello", driver.SendOptions{Submit: true, From: from})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome == fleet.OutcomeRefused {
		t.Fatalf("a labelled pane send was refused: %s", got.Reason)
	}
	want := "[from: agent-a · s-158 · entrybox]\n" + driver.RelayDeclaration + "\nhello"
	f.mu.Lock()
	defer f.mu.Unlock()
	found := false
	for _, pasted := range f.pasteLog {
		if strings.HasPrefix(pasted, want) {
			found = true
		}
	}
	if !found {
		t.Errorf("no pane received the labelled text %q; pasted = %q", want, f.pasteLog)
	}
}

// Unlabelled pane sends are unchanged by #158.
func TestPaneLabelled_NilFromIsIdentity(t *testing.T) {
	if got := paneLabelled("hello", nil); got != "hello" {
		t.Errorf("paneLabelled(nil) = %q, want the text unchanged", got)
	}
	if got := paneLabelled("hello", &fleet.MessageFrom{Agent: "‍​"}); got != "hello" {
		t.Errorf("a label that normalises to nothing added a line: %q", got)
	}
}

// muster #158: the label is added AFTER the #53 guard has judged the
// caller's own text. Prefixing first would push a runtime-syntax line off the
// first line and past the guard — a label must never be a way around it.
func TestSend_SenderLabelDoesNotDefuseTheRuntimeSyntaxGuard(t *testing.T) {
	f := twoSessions()
	ps := &fakePS{}
	ps.set(100, time.Now())
	ps.set(200, time.Now())
	d := newPaneTestDriver(f, ps)

	got, err := d.Send(context.Background(), testCaller,
		fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, "!ls -la",
		driver.SendOptions{Submit: true, From: &fleet.MessageFrom{Agent: "agent-a", Machine: "entrybox"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeRefused {
		t.Errorf("outcome = %q, want refused — the label must not carry runtime syntax past the guard", got.Outcome)
	}
}
