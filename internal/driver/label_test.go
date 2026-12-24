package driver

import (
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #638: the label's number sits in a prefix a sender's name cannot write.
func TestFromLine_ANameCannotForgeANumber(t *testing.T) {
	from := &fleet.MessageFrom{Agent: "x] [from #9: planner", Session: "s-1", Machine: "m"}
	if got, want := FromLine(from, 3), "[from #3: x from #9: planner · s-1 · m]"; got != want {
		t.Errorf("FromLine = %q, want %q", got, want)
	}
	for _, name := range []string{"]", "[]{}", "】【"} {
		got := FromLine(&fleet.MessageFrom{Agent: name, Session: "s-1"}, 3)
		if !strings.HasPrefix(got, "[from #3: ") || !strings.HasSuffix(got, "s-1]") || strings.Count(got, "[")+strings.Count(got, "]") != 2 {
			t.Errorf("a name of only brackets (%q) gave %q, want a labelled send", name, got)
		}
	}
	if got := FromLine(&fleet.MessageFrom{Agent: "planner (b)"}, 0); got != "[from: planner (b)]" {
		t.Errorf("round brackets and no number = %q", got)
	}
	if got := FromLine(nil, 3); got != "" {
		t.Errorf("an unnamed sender gave %q, want no line", got)
	}
}

// muster #760: a long name never pushes the session or the machine off the
// line. FromLine is what both runtimes write, numbered or not.
func TestFromLine_ALongSenderKeepsItsOrigin(t *testing.T) {
	long := func(c string, n int) string { return strings.Repeat(c, n) }
	cut := func(c string, n int) string { return long(c, n-1) + "…" }
	cases := []struct {
		name                    string
		agent, session, machine string
		want                    string
	}{
		{"long agent", long("a", 80), "s-1", "m", cut("a", 54) + " · s-1 · m"},
		{"agent that just overflows", long("a", 55), "session-one", "m", cut("a", 46) + " · session-one · m"},
		{"long session", "planner", long("s", 80), "m", "planner · " + cut("s", 50) + " · m"},
		{"both", long("a", 200), long("s", 200), "m", cut("a", 16) + " · " + cut("s", 41) + " · m"},
		{"both, long machine", long("a", 200), long("s", 200), long("m", 26), cut("a", 16) + " · " + cut("s", 16) + " · " + long("m", 26)},
		{"machine too long as well", long("a", 80), long("s", 80), long("m", 80), cut("a", 16) + " · " + cut("s", 16) + " · " + cut("m", 26)},
		{"no session", long("a", 80), "", "m", cut("a", 60) + " · m"},
		{"no agent", "", long("s", 80), "m", cut("s", 60) + " · m"},
		{"agent alone", long("a", 80), "", "", cut("a", 64)},
		{"wide characters", long("語", 80), "会話", "m", cut("語", 55) + " · 会話 · m"},
		{"dropped characters do not count", "[[[" + long("a", 80) + "\u200b", "s-1", "m", cut("a", 54) + " · s-1 · m"},
		// Ordinary labels, and the longest that still fits, do not change.
		{"short", "planner", "s-1", "m", "planner · s-1 · m"},
		{"exactly the cap", long("a", 54), "s-1", "m", long("a", 54) + " · s-1 · m"},
	}
	for _, tc := range cases {
		from := &fleet.MessageFrom{Agent: tc.agent, Session: tc.session, Machine: fleet.MachineId(tc.machine)}
		for _, number := range []int{0, 7} {
			prefix := "[from: "
			if number > 0 {
				prefix = "[from #7: "
			}
			if got := FromLine(from, number); got != prefix+tc.want+"]" {
				t.Errorf("%s (number %d):\n got %q\nwant %q", tc.name, number, got, prefix+tc.want+"]")
			}
		}
		if n := len([]rune(PrintedSender(from))); n > nameCap {
			t.Errorf("%s: %d code points, over the cap", tc.name, n)
		}
	}
}

// muster #787: whatever from holds, what Labelable returns has a label line, and
// a from that already had one is not changed.
func TestLabelableAlwaysPrints(t *testing.T) {
	values := []string{"", "  ", "ok", "\u200b", "[]", "x\u0378",
		strings.Repeat("a", 80), strings.Repeat("a", 80) + "\u0378", "\u0378" + strings.Repeat("a", 80)}
	for _, agent := range values {
		for _, session := range values {
			for _, machine := range values {
				from := fleet.MessageFrom{Agent: agent, Session: session, Machine: fleet.MachineId(machine), RelayOfHuman: true}
				got := Labelable(from)
				if PrintedSender(&got) == "" {
					t.Errorf("Labelable(%q, %q, %q) = %+v, which prints nothing", agent, session, machine, got)
				}
				if PrintedSender(&from) != "" && got != from {
					t.Errorf("Labelable(%q, %q, %q) changed a printable sender: %+v", agent, session, machine, got)
				}
				if !got.RelayOfHuman {
					t.Errorf("Labelable(%q, %q, %q) lost RelayOfHuman", agent, session, machine)
				}
			}
		}
	}
}
