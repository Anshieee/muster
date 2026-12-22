package kit

import "testing"

func creds(state string, providers ...string) []Credential {
	var out []Credential
	for _, p := range providers {
		out = append(out, Credential{Provider: p, State: state})
	}
	return out
}

func strptr(s string) *string { return &s }

func TestChooseModelOverrideWins(t *testing.T) {
	got := ChooseModel("my-model", Models{IDs: []string{"haiku"}}, nil)
	if got.Model != "my-model" || got.Rule != "env" {
		t.Fatalf("override = %+v", got)
	}
}

func TestChooseModelCheapestAlias(t *testing.T) {
	row := Models{IDs: []string{"claude-sonnet-4", "claude-haiku-3", "some-nano-thing"}}
	got := ChooseModel("", row, nil)
	// "some-nano-thing" (15) is longer than "claude-haiku-3" (14).
	if got.Model != "claude-haiku-3" || got.Rule != "cheap" {
		t.Fatalf("cheap choice = %+v", got)
	}
}

func TestChooseModelAliasMustBeWholeToken(t *testing.T) {
	// `gemini` contains `mini` as a substring but not a token.
	row := Models{IDs: []string{"gemini-pro"}, Default: strptr("fallback")}
	got := ChooseModel("", row, nil)
	if got.Rule != "default" || got.Model != "fallback" {
		t.Fatalf("gemini was read as mini: %+v", got)
	}
}

func TestChooseModelProviderFilter(t *testing.T) {
	row := Models{IDs: []string{"anthropic/claude-haiku", "openai/gpt-mini"}}
	got := ChooseModel("", row, creds("usable", "openai"))
	if got.Model != "openai/gpt-mini" {
		t.Fatalf("provider filter failed: %+v", got)
	}
	// No usable provider at all: fall through to default.
	got = ChooseModel("", row, creds("signed-out", "openai", "anthropic"))
	if got.Rule != "" {
		t.Fatalf("expected no choice, got %+v", got)
	}
}

func TestChooseModelDefault(t *testing.T) {
	row := Models{IDs: []string{"big-model"}, Default: strptr("the-default")}
	if got := ChooseModel("", row, nil); got.Model != "the-default" || got.Rule != "default" {
		t.Fatalf("default = %+v", got)
	}
}

func TestChooseModelNone(t *testing.T) {
	if got := ChooseModel("", Models{IDs: []string{"big-model"}}, nil); got.Model != "" {
		t.Fatalf("expected no choice, got %+v", got)
	}
}

func TestCheapestTieBreakIsLexical(t *testing.T) {
	// Same length: lexical order decides, so the result is reproducible.
	row := Models{IDs: []string{"b-haiku", "a-haiku"}}
	if got := ChooseModel("", row, nil); got.Model != "a-haiku" {
		t.Fatalf("tie-break = %+v", got)
	}
}
