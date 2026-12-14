package opencode

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/grant"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #532: each credential row says how much of its plan is used, or says
// plainly that it has no figure and why. These tests hold the view only; the read
// from the provider is tested in internal/grant.

type fakeUsage struct{ u grant.Usage }

func (f fakeUsage) Usage() grant.Usage { return f.u }

func withPlanUsage(u grant.Usage) func(*Driver) {
	return func(d *Driver) { d.planUsage = fakeUsage{u} }
}

func planRows(t *testing.T, d *Driver) (key, sub *fleet.PlanLimits) {
	t.Helper()
	for _, c := range d.Credentials() {
		if c.PlanLimits == nil {
			t.Fatalf("row %+v carries no planLimits: a client would read that as zero", c)
		}
		switch c.Kind {
		case fleet.CredentialAPIKey:
			key = c.PlanLimits
		case fleet.CredentialSubscription:
			sub = c.PlanLimits
		}
	}
	return key, sub
}

func TestPlanLimits_ASignInWithAReadingCarriesItsWindows(t *testing.T) {
	read := time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC)
	reset5 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	resetW := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	d := credDriver(nil, withGrantPhase(grant.PhaseOK, ""), withPlanUsage(grant.Usage{
		Available: true, FetchedAt: read,
		Windows: []grant.UsageWindow{
			{Window: "5h", UsedPercent: 37.5, ResetsAt: reset5},
			{Window: "weekly", UsedPercent: 80, ResetsAt: resetW},
			{Window: "codex-weekly", UsedPercent: 12, ResetsAt: resetW},
		},
	}))
	_, sub := planRows(t, d)
	if sub == nil || !sub.Available || sub.Reason != "" {
		t.Fatalf("planLimits = %+v, want available with no reason", sub)
	}
	if len(sub.Windows) != 3 || sub.Windows[0].Window != "5h" || sub.Windows[0].UsedPercent != 37.5 ||
		!sub.Windows[0].ResetsAt.Equal(reset5) || sub.Windows[2].Window != "codex-weekly" {
		t.Fatalf("windows = %+v", sub.Windows)
	}
	if sub.FetchedAt == nil || !sub.FetchedAt.Equal(read) {
		t.Fatalf("fetchedAt = %v, want %v", sub.FetchedAt, read)
	}
	raw, _ := json.Marshal(sub)
	if !strings.Contains(string(raw), `"resetsAt":"2026-12-14T10:00:00Z"`) || !strings.Contains(string(raw), `"usedPercent":37.5`) {
		t.Fatalf("wire form = %s", raw)
	}
}

func TestPlanLimits_WhatHasNoFigureSaysNotAvailableAndWhy(t *testing.T) {
	key := []sessionenv.Entry{{Name: openaiKeyEnv, FromFile: keyFile(t, "sk-KEY")}}
	cases := []struct {
		name string
		d    *Driver
		kind fleet.CredentialKind
		want string // a fragment of the reason
	}{
		{"an API key has no plan", credDriver(key), fleet.CredentialAPIKey, "no subscription plan"},
		{"a sign-in the service reads no usage for", credDriver(nil, withGrantPhase(grant.PhaseOK, "")), fleet.CredentialSubscription, "does not read"},
		{"a signed-out sign-in", credDriver(nil, withGrantPhase(grant.PhaseSignedOut, "no sign-in"),
			withPlanUsage(grant.Usage{Available: true, Windows: []grant.UsageWindow{{Window: "5h"}}})), fleet.CredentialSubscription, "not usable"},
		{"a revoked sign-in", credDriver(nil, withGrantPhase(grant.PhaseRevoked, "refused"),
			withPlanUsage(grant.Usage{})), fleet.CredentialSubscription, "not usable"},
		{"the provider's answer could not be read", credDriver(nil, withGrantPhase(grant.PhaseOK, ""),
			withPlanUsage(grant.Usage{Reason: "the provider's usage endpoint answered HTTP 503"})), fleet.CredentialSubscription, "HTTP 503"},
		{"nothing read yet", credDriver(nil, withGrantPhase(grant.PhaseOK, ""),
			withPlanUsage(grant.Usage{})), fleet.CredentialSubscription, "not read"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, sub := planRows(t, tc.d)
			got := sub
			if tc.kind == fleet.CredentialAPIKey {
				got = key
			}
			if got == nil || got.Available || len(got.Windows) != 0 || got.FetchedAt != nil {
				t.Fatalf("planLimits = %+v, want not available with no windows", got)
			}
			if !strings.Contains(got.Reason, tc.want) {
				t.Fatalf("reason = %q, want it to mention %q", got.Reason, tc.want)
			}
		})
	}
}

func TestPlanLimits_AKeyAndASignInForOneProviderEachSayTheirOwn(t *testing.T) {
	d := credDriver([]sessionenv.Entry{{Name: openaiKeyEnv, FromFile: keyFile(t, "sk-KEY")}},
		withGrantPhase(grant.PhaseOK, ""),
		withPlanUsage(grant.Usage{Available: true, FetchedAt: time.Now(),
			Windows: []grant.UsageWindow{{Window: "5h", UsedPercent: 1, ResetsAt: time.Now()}}}))
	key, sub := planRows(t, d)
	if key == nil || key.Available {
		t.Fatalf("the API key's planLimits = %+v, want not available", key)
	}
	if sub == nil || !sub.Available {
		t.Fatalf("the sign-in's planLimits = %+v, want available", sub)
	}
}

// muster #578: under a provider policy that does not permit openai, no session
// can use the sign-in, so the plan's usage is not read and the row says why.
func TestPlanLimits_APolicyThatRulesOutOpenAIHasNoFiguresAndSaysSo(t *testing.T) {
	d := credDriver(nil, withPolicy("deepseek"), withGrantPhase(grant.PhaseOK, ""),
		withPlanUsage(grant.Usage{Available: true, FetchedAt: time.Now(),
			Windows: []grant.UsageWindow{{Window: "5h", UsedPercent: 1, ResetsAt: time.Now()}}}))
	got := d.subscriptionPlanLimits(fleet.RuntimeGrant{Provider: grant.ProviderOpenAI, State: fleet.GrantOK})
	if got == nil || got.Available || len(got.Windows) != 0 || got.FetchedAt != nil {
		t.Fatalf("planLimits = %+v, want not available with no windows", got)
	}
	if !strings.Contains(got.Reason, "provider policy") || !strings.Contains(got.Reason, "openai") {
		t.Fatalf("reason = %q, want it to say the provider policy does not permit openai", got.Reason)
	}
}

func TestPlanLimits_NoTokenLeavesWithTheFigures(t *testing.T) {
	// newFakeGrants("X") hands out the access token "X".
	d := credDriver(nil, withGrantPhase(grant.PhaseOK, ""), withPlanUsage(grant.Usage{
		Available: true, FetchedAt: time.Now(),
		Windows: []grant.UsageWindow{{Window: "5h", UsedPercent: 3, ResetsAt: time.Now()}},
	}))
	raw := mustJSON(t, d.Credentials())
	if strings.Contains(raw, `"X"`) || strings.Contains(raw, "Bearer") {
		t.Fatalf("a credential reached the wire: %s", raw)
	}
}
