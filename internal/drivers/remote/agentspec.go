package remote

import (
	"context"
	"fmt"
	"strings"

	fleet "github.com/futurelastic/muster"
)

// requireAgentSpec refuses forwarding a create that carries a portable agent
// definition (muster #509) to a peer runtime that has not declared it translates
// one — requireSandbox's pattern, with the same failure behind it: a peer on an
// older build ignores a create-body field it does not know, answers 201, and
// starts a session that follows NONE of the definition (no prompt, no knowledge,
// no access) while the caller believes it does.
//
// muster #631: the same holds for each optional part of a definition, which a peer
// declares on its own (agentSpecParts). A peer that translates definitions and
// predates a part would start the session without that part.
//
// The evidence is the peer's own row for the runtime the create names, which is
// where supportsAgentSpec lives (it is per runtime, not per machine). Only a
// positive cached answer is trusted; anything else is asked again, so a peer that
// has since been upgraded is not refused on stale evidence. A peer that cannot be
// asked refuses the create: sending it blind is the outcome this exists to stop.
//
// A definition that names a plugin is never judged from the cache. A positive
// answer is kept for capabilityStaleness, and a peer rolled back within that time
// to a build without plugins would start the session without its guard.
func (d *Driver) requireAgentSpec(ctx context.Context, req fleet.Request, runtime fleet.RuntimeId, def fleet.AgentSpec) error {
	if len(def.Plugins) == 0 {
		if translates, missing := d.peerAgentSpec(runtime, def); translates && len(missing) == 0 {
			return nil
		}
	}
	if err := d.RefreshCapabilities(ctx, req); err != nil {
		return fmt.Errorf("remote: could not confirm %s translates an agentSpec, so the create was not sent: %w", d.machine, err)
	}
	translates, missing := d.peerAgentSpec(runtime, def)
	refused := func(message, advice string) error {
		reason, then := def.UnsupportedRefusal(advice)
		if then != "" {
			message += "; " + then
		}
		return &fleet.Error{Kind: fleet.ErrorUnsupported, Reason: reason, Message: message, Machine: d.machine}
	}
	switch {
	case !translates:
		return refused(fmt.Sprintf("peer %s does not translate an agentSpec for this runtime (an older build, or a runtime that cannot); "+
			"the create was not sent, because that peer would accept it and start a session that follows none of the "+
			"definition", d.machine), "name an agent it already knows with `agent` instead (#509)")
	case len(missing) > 0:
		return refused(fmt.Sprintf("peer %s does not declare that it translates %s for this runtime (an older build, or a runtime that cannot); "+
			"the create was not sent, because that peer would accept it and start a session without it (#631)",
			d.machine, strings.Join(missing, ", ")), "")
	}
	return nil
}

// peerAgentSpec reads the cached row for the runtime a create names: whether it
// declares supportsAgentSpec true, and which parts the definition uses that it does
// not declare. A create that names none goes to the peer's default runtime, which
// is the first row the peer listed — the same row Capabilities answers with.
func (d *Driver) peerAgentSpec(runtime fleet.RuntimeId, def fleet.AgentSpec) (translates bool, missing []string) {
	caps := d.Capabilities()
	if runtime != "" {
		found := false
		for _, row := range d.PeerRuntimes() {
			if row.Runtime == runtime {
				caps, found = row.Capabilities, true
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	return caps.SupportsAgentSpec != nil && *caps.SupportsAgentSpec, caps.AgentSpecParts.Missing(def)
}
