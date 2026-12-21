package main

import (
	"fmt"
	"strings"

	"github.com/futurelastic/muster/internal/sessionenv"
)

// checkSessionEnvFiles answers the sessionenv.files row (muster #487): which
// optional sessionEnv entries read from a file hold a file that is there and
// unusable.
//
// An optional entry is allowed to have no value, and a create goes on without
// it. That is the right answer when the file does not exist and the wrong thing
// to leave unsaid when the file is there but empty, or holds a value with an
// interior newline or a NUL, or cannot be read: the operator sees only a
// downstream symptom, a session that starts without a variable it was meant to
// have. Each create logs one line for it; this row is the same fact read before
// any create, so a pretty-printed value is found when the file is written and
// not hours later.
//
// The question is asked of sessionenv.CheckFile, the function a create's own
// answer comes from, so the row cannot say "usable" about a file a create then
// leaves out. A file that does not exist is not a finding: the row passes and
// says how many such entries there are. Every entry is judged whatever its
// appliesTo, because a file is unusable for every session it could reach.
//
// A required entry is not judged here: a create naming one is refused outright
// (the operator is told on the first one), and this row is about the case where
// nobody is told. The exception is a templated entry (muster #647), which has
// one file per agent and cannot be refused at startup, so its folder is listed
// and its agent files are judged whatever the entry's Required: this row says
// how many are present and which are unusable, naming the agents and never the
// folder (sessionenv.AgentFiles and CheckFile both keep the path out). Like
// every row it names no path and no value, only the variable, an agent name and
// a reason that hold none. It reads each file but keeps none of what it reads.
// No row on a machine with no such entry, and none when the config file did not
// load (cfg is nil), so a report from one is unchanged.
func checkSessionEnvFiles(cfg *fileConfig) (doctorRow, bool) {
	if cfg == nil {
		return doctorRow{}, false
	}
	row := doctorRow{ID: "sessionenv.files", Refs: []int{487, 647}}
	checked, absent := 0, 0
	var names, reasons []string

	// The templated (muster #647) entries, aggregated separately: their files
	// are per agent, so they are counted per file and named by agent, never by
	// folder.
	templatedEntries := 0
	agentFiles, agentBad := 0, 0
	var agentReasons []string

	for _, e := range cfg.sessionEnv() {
		if e.FromFile == "" {
			continue
		}
		if sessionenv.TemplatedFromFile(e.FromFile) {
			findings := sessionenv.AgentFiles(e.FromFile)
			if findings == nil {
				// No single folder to list (the placeholder is in a directory
				// component) or it cannot be read: nothing this row can say.
				continue
			}
			templatedEntries++
			agentFiles += len(findings)
			for _, f := range findings {
				if f.State == sessionenv.FileUsable {
					continue
				}
				agentBad++
				agentReasons = append(agentReasons, e.Name+": agent "+f.Agent+": "+f.Reason)
			}
			continue
		}
		if e.Required {
			continue
		}
		checked++
		switch state, reason := sessionenv.CheckFile(e.FromFile); state {
		case sessionenv.FileAbsent:
			absent++
		case sessionenv.FileUnusable:
			names = append(names, e.Name)
			reasons = append(reasons, e.Name+": "+reason)
		}
	}

	if checked == 0 && templatedEntries == 0 {
		return doctorRow{}, false
	}

	var summary, detail string
	if checked > 0 {
		switch {
		case len(names) > 0:
			summary = fmt.Sprintf("%d optional sessionEnv file(s) are present but unusable — creates start without %s",
				len(names), strings.Join(names, ", "))
			detail = strings.Join(reasons, "; ") + ". A fromFile value must be one line: not empty, with no " +
				"interior newline or NUL. A longer value does not belong in sessionEnv " +
				"(opencode.agents holds multi-line agent definitions). A file that does not exist is not " +
				"reported, because an optional entry may be absent"
		default:
			summary = fmt.Sprintf("%d optional sessionEnv file(s) checked: none is present but unusable", checked)
			if absent > 0 {
				summary += fmt.Sprintf("; %d absent, which an optional entry allows", absent)
			}
		}
	}
	if templatedEntries > 0 {
		var clause string
		if agentBad > 0 {
			clause = fmt.Sprintf("%d agent file(s) across %d templated sessionEnv entry(ies): %d usable, %d unusable",
				agentFiles, templatedEntries, agentFiles-agentBad, agentBad)
		} else {
			clause = fmt.Sprintf("%d agent file(s) across %d templated sessionEnv entry(ies), none unusable",
				agentFiles, templatedEntries)
		}
		if summary == "" {
			summary = clause
		} else {
			summary += "; " + clause
		}
		if len(agentReasons) > 0 {
			if detail == "" {
				detail = strings.Join(agentReasons, "; ")
			} else {
				detail += "; " + strings.Join(agentReasons, "; ")
			}
		}
	}
	row.Summary = summary
	row.Detail = detail
	if len(names) > 0 || agentBad > 0 {
		row.Status = statusWarn
	} else {
		row.Status = statusPass
	}
	return row, true
}
