//go:build !windows

// DISPOSABLE SPIKE (#801 step 0). Never committed.
package e2efake

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/state"
)

type stamp struct {
	RecordRoot string `json:"recordRoot"`
	ProcRoot   string `json:"procRoot"`
}

func TestMain(m *testing.M) {
	exe, _ := os.Executable()
	if b, err := os.ReadFile(exe + ".stamp"); err == nil {
		var s stamp
		_ = json.Unmarshal(b, &s)
		fakeClaude(s)
		return
	}
	g := os.Getenv("GORACE")
	os.Setenv("GORACE", strings.TrimSpace(g+" atexit_sleep_ms=0"))
	os.Exit(m.Run())
}

func fakeClaude(s stamp) {
	for _, a := range os.Args[1:] {
		if a == "--version" {
			fmt.Println("2.1.282 (Claude Code)")
			return
		}
	}
	conv := "11111111-2222-4333-8444-555555555555"
	for i, a := range os.Args {
		if a == "--session-id" && i+1 < len(os.Args) {
			conv = os.Args[i+1]
		}
	}
	cwd, _ := os.Getwd()
	cwd, _ = filepath.EvalSymlinks(cwd)
	stty := exec.Command("stty", "raw", "-echo")
	stty.Stdin = os.Stdin
	_ = stty.Run()
	stat, _ := os.ReadFile("/proc/self/stat")
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+2:]))
	rec, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": conv, "cwd": cwd, "procStart": fields[19]})
	_ = os.MkdirAll(s.ProcRoot, 0o700)
	_ = os.WriteFile(filepath.Join(s.ProcRoot, fmt.Sprintf("%d.json", os.Getpid())), rec, 0o600)

	var sb strings.Builder
	for _, r := range cwd {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('-')
		}
	}
	dir := filepath.Join(s.RecordRoot, sb.String())
	_ = os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, conv+".jsonl")
	appendRow := func(v any) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		b, _ := json.Marshal(v)
		f.Write(append(b, '\n'))
	}

	lines := []string{"fake agent ready (synthetic)"}
	buf := ""
	status := ""
	render := func() {
		rule := strings.Repeat("─", 80)
		out := append([]string{}, lines...)
		if status != "" {
			out = append(out, status)
		}
		out = append(out, rule, "❯ "+buf, rule, "  ⏸ manual mode on · ? for shortcuts · ← for agents")
		for len(out) < 23 {
			out = append([]string{""}, out...)
		}
		fmt.Print("\x1b[H\x1b[2J" + strings.Join(out[len(out)-23:], "\r\n"))
	}
	fmt.Print("\x1b[?2004h")
	render()

	in := bufio.NewReader(os.Stdin)
	paste := false
	for {
		r, _, err := in.ReadRune()
		if err != nil {
			return
		}
		if r == 0x1b {
			seq := ""
			for {
				c, _, err := in.ReadRune()
				if err != nil {
					return
				}
				seq += string(c)
				if (c >= 'A' && c <= 'Z' && !(len(seq) == 1 && c == 'O')) || (c >= 'a' && c <= 'z') || c == '~' {
					break
				}
			}
			switch seq {
			case "[200~":
				paste = true
			case "[201~":
				paste = false
				render()
			}
			continue
		}
		if paste {
			buf += string(r)
			continue
		}
		switch r {
		case '\r':
			text := strings.TrimRight(buf, " ")
			if text == "" {
				continue
			}
			buf = ""
			now := time.Now().UTC().Format(time.RFC3339Nano)
			appendRow(map[string]any{"type": "user", "timestamp": now, "message": map[string]any{"role": "user", "content": text}})
			lines = append(lines, "> "+text)
			status = "✻ Zigzagging… (1s)"
			render()
			appendRow(map[string]any{"type": "assistant", "timestamp": now, "message": map[string]any{"role": "assistant", "model": "fake-model",
				"content": []map[string]any{{"type": "text", "text": "reply to " + text}}}})
			lines = append(lines, "⏺ reply to "+text)
			status = "✻ Worked for 1s"
			render()
		case 0x15:
			buf = ""
			render()
		case 0x7f:
			if len(buf) > 0 {
				buf = buf[:len(buf)-1]
			}
			render()
		default:
			if r >= ' ' {
				buf += string(r)
				render()
			}
		}
	}
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func TestSpikeTerminalSend(t *testing.T) {
	if os.Getenv("SPIKE") != "1" {
		t.Skip("spike")
	}
	bin := os.Getenv("FLEET_TMUX_BIN")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("tmux"); err != nil {
			t.Fatal(err)
		}
	}
	v, _ := exec.Command(bin, "-V").Output()
	t.Logf("multiplexer under test: %s (%s)", strings.TrimSpace(string(v)), bin)
	for i := 0; i < 20; i++ {
		t.Run(fmt.Sprintf("send%02d", i), func(t *testing.T) { spikeOnce(t, bin, i) })
		if t.Failed() {
			break
		}
	}
}

func spikeOnce(t *testing.T, tmuxBin string, n int) {
	start := time.Now()
	root, err := os.MkdirTemp("/tmp", "e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	root, _ = filepath.EvalSymlinks(root)
	for _, d := range []string{"bin", "cwd", "home", "m", "rec", "proc", "state"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	self, _ := os.Executable()
	fake := filepath.Join(root, "bin", "claude")
	if err := os.Link(self, fake); err != nil {
		src, _ := os.Open(self)
		dst, _ := os.OpenFile(fake, os.O_CREATE|os.O_WRONLY, 0o700)
		io.Copy(dst, src)
		src.Close()
		dst.Close()
	}
	st, _ := json.Marshal(stamp{RecordRoot: filepath.Join(root, "rec"), ProcRoot: filepath.Join(root, "proc")})
	os.WriteFile(fake+".stamp", st, 0o600)
	path := filepath.Join(root, "bin") + ":/usr/bin:/bin"
	t.Setenv("PATH", path)
	label := fmt.Sprintf("e2efake-%d-%d", os.Getpid(), n)
	mux := filepath.Join(root, "mux")
	script := "#!/bin/sh\nexec /usr/bin/env -i " + shq("HOME="+filepath.Join(root, "home")) + " " + shq("PATH="+path) +
		" LANG=C.UTF-8 GORACE=atexit_sleep_ms=0 " + shq("TMUX_TMPDIR="+filepath.Join(root, "m")) + " " +
		shq(tmuxBin) + " -L " + shq(label) + " -f /dev/null \"$@\"\n"
	os.WriteFile(mux, []byte(script), 0o700)
	t.Cleanup(func() { _ = exec.Command(mux, "kill-server").Run() })

	store, err := state.Open(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	newServer := func() *httptest.Server {
		d := tmux.New("owner", tmux.WithBinary(mux), tmux.WithBareExec(),
			tmux.WithRecordRoot(filepath.Join(root, "rec")), tmux.WithProcessSessionsRoot(filepath.Join(root, "proc")),
			tmux.WithState(store))
		svc := service.New("owner")
		if err := svc.RegisterLocalDriver(tmux.DefaultRuntime, d); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(service.NewMux(svc, service.Config{Principals: []service.Principal{{Name: "tester", Token: "tok",
			Grants: []service.Grant{service.GrantRead, service.GrantCreate, service.GrantSend, service.GrantInterrupt,
				service.GrantClose, service.GrantRecord, service.GrantHumanRelay}}}}))
		t.Cleanup(srv.Close)
		return srv
	}
	srv := newServer()
	call := func(srv *httptest.Server, method, p string, body any) (int, []byte) {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+p, rd)
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Idempotency-Key", "k1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, p, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	code, b := call(srv, "POST", "/v1/machines/owner/sessions", map[string]any{"cwd": filepath.Join(root, "cwd"), "name": "spike", "runtime": string(tmux.DefaultRuntime)})
	if code >= 300 {
		t.Fatalf("create %d %s", code, b)
	}
	var sess fleet.Session
	json.Unmarshal(b, &sess)
	base := "/v1/machines/owner/sessions/" + string(sess.ID)
	wait := func(what string, ok func() (bool, string)) {
		deadline := time.Now().Add(20 * time.Second)
		for {
			done, last := ok()
			if done {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("waiting for %s: %s", what, last)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	idle := func() (bool, string) {
		_, b := call(srv, "GET", base, nil)
		var s fleet.Session
		json.Unmarshal(b, &s)
		return s.State.Status == fleet.StatusIdle, string(b)
	}
	wait("first idle", idle)
	code, b = call(srv, "POST", base+"/input", map[string]any{"text": "first of all"})
	var first fleet.DeliveryReceipt
	json.Unmarshal(b, &first)
	if code != 200 || first.Outcome != fleet.OutcomeQueued {
		t.Fatalf("first send %d %s", code, b)
	}
	wait("idle after first", idle)
	code, b = call(srv, "POST", base+"/input", map[string]any{"text": "hello there"})
	var rcpt fleet.DeliveryReceipt
	json.Unmarshal(b, &rcpt)
	if code != 200 || rcpt.Outcome != fleet.OutcomeQueued || !strings.Contains(rcpt.Reason, "the runtime's own transcript recorded this exact text") {
		t.Fatalf("send %d %s", code, b)
	}
	wait("idle after", idle)
	code, rec1 := call(srv, "GET", base+"/record", nil)
	_, turns := call(srv, "GET", base+"/turns", nil)
	if code != 200 {
		t.Fatalf("record %d %s", code, rec1)
	}
	srv.Close()
	srv2 := newServer()
	call(srv2, "GET", "/v1/sessions", nil)
	code, rec3 := call(srv2, "GET", base+"/record", nil)
	var p1, p3 fleet.RecordPage
	json.Unmarshal(rec1, &p1)
	json.Unmarshal(rec3, &p3)
	m1, _ := json.Marshal(p1.Messages)
	m3, _ := json.Marshal(p3.Messages)
	if code != 200 || !bytes.Equal(m1, m3) || len(p1.Messages) != 4 {
		t.Fatalf("restart read %d\nfirst %s\nafter %s", code, rec1, rec3)
	}
	if n == 0 {
		t.Logf("record %s\nturns %s\nreason %s", rec1, turns, rcpt.Reason)
	}
	t.Logf("case took %s", time.Since(start))
}
