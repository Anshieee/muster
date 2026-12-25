package kit

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCheckRestartCommandRefusesKillsAndTheMultiplexer(t *testing.T) {
	for _, ok := range []string{
		"systemctl --user restart muster.service",
		"launchctl kickstart -k user/$(id -u)/com.futurelastic.muster",
	} {
		if err := CheckRestartCommand(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"kill 1234", "pkill muster", "/usr/bin/killall muster", "tmux kill-server",
		"systemctl --user kill muster.service", "echo x;kill -9 $(pgrep muster)",
		"sh -c 'pkill -f muster'", "launchctl KILL SIGTERM x",
	} {
		if err := CheckRestartCommand(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestDisruptiveTimeouts(t *testing.T) {
	floor, def, reserve := DisruptiveTimeouts(DefaultRestartWait)
	if floor != 45*time.Minute || def != 60*time.Minute || reserve != 8*time.Minute {
		t.Errorf("default wait: floor %s, default %s, reserve %s", floor, def, reserve)
	}
	floor, def, reserve = DisruptiveTimeouts(10 * time.Minute)
	if floor != 75*time.Minute || def != 90*time.Minute || reserve != 13*time.Minute {
		t.Errorf("10m wait: floor %s, default %s, reserve %s", floor, def, reserve)
	}
}

// restartFake is a service whose health a test drives: its start time, its
// build, and whether it listens at all.
type restartFake struct {
	t    *testing.T
	addr string

	mu      sync.Mutex
	started time.Time
	build   string
	runtime string
	srv     *http.Server
}

func newRestartFake(t *testing.T) *restartFake {
	f := &restartFake{t: t, started: time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC), build: "aaa", runtime: "available"}
	f.listen("127.0.0.1:0")
	t.Cleanup(f.stop)
	return f
}

func (f *restartFake) listen(addr string) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		f.t.Errorf("listen: %v", err)
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"epoch": "e1", "cursor": 7, "startedAt": f.started.Format(time.RFC3339Nano),
			"build": map[string]any{"known": true, "revision": f.build},
		})
	})
	mux.HandleFunc("/v1/runtimes", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{
			map[string]any{"machine": "alpha", "runtime": "opencode", "status": f.runtime},
		}})
	})
	srv := &http.Server{Handler: mux}
	f.mu.Lock()
	f.addr, f.srv = l.Addr().String(), srv
	f.mu.Unlock()
	go func() { _ = srv.Serve(l) }()
}

func (f *restartFake) stop() {
	f.mu.Lock()
	srv := f.srv
	f.mu.Unlock()
	_ = srv.Close()
}

// restarted is what a real restart changes.
func (f *restartFake) restarted() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = f.started.Add(time.Minute)
}

func (f *restartFake) restarter(command func(context.Context) ([]byte, error)) *Restarter {
	return &Restarter{
		Machine: "alpha", Service: NewClient("http://"+f.addr, "t", 0), Command: command,
		Wait: 400 * time.Millisecond, Poll: 10 * time.Millisecond, Runtimes: []RuntimeID{"opencode"},
	}
}

func TestRestartNeedsALaterStartedAt(t *testing.T) {
	f := newRestartFake(t)
	r := f.restarter(func(context.Context) ([]byte, error) { return nil, nil })
	res, err := r.Restart(context.Background())
	if err == nil || !strings.Contains(err.Error(), "start time") {
		t.Fatalf("a command that exits 0 and restarts nothing passed: %v", err)
	}
	if res.Restarted || !res.Up {
		t.Errorf("restarted = %v, up = %v; want false, true", res.Restarted, res.Up)
	}
}

func TestRestartWaitsThroughRefusedConnections(t *testing.T) {
	f := newRestartFake(t)
	var runs int
	r := f.restarter(func(context.Context) ([]byte, error) {
		runs++
		f.stop()
		go func() {
			time.Sleep(100 * time.Millisecond)
			f.restarted()
			f.listen(f.addr)
		}()
		return nil, nil
	})
	r.Wait = 3 * time.Second
	res, err := r.Restart(context.Background())
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if runs != 1 || !res.Restarted || !res.Up || res.After.StartedAt == res.Before.StartedAt {
		t.Errorf("runs %d, result %+v", runs, res)
	}
	if err := r.Verify(context.Background(), res.After); err != nil {
		t.Errorf("Verify after one restart: %v", err)
	}
	f.restarted()
	if err := r.Verify(context.Background(), res.After); err == nil {
		t.Errorf("a second start was not noticed")
	}
}

func TestRestartWaitsForTheRuntimes(t *testing.T) {
	f := newRestartFake(t)
	r := f.restarter(func(context.Context) ([]byte, error) {
		f.restarted()
		f.mu.Lock()
		f.runtime = "unavailable"
		f.mu.Unlock()
		return nil, nil
	})
	if _, err := r.Restart(context.Background()); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("a restart with its runtime missing passed: %v", err)
	}
}

func TestRestartRecoversOnceThenFails(t *testing.T) {
	// A command that fails both times: exactly two runs, and the service that
	// is gone is reported down.
	f := newRestartFake(t)
	var runs int
	r := f.restarter(func(context.Context) ([]byte, error) {
		runs++
		f.stop()
		return []byte("Failed to connect to bus"), errors.New("exit status 1")
	})
	res, err := r.Restart(context.Background())
	if err == nil || runs != 2 || res.Runs != 2 || res.Up {
		t.Fatalf("runs %d, result %+v, err %v", runs, res, err)
	}
	if !strings.Contains(res.Output, "bus") {
		t.Errorf("output = %q", res.Output)
	}

	// The second run brings it back: still a failure, but the service is up.
	g := newRestartFake(t)
	runs = 0
	r = g.restarter(func(context.Context) ([]byte, error) {
		if runs++; runs == 1 {
			return nil, errors.New("exit status 1")
		}
		g.restarted()
		return nil, nil
	})
	res, err = r.Restart(context.Background())
	if err == nil || runs != 2 || !res.Up || !res.Restarted {
		t.Fatalf("recovery: runs %d, result %+v, err %v", runs, res, err)
	}
}

func TestRestartFailsOnABuildChange(t *testing.T) {
	f := newRestartFake(t)
	r := f.restarter(func(context.Context) ([]byte, error) {
		f.restarted()
		f.mu.Lock()
		f.build = "bbb"
		f.mu.Unlock()
		return nil, nil
	})
	res, err := r.Restart(context.Background())
	if err == nil || !strings.Contains(err.Error(), "update") || !res.Up {
		t.Fatalf("result %+v, err %v", res, err)
	}
}

func TestForeignSessionsGuard(t *testing.T) {
	mine := Session{ID: "mine", Labels: map[string]string{"e2e-run": "run-1"}}
	other := Session{ID: "other"}
	theirs := Session{ID: "theirs", Labels: map[string]string{"e2e-run": "run-2"}}
	list := func(complete bool, items ...Session) *SessionList {
		return &SessionList{Items: items, Complete: complete}
	}

	if got, err := ForeignSessions(list(true, mine), "run-1", DisruptiveOnly); err != nil || len(got) != 0 {
		t.Errorf("only our own: %v, %v", got, err)
	}
	skips := func(name string, l *SessionList, mode, want string) {
		t.Helper()
		_, err := ForeignSessions(l, "run-1", mode)
		sk, ok := Skipped(err)
		if !ok || !strings.Contains(sk.Reason, want) {
			t.Errorf("%s: err = %v, want a skip mentioning %q", name, err, want)
		}
	}
	skips("others, flag 1", list(true, mine, other, other), DisruptiveOnly, "2 session(s)")
	skips("another run", list(true, mine, theirs), DisruptiveOnly, "another run")
	skips("another run, shared", list(true, other, theirs), DisruptiveShared, "another run")
	skips("incomplete", list(false, mine), DisruptiveShared, "incomplete")

	got, err := ForeignSessions(list(true, mine, other), "run-1", DisruptiveShared)
	if err != nil || len(got) != 1 || got[0].ID != "other" {
		t.Errorf("shared: %v, %v", got, err)
	}
}

func TestCompareOthers(t *testing.T) {
	at := func(id, status string) Session { return Session{ID: id, State: State{Status: status}} }
	before := []Session{at("a", "idle"), at("b", "idle"), at("c", "idle"), at("d", "unknown")}
	after := []Session{at("a", "working"), at("b", "unknown"), at("d", "unknown")}
	got := CompareOthers(before, after, map[string]bool{})
	if len(got) != 2 {
		t.Fatalf("problems = %v", got)
	}
	if got = CompareOthers(before, after, map[string]bool{"c": true}); len(got) != 1 || !strings.Contains(got[0], "unknown") {
		t.Errorf("with c closed: %v", got)
	}
}
