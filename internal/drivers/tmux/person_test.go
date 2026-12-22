package tmux

import (
	"context"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #604: on the terminal path a proven person's display name goes on as
// the first line of the pasted text, after both guards. These drive it through
// Send so the ordering the guard needs is exercised, not just paneLabelled.

func personSendDriver(t *testing.T) (*Driver, *fakeMux) {
	t.Helper()
	f := twoSessions()
	ps := &fakePS{}
	ps.set(100, time.Now())
	ps.set(200, time.Now())
	f.swallowSubmit = true // keep the pasted text where the test can read it
	return newPaneTestDriver(f, ps), f
}

func pastedPrefixedBy(f *fakeMux, prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pasted := range f.pasteLog {
		if strings.HasPrefix(pasted, prefix) {
			return true
		}
	}
	return false
}

func TestSend_ProvenPersonAddsThePersonLine(t *testing.T) {
	d, f := personSendDriver(t)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	if _, err := d.Send(context.Background(), testCaller, ref, "hello", driver.SendOptions{Submit: true, Person: "Ada Lovelace"}); err != nil {
		t.Fatal(err)
	}
	if !pastedPrefixedBy(f, "[person: Ada Lovelace]\nhello") {
		t.Errorf("no pane got the person line; pasted = %q", f.pasteLog)
	}
}

// A proven slash command reaches the runtime exactly as typed: it is judged by
// the #53 guard on its own text, and prefixing a person line first would move it
// off the first line, so it gets none.
func TestSend_ProvenCommandGetsNoPersonLine(t *testing.T) {
	d, f := personSendDriver(t)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	got, err := d.Send(context.Background(), testCaller, ref, "/rc", driver.SendOptions{Submit: true, Person: "Ada Lovelace", RemoteControl: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome == fleet.OutcomeRefused {
		t.Fatalf("the command was refused: %s", got.Reason)
	}
	if pastedPrefixedBy(f, "[person: ") {
		t.Errorf("a command got a person line; pasted = %q", f.pasteLog)
	}
	if !pastedPrefixedBy(f, "/rc") {
		t.Errorf("the command was not pasted as typed; pasted = %q", f.pasteLog)
	}
}

// A labelled send keeps only its `from` line: a person is the one fact a label
// already implies.
func TestSend_LabelWinsOverPerson(t *testing.T) {
	d, f := personSendDriver(t)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	from := &fleet.MessageFrom{Agent: "agent-a", Session: "s-1"}
	if _, err := d.Send(context.Background(), testCaller, ref, "hello", driver.SendOptions{Submit: true, From: from, Person: "Ada Lovelace"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pasted := range f.pasteLog {
		if strings.Contains(pasted, "[person: ") {
			t.Errorf("a labelled send also got a person line: %q", pasted)
		}
	}
}

// A proven slash command reaches the runtime exactly as typed, with no person
// line; a shell escape is refused even for a proven turn, because the #53 guard
// judges the bytes, not who sent them.
func TestSend_ProvenCommandAndShellGuard(t *testing.T) {
	d, f := personSendDriver(t)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}

	got, err := d.Send(context.Background(), testCaller, ref, "/clear", driver.SendOptions{Submit: true, HumanRelay: true, Person: "Ada Lovelace"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome == fleet.OutcomeRefused {
		t.Fatalf("the proven command was refused: %s", got.Reason)
	}
	if pastedPrefixedBy(f, "[person: ") {
		t.Errorf("a command got a person line; pasted = %q", f.pasteLog)
	}
	if !pastedPrefixedBy(f, "/clear") {
		t.Errorf("the command was not pasted as typed; pasted = %q", f.pasteLog)
	}

	got, err = d.Send(context.Background(), testCaller, ref, "!ls", driver.SendOptions{Submit: true, HumanRelay: true, Person: "Ada Lovelace"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeRefused {
		t.Errorf("a proven shell escape was not refused: %+v", got)
	}
}

// A person line the caller typed is ordinary text: this driver's own line goes
// above it, so the delivered turn reads person-then-text and the typed words are
// never mistaken for the label this driver wrote.
func TestSend_TypedPersonLineStaysBelowTheServices(t *testing.T) {
	d, f := personSendDriver(t)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	typed := "[person: Other]\nhi"
	if _, err := d.Send(context.Background(), testCaller, ref, typed, driver.SendOptions{Submit: true, Person: "Ada Lovelace"}); err != nil {
		t.Fatal(err)
	}
	if !pastedPrefixedBy(f, "[person: Ada Lovelace]\n"+typed) {
		t.Errorf("the service's line did not go above the typed one; pasted = %q", f.pasteLog)
	}
}

// #604: `[person: …]` is a label this driver writes, so a composer that opens
// with one is an unexplained labelled composer like an `[agent-x…]` one, and
// must raise the same counter. Removing the personPrefix clause in
// noteUnexplainedLabelled leaves the counter at zero and turns this red.
func TestNoteUnexplainedLabelled_CountsAPersonLineComposer(t *testing.T) {
	d, _ := personSendDriver(t)
	const id, cwd = "alpha💬", "/work"
	count := func() int64 { return d.Counters()[counterStrandedUnexplainedLabelledInput] }
	before := count()

	d.noteUnexplainedLabelled(id, cwd, "[person: Ada Lovelace]\ndeploy it")
	if got := count(); got != before+1 {
		t.Errorf("a composer opening with [person: was not counted: %d -> %d", before, got)
	}

	// A plain line, and a person-looking line that does not OPEN the composer,
	// are not this driver's labels.
	d.noteUnexplainedLabelled(id, cwd, "a person's own draft")
	d.noteUnexplainedLabelled(id, cwd, "see [person: Ada] above")
	if got := count(); got != before+1 {
		t.Errorf("text that does not open with a label was counted: %d", got)
	}
}
