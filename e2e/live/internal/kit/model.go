package kit

import (
	"sort"
	"strings"
)

// ModelChoice records the model a cell will use and the rule that chose it, so
// the report says why — a surprising choice is then a config fact, not a
// mystery.
type ModelChoice struct {
	Model string
	Rule  string // "env", "cheap", "default", or "" when none was found
}

// modelAliases are the cheap-model hints the plan names. A model id must
// contain one of these as a whole token to qualify, so `gemini` is not `mini`.
var modelAliases = []string{"haiku", "nano", "mini", "flash", "lite"}

// aliasSeparators split a model id into tokens. They are every separator the
// catalogue has used, plus `/` so a provider prefix is never itself a token.
const aliasSeparators = "-_ .:/"

// ChooseModel applies the plan's rules in order: an explicit override, then
// the cheapest alias a usable provider offers, then the runtime's declared
// default. An empty result means the caller should skip with a reason.
func ChooseModel(override string, row Models, creds []Credential) ModelChoice {
	if override != "" {
		return ModelChoice{Model: override, Rule: "env"}
	}
	if m, ok := cheapestModel(row.IDs, creds); ok {
		return ModelChoice{Model: m, Rule: "cheap"}
	}
	if row.Default != nil && *row.Default != "" {
		return ModelChoice{Model: *row.Default, Rule: "default"}
	}
	return ModelChoice{}
}

// cheapestModel returns the shortest, then lexically-first, model id among
// those whose provider credential is usable and which carry a cheap alias as a
// whole token. It is deterministic so a report is reproducible.
func cheapestModel(ids []string, creds []Credential) (string, bool) {
	var hits []string
	for _, id := range ids {
		if !providerUsable(id, creds) {
			continue
		}
		if !hasAliasToken(id) {
			continue
		}
		hits = append(hits, id)
	}
	if len(hits) == 0 {
		return "", false
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if len(hits[i]) != len(hits[j]) {
			return len(hits[i]) < len(hits[j])
		}
		return hits[i] < hits[j]
	})
	return hits[0], true
}

// providerUsable reports whether the model id's provider has a usable
// credential. An id with no `provider/` prefix cannot be attributed, so it is
// allowed through rather than dropped.
func providerUsable(id string, creds []Credential) bool {
	provider, _, ok := strings.Cut(id, "/")
	if !ok || provider == "" {
		return true
	}
	for _, c := range creds {
		if c.Provider == provider && c.State == "usable" {
			return true
		}
	}
	return false
}

// hasAliasToken reports whether the model part of an id (everything after the
// provider) contains a cheap alias as a whole token.
func hasAliasToken(id string) bool {
	part := id
	if _, after, ok := strings.Cut(id, "/"); ok {
		part = after
	}
	tokens := strings.FieldsFunc(strings.ToLower(part), func(r rune) bool {
		return strings.ContainsRune(aliasSeparators, r)
	})
	for _, t := range tokens {
		for _, a := range modelAliases {
			if t == a {
				return true
			}
		}
	}
	return false
}
