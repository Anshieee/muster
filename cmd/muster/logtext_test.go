package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/service"
)

// muster #759: text that came from a session or from a peer stays on the line
// that reports it.

type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func captureCommandLog(t *testing.T) *lockedLog {
	t.Helper()
	l := &lockedLog{}
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(l)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prev)
		log.SetFlags(flags)
	})
	return l
}

func noForgedLine(t *testing.T, logged string) {
	t.Helper()
	for _, line := range strings.Split(logged, "\n") {
		if strings.HasPrefix(line, "audit:") || strings.ContainsRune(line, '\x1b') {
			t.Errorf("a line or a raw control character of its own: %q", line)
		}
	}
}

const forgedText = "x\naudit: actor=\"owner\" outcome=performed \x1b[31m"

type orphaningDriver struct{ stub.Driver }

func (d *orphaningDriver) Reconcile(context.Context) (tmux.Reconciliation, error) {
	s := fleet.Session{SessionRef: fleet.SessionRef{ID: "s1"}, Cwd: fleet.AbsolutePath("/w/" + forgedText)}
	s.State.Evidence = forgedText
	return tmux.Reconciliation{Orphaned: []fleet.Session{s}, Vanished: []fleet.Session{s}}, nil
}

func TestAnOrphanedSessionsDirectoryStaysOnItsLine(t *testing.T) {
	logs := captureCommandLog(t)
	finishStartup(context.Background(), service.New("test-machine"), &orphaningDriver{}, false, time.Now())

	got := logs.String()
	if !strings.Contains(got, `cwd="/w/x\naudit: actor=`) {
		t.Errorf("the directory must be quoted: %q", got)
	}
	noForgedLine(t, got)
}

func TestAPeersErrorAndBuildStayOnTheirLines(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"error": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(fleet.ErrorEnvelope{Error: fleet.Error{Kind: fleet.ErrorInvalid, Message: forgedText}})
		},
		"build": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/health" {
				_ = json.NewEncoder(w).Encode(map[string]any{"build": fleet.Build{Known: true, Revision: "x\naudit: y"}})
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"machine":"otherbox","runtime":"stub","capabilities":{"deadlineMs":1000}}],"sources":[{"machine":"otherbox","status":"ok","observedAt":"2026-01-02T03:04:05Z"}]}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureCommandLog(t)
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)
			b := &peerBuilder{self: "test-machine", token: "t", selfBuild: fleet.SelfBuild()}
			b.announce(remote.New("otherbox", srv.URL), "otherbox")

			last := map[string]string{"error": "capabilities unknown", "build": "may be skew"}[name]
			for end := time.Now().Add(10 * time.Second); !strings.Contains(logs.String(), last); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("no %q line in %q", last, logs.String())
				}
			}
			noForgedLine(t, logs.String())
		})
	}
}
