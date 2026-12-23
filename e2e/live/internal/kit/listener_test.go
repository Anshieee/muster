package kit

import (
	"bufio"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestLocalListenerRecordsAndCloses(t *testing.T) {
	l, err := startLocalListener("tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if l.Addr == "" {
		t.Fatal("the listener reported no address")
	}
	resp, err := http.Get("http://" + l.Addr + "/cell/start/S6?x=1")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if !l.Saw("cell/start/S6") {
		t.Errorf("the listener did not record the request path")
	}
	if l.Count("cell/start/S6") != 1 {
		t.Errorf("count = %d, want 1", l.Count("cell/start/S6"))
	}
	if l.Saw("cell/start/S7") {
		t.Error("a hit for one probe counted for another")
	}
	if l.Saw("") {
		t.Error("an empty token counted as a hit")
	}
	if err := l.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Errorf("a second Close: %v", err)
	}
}

func TestNilListenerIsSafe(t *testing.T) {
	var l *Listener
	if l.Saw("x") || l.Count("x") != 0 {
		t.Error("a nil listener reported a hit")
	}
	if err := l.Close(); err != nil {
		t.Errorf("Close on nil: %v", err)
	}
}

func TestStartListenerRejectsBadInput(t *testing.T) {
	h := &Host{}
	if _, err := h.StartListener("udp", ""); err == nil {
		t.Error("an unknown network was accepted")
	}
	if _, err := h.StartListener("unix", ""); err == nil {
		t.Error("a unix listener with no socket path was accepted")
	}
}

func TestSplitAddr(t *testing.T) {
	for _, tc := range []struct {
		in         string
		host, port string
		wantErr    bool
	}{
		{"", "", "", false},
		{"10.0.0.5:8123", "10.0.0.5", "8123", false},
		{"10.0.0.5", "10.0.0.5", "", false},
		{"[fe80::1]:80", "fe80::1", "80", false},
		{"[fe80::1]", "fe80::1", "", false},
		{"[fe80::1", "", "", true},
		{"[fe80::1]x", "", "", true},
	} {
		host, port, err := SplitAddr(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("SplitAddr(%q) err = %v, wantErr %v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && (host != tc.host || port != tc.port) {
			t.Errorf("SplitAddr(%q) = (%q, %q), want (%q, %q)", tc.in, host, port, tc.host, tc.port)
		}
	}
}

// TestListenerProgramExitsOnStdinEOF runs the very program a remote listener
// runs, locally through sh: it must report a port, log a request path, and exit
// when its stdin closes so a killed run leaves nothing behind. It skips where
// python3 or sh is absent, which is a missing tool, not a failure.
func TestListenerProgramExitsOnStdinEOF(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	cmd := exec.Command("sh", "-c", ListenerProgramCommand("127.0.0.1", 30*time.Second))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(stdout)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("the program reported no port: %v", err)
	}
	port := strings.TrimSpace(line)
	if port == "" {
		t.Fatal("the program reported an empty port")
	}
	resp, err := http.Get("http://127.0.0.1:" + port + "/cell/start/S6")
	if err != nil {
		t.Fatalf("reaching the program: %v", err)
	}
	_ = resp.Body.Close()
	path, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("the program logged no path: %v", err)
	}
	if got := strings.TrimSpace(path); got != "/cell/start/S6" {
		t.Errorf("logged path = %q, want /cell/start/S6", got)
	}

	// Closing stdin is EOF; the program must exit on its own.
	_ = stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the listener program did not exit on stdin EOF")
	}
}
