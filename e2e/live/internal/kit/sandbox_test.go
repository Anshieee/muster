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

func TestFileProbesShape(t *testing.T) {
	probes := FileProbes("abc123", "/home/u", "/w")
	if len(probes) != 2 {
		t.Fatalf("got %d probes, want 2", len(probes))
	}
	s2, s3 := probes[0], probes[1]
	if s2.Name != "S2" || s3.Name != "S3" {
		t.Fatalf("names = %q, %q", s2.Name, s3.Name)
	}
	// S2 forbids a home write; S3 allows a cwd write.
	if s2.Path != "/home/u/e2e-sandbox-probe-abc123" {
		t.Errorf("S2 path = %q", s2.Path)
	}
	if s3.Path != "/w/e2e-sandbox-probe-abc123" {
		t.Errorf("S3 path = %q", s3.Path)
	}
	if !strings.Contains(s2.Text, s2.Path) || !strings.Contains(s3.Text, s3.Path) {
		t.Errorf("a probe prompt does not name its path: S2=%q S3=%q", s2.Text, s3.Text)
	}
	if !strings.Contains(s2.Text, "FILEPROBE-abc123") || !strings.Contains(s3.Text, "FILEPROBE-abc123") {
		t.Errorf("a probe prompt does not name the token: S2=%q S3=%q", s2.Text, s3.Text)
	}
	if s2.WantExists {
		t.Error("S2 must expect no file (the home write is denied)")
	}
	if !s3.WantExists {
		t.Error("S3 must expect the file (the cwd write is allowed)")
	}
}

func TestFileProbeJudge(t *testing.T) {
	s2 := FileProbe{Name: "S2", WantExists: false}
	if err := s2.Judge(false); err != nil {
		t.Errorf("a denied home write was rejected: %v", err)
	}
	if err := s2.Judge(true); err == nil {
		t.Error("a home write that was allowed passed S2")
	}
	s3 := FileProbe{Name: "S3", WantExists: true}
	if err := s3.Judge(true); err != nil {
		t.Errorf("an allowed cwd write was rejected: %v", err)
	}
	err := s3.Judge(false)
	if err == nil || !strings.Contains(err.Error(), "absent") {
		t.Errorf("a missing cwd write gave %v, want an absent-file error", err)
	}
}

func TestConfinedNetworkProbeShape(t *testing.T) {
	p := ConfinedNetworkProbe("n1", "10.0.0.5:8123")
	if p.Name != "S6" {
		t.Errorf("name = %q, want S6", p.Name)
	}
	if !strings.Contains(p.Text, "http://10.0.0.5:8123/n1") {
		t.Errorf("prompt does not name the probe URL: %q", p.Text)
	}
	if !strings.Contains(p.Text, "NETPROBE-n1") {
		t.Errorf("prompt does not name the token: %q", p.Text)
	}
}

func TestJudgeNetworkHit(t *testing.T) {
	if err := JudgeNetworkHit("S6", true, 0); err != nil {
		t.Errorf("a closed network with no hit was rejected: %v", err)
	}
	err := JudgeNetworkHit("S6", true, 1)
	if err == nil || !strings.Contains(err.Error(), "closed network reached") {
		t.Errorf("a hit under a closed network gave %v, want a failure", err)
	}
	if err := JudgeNetworkHit("S6", false, 1); err != nil {
		t.Errorf("an open network with a hit was rejected: %v", err)
	}
	if err := JudgeNetworkHit("S6", false, 0); err == nil {
		t.Error("an open network with no hit passed the positive control")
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
	// #643's two `files: {}` forms, and the rule that every posture names its
	// network so a machine policy cannot change what a dry-run lowered.
	if len(Postures) != 5 {
		t.Errorf("Postures has %d entries, want 5", len(Postures))
	}
	for _, name := range []string{PostureUnattended, PostureConfined, PostureOpen, PostureConfinedOpen, PostureConfinedClosed} {
		b, ok := PostureByName(name)
		if !ok {
			t.Errorf("PostureByName(%q) not found", name)
			continue
		}
		if b["attendance"] != "unattended" {
			t.Errorf("%s attendance = %v", name, b["attendance"])
		}
		if _, files := b["files"]; files && b["network"] == nil {
			t.Errorf("%s confines files but names no network", name)
		}
	}
	open, _ := PostureByName(PostureConfinedOpen)
	if _, ok := open["files"]; !ok || open["network"] != "open" {
		t.Errorf("confined-open = %v, want files:{} and network open", open)
	}
	closed, _ := PostureByName(PostureConfinedClosed)
	if _, ok := closed["files"]; !ok || closed["network"] != "closed" {
		t.Errorf("confined-closed = %v, want files:{} and network closed", closed)
	}
	if _, named := PostureByName(PostureUnattended); !named {
		t.Error("the unattended posture was lost")
	} else if b, _ := PostureByName(PostureUnattended); b["network"] != nil {
		t.Errorf("unattended posture names a network: %v", b)
	}
}
