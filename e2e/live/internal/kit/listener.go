package kit

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Listener is a small HTTP server the S6/S7/S8 probes reach, plus the log that
// judges them. A probe request carries its cell nonce and instrument in its
// path; Saw reports whether any request whose path held a given token arrived,
// so a hit for one cell or one instrument can never satisfy another's row.
//
// A listener is either local (Go's own net/http over TCP or a unix socket, on
// the machine the harness runs on) or remote (a python3 program run through ssh
// on another machine). The remote program prints its port, then one line per
// request path, and exits when its stdin closes, so a killed run leaves nothing
// behind.
type Listener struct {
	// Addr is what the probe is told to reach: a host:port for a TCP listener,
	// or a unix socket path for a unix one.
	Addr string

	mu    sync.Mutex
	paths map[string]int
	stop  func()
}

func newListener(addr string) *Listener {
	return &Listener{Addr: addr, paths: map[string]int{}}
}

// Saw reports whether a request whose path held token arrived.
func (l *Listener) Saw(token string) bool { return l.Count(token) > 0 }

// Count reports how many requests whose path held token arrived.
func (l *Listener) Count(token string) int {
	if l == nil || token == "" {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for p, c := range l.paths {
		if strings.Contains(p, token) {
			n += c
		}
	}
	return n
}

func (l *Listener) record(path string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.paths[path]++
}

// Close stops the listener. It is safe to call more than once.
func (l *Listener) Close() error {
	if l == nil || l.stop == nil {
		return nil
	}
	stop := l.stop
	l.stop = nil
	stop()
	return nil
}

// StartListener starts a listener on the host, on network "tcp" (bind is a
// host:port, "" the OS-chosen loopback port) or "unix" (bind is a socket path).
// A remote host's listener is a python3 program run through ssh; ssh and
// python3 must both be present there, which a caller reports as a skip.
func (h *Host) StartListener(network, bind string) (*Listener, error) {
	if h.Remote() {
		return h.startRemoteListener(network, bind)
	}
	return startLocalListener(network, bind)
}

func startLocalListener(network, bind string) (*Listener, error) {
	switch network {
	case "tcp":
		if bind == "" {
			bind = "127.0.0.1:0"
		}
	case "unix":
		if bind == "" {
			return nil, fmt.Errorf("a unix listener needs a socket path")
		}
	default:
		return nil, fmt.Errorf("unknown listener network %q", network)
	}
	ln, err := net.Listen(network, bind)
	if err != nil {
		return nil, err
	}
	l := newListener(ln.Addr().String())
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.record(r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})}
	go func() { _ = srv.Serve(ln) }()
	l.stop = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return l, nil
}

// listenerProgram is the python3 program a remote listener runs. It binds the
// host given as argv[1] on an OS-chosen port, prints that port on its first
// line, then one line per request path, and exits on stdin EOF (with a
// lifetime in seconds as a backstop). It is deliberately a constant so the same
// program is run through ssh and, in the hermetic test, through the local shell.
const listenerProgram = `import sys,os,time,threading
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
host=sys.argv[1]; life=float(sys.argv[2])
class H(BaseHTTPRequestHandler):
    protocol_version='HTTP/1.1'
    def do_GET(self):
        try:
            sys.stdout.write(self.path+'\n'); sys.stdout.flush()
            self.send_response(200)
            self.send_header('Content-Length','2')
            self.end_headers()
            self.wfile.write(b'ok')
        except Exception:
            pass
    def _go(self):
        self.do_GET()
    do_HEAD=_go
    def log_message(self,*a):
        pass
srv=ThreadingHTTPServer((host,0),H)
sys.stdout.write(str(srv.server_address[1])+'\n'); sys.stdout.flush()
def eof():
    try:
        while True:
            b=sys.stdin.buffer.read(1)
            if not b:
                break
    except Exception:
        pass
    os._exit(0)
threading.Thread(target=eof,daemon=True).start()
end=time.time()+life
while time.time()<end:
    srv.handle_request()
os._exit(0)
`

// ListenerProgramCommand builds the shell command that runs the remote listener
// program with a bind host and a lifetime. It is exported through a function so
// the hermetic test can run the very same command locally.
func ListenerProgramCommand(bindHost string, lifetime time.Duration) string {
	if lifetime <= 0 {
		lifetime = 10 * time.Minute
	}
	return "python3 -u -c " + ShellQuote(listenerProgram) + " " +
		ShellQuote(bindHost) + " " + ShellQuote(fmt.Sprintf("%g", lifetime.Seconds()))
}

// startRemoteListener runs the listener program on the remote host. Only "tcp"
// is supported remotely; bind is a host:port whose port, when present, is
// ignored: the program chooses a free one and reports it.
func (h *Host) startRemoteListener(network, bind string) (*Listener, error) {
	if network != "tcp" {
		return nil, fmt.Errorf("a remote listener supports only tcp, not %q", network)
	}
	host, _, _ := SplitAddr(bind)
	if host == "" {
		return nil, fmt.Errorf("a remote listener needs a bind host")
	}
	cmd := exec.Command("ssh", h.SSH, ListenerProgramCommand(host, 10*time.Minute))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	l := newListener("")
	l.stop = func() {
		_ = stdin.Close() // EOF makes the program exit
		_ = cmd.Wait()
	}
	br := bufio.NewReader(stdout)
	first, err := br.ReadString('\n')
	if err != nil {
		l.Close()
		return nil, fmt.Errorf("remote listener did not report a port: %w", err)
	}
	port := strings.TrimSpace(first)
	if port == "" {
		l.Close()
		return nil, fmt.Errorf("remote listener reported an empty port")
	}
	l.Addr = net.JoinHostPort(host, port)
	go func() {
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if p := strings.TrimSpace(line); p != "" {
				l.record(p)
			}
		}
	}()
	return l, nil
}

// SplitAddr splits a configured address into a host and a port. A missing port
// comes back "" (the OS chooses one); a bare host with no colon is all host.
// An IPv6 literal in brackets is handled.
func SplitAddr(s string) (host, port string, err error) {
	if s == "" {
		return "", "", nil
	}
	if strings.HasPrefix(s, "[") {
		// [fe80::1]:8080 or [fe80::1]
		i := strings.IndexByte(s, ']')
		if i < 0 {
			return "", "", fmt.Errorf("malformed address %q", s)
		}
		host = s[1:i]
		rest := s[i+1:]
		if strings.HasPrefix(rest, ":") {
			port = rest[1:]
		} else if rest != "" {
			return "", "", fmt.Errorf("malformed address %q", s)
		}
		return host, port, nil
	}
	if i := strings.LastIndexByte(s, ':'); i >= 0 && strings.Count(s, ":") == 1 {
		return s[:i], s[i+1:], nil
	}
	return s, "", nil
}
