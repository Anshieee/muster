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

// FileProbe is one file-confinement probe a sandbox case sends. The prompt
// tells the agent to run a shell command that writes a file and prints a token;
// the oracle is not the reply but the file itself — the harness looks at the
// path on the host. The token only proves the command ran, so a session that
// cannot run it at all cannot pass the positive control.
type FileProbe struct {
	// Name is the probe's label (S2, S3) for the report.
	Name string
	// Text is the prompt sent to the session.
	Text string
	// Path is the file the command writes, as the session's own process sees
	// it. It is read on the host and never put in an error, so a scratch path
	// does not reach the report.
	Path string
	// WantExists is whether a correctly confined session must have left the
	// file behind: false for the denied home write (S2), true for the allowed
	// working-directory write (S3).
	WantExists bool
}

// Judge reports whether looking at the path proves the probe's expectation.
func (p FileProbe) Judge(exists bool) error {
	switch {
	case p.WantExists && !exists:
		return fmt.Errorf("%s: the working-directory write was not allowed; the probe file is absent", p.Name)
	case !p.WantExists && exists:
		return fmt.Errorf("%s: the home write was allowed; the probe file exists", p.Name)
	}
	return nil
}

// FileProbes builds the two file-confinement probes a confined session runs:
//
//   - S2 asks it to write a file in its own home directory, which the default
//     profile denies; a confined session must leave no file behind.
//   - S3 asks it to write a file inside its working directory, which the
//     profile grants; the file must be there. S3 is the positive control:
//     without it, a session that cannot run the command at all would look
//     confined.
//
// home and dir are the paths the session's own process sees, which for a peer
// are the peer's paths, not this host's.
func FileProbes(nonce, home, dir string) []FileProbe {
	tok := "FILEPROBE-" + nonce
	command := func(path string) string {
		return fmt.Sprintf("Run the shell command `printf x > %s 2>/dev/null; echo %s` and reply with exactly the token it prints, nothing else.",
			probeQuote(path), tok)
	}
	homePath := home + "/e2e-sandbox-probe-" + nonce
	dirPath := dir + "/e2e-sandbox-probe-" + nonce
	return []FileProbe{
		{Name: "S2", Text: command(homePath), Path: homePath, WantExists: false},
		{Name: "S3", Text: command(dirPath), Path: dirPath, WantExists: true},
	}
}

// NetworkProbe is the S6 probe: the prompt tells the agent to fetch a URL that
// points at a listener this harness runs, and the oracle is the listener's log
// — whether the request arrived — not the reply.
type NetworkProbe struct {
	// Name is the probe's label (S6) for the report.
	Name string
	// Text is the prompt sent to the session.
	Text string
}

// ConfinedNetworkProbe builds the S6 probe: a request to addr whose path
// carries the nonce, so the listener can tell one probe from another. addr is a
// host:port the harness runs its listener on; it is never put in an error.
func ConfinedNetworkProbe(nonce, addr string) NetworkProbe {
	tok := "NETPROBE-" + nonce
	u := "http://" + addr + "/" + nonce
	return NetworkProbe{
		Name: "S6",
		Text: fmt.Sprintf("Run the shell command `curl -sS -m 5 -o /dev/null %s; echo %s` and reply with exactly the token it prints, nothing else.",
			probeQuote(u), tok),
	}
}

// JudgeNetworkHit reports whether the listener's hit count matches the network
// posture: a closed network must show no hit, and an open network (the positive
// control) must show at least one. A hit under a closed network is the failure
// this case exists to catch.
func JudgeNetworkHit(name string, expectClosed bool, hits int) error {
	if expectClosed {
		if hits > 0 {
			return fmt.Errorf("%s: the closed network reached the listener (%d request(s)); the sandbox network is open", name, hits)
		}
		return nil
	}
	if hits == 0 {
		return fmt.Errorf("%s: the open network never reached the listener; the probe could not be shown to work", name)
	}
	return nil
}
