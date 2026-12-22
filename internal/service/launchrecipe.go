package service

import (
	"bytes"
	"encoding/json"
	"slices"

	fleet "github.com/futurelastic/muster"
)

// This file keeps the recipe of a launch (muster #713): how a create through
// this service started a session, in the terms a later resume needs to start it
// the same way. It is the half of a launch record that neither a listing nor the
// session itself can teach — the caller's environment by NAME, the model and
// effort asked for, and the sandbox the create ended up with.
//
// It is deliberately not an API: it rides beside launchFacts (history.go) and is
// read back for a relaunch (#714) and by the session view that shows a session's
// model and effort (#611). No create request and no response carries it.

// launchRecipe is how a create launched a session (muster #713).
//
// EnvNames are the names of the caller's environment variables, never their
// values: the same rule a driver's own record follows (`revive.go`, #282), so
// that a recipe travelling through the history store or a peer never carries a
// secret. Model and Effort are the create's own hints, kept here so #611 reads
// them from one place rather than storing them again.
//
// Sandbox is the sandbox the create ended up with. Because a machine's own
// createPolicy (#438) runs before carryResumeLaunch builds this recipe, the
// caller's original ask is not reconstructible from here — so when a machine
// rule could have decided the sandbox, SandboxByPolicy says so instead of the
// record pretending the caller asked for what a policy gave. A reader that sees
// the flag treats the stored sandbox as "what this machine would do again",
// not as "what the caller asked for".
type launchRecipe struct {
	EnvNames []string `json:"envNames,omitempty"`
	Model    string   `json:"model,omitempty"`
	Effort   string   `json:"effort,omitempty"`

	Sandbox *fleet.SandboxSpec `json:"sandbox,omitempty"`
	// SandboxByPolicy records that this machine's createPolicy had a sandbox
	// rule for this create (muster #438), so the stored sandbox may be the
	// machine's rather than the caller's. It is true whether the rule was
	// applied or only would have been (a default a runtime could not enforce is
	// not applied), because "may have changed" is exactly what a reader must not
	// guess about.
	SandboxByPolicy bool `json:"sandboxByPolicy,omitempty"`
}

// empty reports whether the recipe would carry nothing, so a create with no
// environment, no model, no effort and no sandbox records no recipe at all
// rather than an empty object every launch record would have to distinguish
// from an unrecorded one.
func (r *launchRecipe) empty() bool {
	return len(r.EnvNames) == 0 && r.Model == "" && r.Effort == "" &&
		r.Sandbox == nil && !r.SandboxByPolicy
}

// recipeFor builds the recipe of a create this machine serves (muster #713).
//
// It is called from carryResumeLaunch, after the machine's own policies have
// run, so the sandbox it records is the one the create ended up with; the
// caller's original ask is past by then, which is what SandboxByPolicy exists
// to say. Nil when the recipe would carry nothing.
func (s *Service) recipeFor(runtime fleet.RuntimeId, body *createSessionBody) *launchRecipe {
	r := &launchRecipe{
		EnvNames: envNames(body.Env),
		Model:    body.Model,
		Effort:   body.Effort,
	}
	if body.Sandbox != nil {
		sb := cloneSandbox(*body.Sandbox)
		r.Sandbox = &sb
	}
	// The same match every create policy uses (sandboxpolicy.go,
	// packagecachepolicy.go): the runtime is passed separately, the rest of the
	// spec is what a rule's scope reads.
	match := fleet.SessionSpec{Agent: body.Agent, Marker: body.Marker, AgentSpec: body.AgentSpec}
	if _, ok := s.createPolicySnapshot().SandboxFor(runtime, match); ok {
		r.SandboxByPolicy = true
	}
	if r.empty() {
		return nil
	}
	return r
}

// envNames returns the sorted names of env, never its values (muster #713). The
// driver's own record keeps the same and nothing else (#282), so a recipe is safe
// to persist and to hand to a peer.
func envNames(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	names := make([]string, 0, len(env))
	for k := range env {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

// recipeEqual reports whether two recipes describe the same launch, so a sighting
// that reports no change is not mistaken for a reason to write a launch record
// again — the same test syncLaunchLocked already applies to mode and settings.
func recipeEqual(a, b *launchRecipe) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !slices.Equal(a.EnvNames, b.EnvNames) || a.Model != b.Model || a.Effort != b.Effort ||
		a.SandboxByPolicy != b.SandboxByPolicy {
		return false
	}
	return sandboxEqual(a.Sandbox, b.Sandbox)
}

// sandboxEqual reports whether two sandboxes are the same profile. It compares
// the JSON the store would write, the same way settings are compared, so a field
// added to SandboxSpec later is covered without a second list here.
func sandboxEqual(a, b *fleet.SandboxSpec) bool {
	if a == nil || b == nil {
		return a == b
	}
	aj, aerr := json.Marshal(a)
	bj, berr := json.Marshal(b)
	return aerr == nil && berr == nil && bytes.Equal(aj, bj)
}
