package compat

import (
	"encoding/json"
	"fmt"
	"io"
)

// WriteJSON writes the report as indented JSON with a trailing newline.
func WriteJSON(w io.Writer, r Report) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// WriteText writes the human form: one line per check, then the verdict.
// It states plainly when the run was partial, because a partial pass is not a
// certification.
func WriteText(w io.Writer, r Report) {
	cand := r.CheckedCandidate()
	fmt.Fprintf(w, "candidate  %s  version %s\n", cand.Path, cand.Version)
	if cand.Sha256 != "" {
		fmt.Fprintf(w, "           sha256 %s  arch %s\n", cand.Sha256, cand.Arch)
	}
	fmt.Fprintf(w, "checked by muster %s\n\n", describeBuild(r.ColabFleet))
	for _, c := range r.Checks {
		state := "pass"
		switch {
		case c.Error:
			state = "ERROR"
		case !c.Pass && isMust(c.Gate):
			state = "FAIL"
		case !c.Pass:
			state = "warn"
		}
		fmt.Fprintf(w, "%-5s %-4s %-12s %s\n", state, c.Gate, c.ID, c.Detail)
	}
	verdict := "PASS"
	if !r.Pass {
		verdict = "NOT CERTIFIED"
	}
	fmt.Fprintf(w, "\n%s — %d model turn(s), %d ms\n", verdict, r.Turns, r.DurationMs)
	if len(r.Only) > 0 {
		fmt.Fprintf(w, "partial run (--only %v): not a certification\n", r.Only)
	}
}

// describeBuild says which muster code ran the checks, and says so
// plainly when it cannot: an unstamped build, or one from a tree with
// uncommitted changes, has no identity a reader can rely on.
func describeBuild(b Build) string {
	v := b.Version
	if v == "" {
		v = "(unstamped)"
	}
	commit := b.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	out := v
	if commit != "" {
		out += " @ " + commit
	}
	if b.Modified {
		out += " + uncommitted changes"
	}
	return out
}
