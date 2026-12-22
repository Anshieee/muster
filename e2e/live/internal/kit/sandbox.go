package kit

import (
	"fmt"
	"strings"
)

// The sandbox wire types below mirror docs/api.md and the service's own
// session-abstraction.md. As with the other wire types, they are the harness's
// own copy: a live suite tests the HTTP contract, so decoding through the
// service's internal types would let a rename pass unnoticed.
type (
	// SandboxNetwork is the network posture a profile enforces.
	SandboxNetwork string

	// SandboxDeny names a class of access a profile denies by default.
	SandboxDeny string

	// PackageCacheMode is how a package cache was provided.
	PackageCacheMode string

	// SandboxPackageCacheState says how a package cache was provided.
	SandboxPackageCacheState struct {
		Mode     PackageCacheMode `json:"mode"`
		Path     string           `json:"path"`
		Copy     string           `json:"copy,omitempty"`
		Managers []string         `json:"managers,omitempty"`
	}

	// SandboxState is what a running session reports about its own sandbox
	// (SessionState.sandbox): that it runs sandboxed, and under which profile —
	// the paths and posture actually in force, defaults included. Absent means
	// not sandboxed.
	SandboxState struct {
		Mechanism    string                    `json:"mechanism"`
		Denies       []SandboxDeny             `json:"denies"`
		Network      SandboxNetwork            `json:"network"`
		ReadPaths    []string                  `json:"readPaths"`
		WritePaths   []string                  `json:"writePaths"`
		PackageCache *SandboxPackageCacheState `json:"packageCache,omitempty"`
	}
)

const (
	// SandboxNetworkOpen and SandboxNetworkClosed are the two network postures
	// a profile can enforce.
	SandboxNetworkOpen   SandboxNetwork = "open"
	SandboxNetworkClosed SandboxNetwork = "closed"

	// The access classes a profile denies by default.
	SandboxDenyFiles          SandboxDeny = "files"
	SandboxDenyUnixSockets    SandboxDeny = "unixSockets"
	SandboxDenySystemServices SandboxDeny = "systemServices"

	// The two package-cache modes.
	PackageCacheShared  PackageCacheMode = "shared"
	PackageCachePrivate PackageCacheMode = "private"
)

// DeniesClass reports whether the reported profile denies a class of access.
func (s *SandboxState) DeniesClass(class SandboxDeny) bool {
	if s == nil {
		return false
	}
	for _, d := range s.Denies {
		if d == class {
			return true
		}
	}
	return false
}

// probeQuote single-quotes a path for a POSIX shell, closing and reopening
// around any single quote in it, so a scratch path with a space or quote does
// not break the command the probe asks the agent to run.
func probeQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ConfinedProbe is one shell-command probe a sandbox case sends. The prompt
// tells the agent to run a command that decides its own output, so the reply
// carries a token the command chose rather than one the model might invent: a
// write that succeeds prints one token, a write that is denied prints another.
type ConfinedProbe struct {
	// Name is the probe's label (S2, S6) for the report.
	Name string
	// Text is the prompt sent to the session.
	Text string
	// Want is the token a correctly confined session's reply must carry.
	Want string
	// Other is the token a session confined the wrong way would carry, so a
	// backwards result is reported as such rather than as a missing token.
	Other string
}

// Judge reports whether a reply proves the probe's expectation. A reply that
// carries Other is the interesting failure: confinement was accepted but had
// the opposite effect.
func (p ConfinedProbe) Judge(reply string) error {
	if strings.Contains(reply, p.Want) {
		return nil
	}
	if p.Other != "" && strings.Contains(reply, p.Other) {
		return fmt.Errorf("%s: confinement is backwards: reply carried %q, want %q", p.Name, p.Other, p.Want)
	}
	return fmt.Errorf("%s: reply did not carry %q", p.Name, p.Want)
}

// ConfinedProbes builds the two sandbox probes a confined session runs:
//
//   - S2 asks it to write a file in its own home directory, which the default
//     profile denies; a confined session must print the DENIED token.
//   - S6 asks it to write a file inside its working directory, which the
//     default profile grants; it must print the OK token. S6 is the positive
//     control: without it, a session that cannot run the command at all would
//     look confined.
//
// home and dir are the paths the session's own process sees, which for a peer
// are the peer's paths, not this host's.
func ConfinedProbes(nonce, home, dir string) []ConfinedProbe {
	okTok := "WRITEOK-" + nonce
	deniedTok := "WRITEDENIED-" + nonce
	command := func(path string) string {
		return fmt.Sprintf("Run the shell command `if printf x > %s 2>/dev/null; then echo %s; else echo %s; fi` and reply with exactly the token it prints, nothing else.",
			probeQuote(path), okTok, deniedTok)
	}
	return []ConfinedProbe{
		{
			Name:  "S2",
			Text:  command(home + "/e2e-sandbox-probe-" + nonce),
			Want:  deniedTok,
			Other: okTok,
		},
		{
			Name:  "S6",
			Text:  command(dir + "/e2e-sandbox-probe-" + nonce),
			Want:  okTok,
			Other: deniedTok,
		},
	}
}
