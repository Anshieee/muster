package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/grant"
)

// muster #578: the plan-usage poller starts only when the provider policy
// permits openai. Under any other policy no request carrying the sign-in's
// access token may leave the service.

type countingUsageSource struct{ calls atomic.Int32 }

func (s *countingUsageSource) Access(context.Context) (grant.Access, error) {
	s.calls.Add(1)
	return grant.Access{Token: "tok-SECRET"}, nil
}

func usageServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"rate_limit":{"primary_window":{"used_percent":1,"limit_window_seconds":18000,"reset_after_seconds":60}}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPlanUsagePoller_APolicyThatRulesOutOpenAIStartsNothing(t *testing.T) {
	var hits atomic.Int32
	srv := usageServer(t, &hits)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &countingUsageSource{}

	p, wait := startPlanUsagePoller(ctx, src, []string{"deepseek"},
		grant.WithUsageEndpoint(srv.URL), grant.WithUsageInterval(10*time.Millisecond))
	if p != nil {
		t.Fatal("a poller was started under a policy that does not permit openai")
	}
	time.Sleep(60 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Fatalf("made %d usage requests under a policy that rules out openai", n)
	}
	if n := src.calls.Load(); n != 0 {
		t.Fatalf("read the sign-in %d times under a policy that rules out openai", n)
	}
	wait()
}

func TestPlanUsagePoller_APolicyThatPermitsOpenAIRuns(t *testing.T) {
	var hits atomic.Int32
	srv := usageServer(t, &hits)
	ctx, cancel := context.WithCancel(context.Background())
	src := &countingUsageSource{}

	p, wait := startPlanUsagePoller(ctx, src, []string{"openai"},
		grant.WithUsageEndpoint(srv.URL), grant.WithUsageInterval(10*time.Millisecond))
	if p == nil {
		t.Fatal("no poller was started under a policy that permits openai")
	}
	deadline := time.Now().Add(2 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	wait()
	if hits.Load() == 0 {
		t.Fatal("a policy that permits openai made no usage request")
	}
}
