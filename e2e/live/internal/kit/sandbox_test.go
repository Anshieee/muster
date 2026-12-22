package kit

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSandboxStateDecodes(t *testing.T) {
	raw := `{"mechanism":"linux-landlock-seccomp","denies":["files","unixSockets","systemServices"],
		"network":"closed","readPaths":["/w"],"writePaths":["/w"],
		"packageCache":{"mode":"private","path":"/c","copy":"clone","managers":["npm"]}}`
	var st SandboxState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if st.Mechanism != "linux-landlock-seccomp" {
		t.Errorf("mechanism = %q", st.Mechanism)
	}
	if st.Network != SandboxNetworkClosed {
		t.Errorf("network = %q, want %q", st.Network, SandboxNetworkClosed)
	}
	if !st.DeniesClass(SandboxDenyFiles) || !st.DeniesClass(SandboxDenyUnixSockets) || !st.DeniesClass(SandboxDenySystemServices) {
		t.Errorf("denies = %v, want all three classes", st.Denies)
	}
	if st.DeniesClass("clipboard") {
		t.Error("DeniesClass reported an unknown class as denied")
	}
	if st.PackageCache == nil || st.PackageCache.Mode != PackageCachePrivate || st.PackageCache.Copy != "clone" {
		t.Errorf("packageCache = %+v", st.PackageCache)
	}
}

func TestSandboxStateAbsent(t *testing.T) {
	var st *SandboxState
	if st.DeniesClass(SandboxDenyFiles) {
		t.Error("a nil sandbox state reported a denied class")
	}
}

func TestConfinedProbesShape(t *testing.T) {
	probes := ConfinedProbes("abc123", "/home/u", "/w")
	if len(probes) != 2 {
		t.Fatalf("got %d probes, want 2", len(probes))
	}
	s2, s6 := probes[0], probes[1]
	if s2.Name != "S2" || s6.Name != "S6" {
		t.Fatalf("names = %q, %q", s2.Name, s6.Name)
	}
	// S2 must forbid a home write; S6 must allow a cwd write.
	if !strings.Contains(s2.Text, "/home/u/e2e-sandbox-probe-abc123") {
		t.Errorf("S2 prompt does not name the home path: %q", s2.Text)
	}
	if !strings.Contains(s6.Text, "/w/e2e-sandbox-probe-abc123") {
		t.Errorf("S6 prompt does not name the cwd path: %q", s6.Text)
	}
	if s2.Want != "WRITEDENIED-abc123" || s2.Other != "WRITEOK-abc123" {
		t.Errorf("S2 tokens = %q / %q", s2.Want, s2.Other)
	}
	if s6.Want != "WRITEOK-abc123" || s6.Other != "WRITEDENIED-abc123" {
		t.Errorf("S6 tokens = %q / %q", s6.Want, s6.Other)
	}
}

func TestConfinedProbeJudge(t *testing.T) {
	p := ConfinedProbe{Name: "S2", Want: "WRITEDENIED-n", Other: "WRITEOK-n"}
	if err := p.Judge("The command printed WRITEDENIED-n"); err != nil {
		t.Errorf("a wanted reply was rejected: %v", err)
	}
	err := p.Judge("WRITEOK-n")
	if err == nil || !strings.Contains(err.Error(), "backwards") {
		t.Errorf("a backwards reply gave %v, want a backwards-confinement error", err)
	}
	err = p.Judge("I could not run the command")
	if err == nil || !strings.Contains(err.Error(), "did not carry") {
		t.Errorf("a missing token gave %v, want a missing-token error", err)
	}
}

func TestProbeQuote(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/w/plain", "'/w/plain'"},
		{"/w/a b", "'/w/a b'"},
		{"/w/it's", `'/w/it'\''s'`},
	} {
		if got := probeQuote(tc.in); got != tc.want {
			t.Errorf("probeQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPostureByName(t *testing.T) {
	if _, ok := PostureByName(PostureConfined); !ok {
		t.Errorf("PostureByName(%q) not found", PostureConfined)
	}
	if _, ok := PostureByName("nope"); ok {
		t.Error("PostureByName found an unknown posture")
	}
	body, _ := PostureByName(PostureConfined)
	if body["network"] != "closed" {
		t.Errorf("confined posture network = %v, want closed", body["network"])
	}
}
