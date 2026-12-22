//go:build live

package live

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// s6Listener is the harness's own HTTP listener for the S6 sandbox probe. The
// probe's oracle is whether a request arrived — the listener's log — not what
// the session replied, so the listener counts hits by the nonce in the path.
type s6Listener struct {
	srv  *http.Server
	ln   net.Listener
	port string

	mu   sync.Mutex
	hits map[string]int
}

// newS6Listener binds an ephemeral port on every interface, so a sandbox on
// another machine can reach it if the address routes.
func newS6Listener() (*s6Listener, error) {
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		return nil, err
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	l := &s6Listener{ln: ln, port: port, hits: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		l.add(strings.TrimPrefix(r.URL.Path, "/"))
		w.WriteHeader(http.StatusNoContent)
	})
	l.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = l.srv.Serve(ln) }()
	return l, nil
}

func (l *s6Listener) add(nonce string) {
	l.mu.Lock()
	l.hits[nonce]++
	l.mu.Unlock()
}

// count returns how many requests arrived for a nonce.
func (l *s6Listener) count(nonce string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.hits[nonce]
}

func (l *s6Listener) close() { _ = l.srv.Close() }

// listenerHost is the address a sandbox should dial to reach this harness's S6
// listener: the host of the entry URL, which the fleet already routes to. A
// loopback or unspecified host names no other machine, so a probe against it
// would prove nothing and it is reported as unusable ("").
func listenerHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	switch host := u.Hostname(); host {
	case "", "localhost", "127.0.0.1", "::1", "0.0.0.0":
		return ""
	default:
		return host
	}
}
