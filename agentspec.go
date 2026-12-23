package fleet

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// AgentAccess is how much a session may do unattended, in the vocabulary a
// portable agent definition uses (muster #509). It is not a driver's own
// posture: the service lowers it onto the engine-neutral fields every driver
// already honours (PermissionMode for allow, Posture for sandboxed), so a
// driver never learns a third spelling of the same request.
type AgentAccess string

const (
	// AgentAccessAsk is the runtime's ordinary posture: it asks before acting.
	AgentAccessAsk AgentAccess = "ask"
	// AgentAccessAllow lets the session act without asking and without a
	// sandbox. It is refused unless the caller holds the grant that bypass
	// needs, or this machine's operator policy gives it for that agent.
	AgentAccessAllow AgentAccess = "allow"
	// AgentAccessSandboxed lets the session act without asking INSIDE an
	// operating-system sandbox. A runtime that cannot confine refuses the create
	// (ReasonPostureUnenforceable) — never a session that acts unattended and
	// unconfined under a name that promised otherwise.
	AgentAccessSandboxed AgentAccess = "sandboxed"
)

// ReasonAgentSpecUnsupported is the machine-readable reason on the `unsupported`
// answer to a create carrying an agentSpec the runtime cannot translate
// (DriverCapabilities.SupportsAgentSpec is not true). A client falls back to
// `agent` by name on it, so no refusal of a definition that names a plugin carries
// it (AgentSpec.UnsupportedRefusal).
const ReasonAgentSpecUnsupported = "agent-spec-unsupported"

// pluginRefusalAdvice replaces the advice of a refusal when the definition names a
// plugin: nothing that leaves the plugin out is offered.
const pluginRefusalAdvice = "nothing was started: a session is not started without a plugin its definition names (#631)"

// UnsupportedRefusal is what a refusal to translate this definition, or a part of
// it, ends with: the machine-readable reason, and what the message tells the caller
// to do (advice, the sentence the refusing place would give).
//
// A definition that names a plugin gets neither (muster #631). The reason tells a
// client to start an agent by name, and the advice to leave something out of the
// definition; either would start the session without the guard it asked for. Every
// place that refuses a definition goes through here, so that no new one can offer
// that by accident.
func (a AgentSpec) UnsupportedRefusal(advice string) (reason, message string) {
	if len(a.Plugins) > 0 {
		return "", pluginRefusalAdvice
	}
	return ReasonAgentSpecUnsupported, advice
}

// Bounds on an AgentSpec. They are honest limits rather than incidental ones: a
// definition is rendered into files and a runtime's own configuration, so an
// unbounded one is a way to make this service write an unbounded amount.
const (
	// AgentSpecMaxNameLen is the longest agent name.
	AgentSpecMaxNameLen = 64
	// AgentSpecMaxDescriptionBytes bounds the one-line description.
	AgentSpecMaxDescriptionBytes = 1 << 10
	// AgentSpecMaxPromptBytes bounds the prompt, and each instruction.
	AgentSpecMaxPromptBytes = 64 << 10
	// AgentSpecMaxInstructions bounds the number of instruction layers.
	AgentSpecMaxInstructions = 32
	// AgentSpecMaxTotalBytes bounds description + prompt + every instruction.
	AgentSpecMaxTotalBytes = 256 << 10
	// AgentSpecMaxModelBytes bounds the model hint.
	AgentSpecMaxModelBytes = 256
	// AgentKnowledgeMaxIndexBytes bounds the knowledge index a driver reads at
	// create. An index larger than this is refused, not truncated: a session that
	// silently read half of its memory index would look informed and not be.
	AgentKnowledgeMaxIndexBytes = 256 << 10
	// AgentSpecMaxMCPServers bounds the number of tool servers a definition names
	// (muster #631).
	AgentSpecMaxMCPServers = 32
	// AgentSpecMaxCommands bounds the number of commands a definition carries. Each
	// command's prompt is bounded like the definition's own prompt and counts toward
	// AgentSpecMaxTotalBytes.
	AgentSpecMaxCommands = 32
	// AgentSpecMaxPlugins bounds the number of plugins a definition names.
	AgentSpecMaxPlugins = 8
)

// agentNamePattern is what an agent name may be. It is the intersection of what
// every runtime accepts as an agent's file name or key and what is safe as one
// command-line value: lower-case letters, digits and hyphens, not starting or
// ending with a hyphen, and no namespace separator.
var agentNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`)

// agentPartNamePattern is what the name of a tool server or a plugin an operator
// configured may be, so what a definition may name (muster #631). It is the
// pattern an operator's tool server is held to.
var agentPartNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// AgentSpec is a portable agent definition a create carries (muster #509).
//
// # Why a definition rather than a name
//
// `agent` at create is a name the runtime must already know — an agent file in a
// user's configuration, an entry in an operator's file. A client that wants "this
// persona, on whichever runtime and model the person picks" then has to render
// and keep one native copy per runtime, and a hand-made copy drifts. Turning a
// definition into a running session is this service's job, because it is the
// party that knows each runtime.
//
// # What a driver does with it
//
// Each driver translates the definition into its runtime's native form for THAT
// SESSION ONLY and writes nothing into any account's or project's configuration:
// the prompt and instructions become the agent's system prompt and instruction
// layers; the knowledge index is read from the file at create (never a copy that
// outlives the session) and put in front of the agent, which is also told the
// home path; the model is validated where the driver validates models; and the
// access is lowered by the service (see AgentAccess).
//
// A driver that cannot do all of that refuses the create `unsupported` with
// ReasonAgentSpecUnsupported — DriverCapabilities.SupportsAgentSpec says so in
// advance — and never starts a session that follows less of the definition than
// the client sent. The exception to the reason is a definition that names a
// plugin (UnsupportedRefusal).
//
// # Commands, tool servers and plugins (muster #631)
//
// A definition carries the TEXT of its commands, and only the NAMES of its tool
// servers and plugins. A server or a plugin is something the machine's operator
// configured; a definition can pick it and can never define one, so sending a
// definition never gives a caller the power to start a process of its own. A name
// the operator has not configured, or a server that does not apply to the session,
// refuses the create.
//
// # What it is not
//
// It is not secret storage: the text is rendered into files on the machine and
// never into a command line (§5.3), but it is not meant to carry credentials.
// It is mutually exclusive with `agent` (two ways to name the same persona), with
// the top-level `model` (one model hint, not two), and — through `access` — with
// the per-runtime posture fields (two sources of truth for one decision).
type AgentSpec struct {
	// Name is what the session reports as its agent. It need not exist anywhere
	// beforehand. Lower-case letters, digits and hyphens.
	Name string `json:"name"`
	// Description is one line saying what the agent is for.
	Description string `json:"description,omitempty"`
	// Prompt is the agent's system prompt.
	Prompt string `json:"prompt,omitempty"`
	// Instructions are shared rules layered after the prompt, in order.
	Instructions []string `json:"instructions,omitempty"`
	// Knowledge is the agent's memory home: where it is, and its index.
	Knowledge *AgentKnowledge `json:"knowledge,omitempty"`
	// Model is a hint like the top-level `model`, validated where the driver
	// validates models.
	Model string `json:"model,omitempty"`
	// Access is how much the session may do unattended. Empty means the runtime's
	// ordinary posture. A machine's operator policy may set or raise it per agent
	// name, and then wins over this value.
	Access AgentAccess `json:"access,omitempty"`
	// McpServers are names of tool servers this machine's operator configured, that
	// the session must have (muster #631). Naming one adds a requirement and never a
	// server: which servers a session gets is still the operator's selector.
	McpServers []string `json:"mcpServers,omitempty"`
	// Commands are reusable instructions the session can be asked to follow by
	// sending `/<name>` as ordinary input (muster #631).
	Commands []AgentCommand `json:"commands,omitempty"`
	// Plugins are names of plugins this machine's operator allowed, that the session
	// loads (muster #631).
	Plugins []string `json:"plugins,omitempty"`
}

// AgentCommand is one command a definition carries (muster #631).
type AgentCommand struct {
	// Name is what a caller types after the slash. Lower-case letters, digits and
	// hyphens, like an agent name.
	Name string `json:"name"`
	// Prompt is the instruction followed when a message starts with `/<name>`.
	Prompt string `json:"prompt"`
}

// AgentKnowledge is an agent's memory home, given as absolute paths by the client
// (this service assumes no folder layout; where a client keeps memory is its own
// configuration).
type AgentKnowledge struct {
	// Index is the file whose content the session is given at start. It is read
	// live from the file at create. It must be inside Home so one grant covers
	// both.
	Index AbsolutePath `json:"index"`
	// Home is the directory the agent is told about and may read under any
	// sandbox or posture.
	Home AbsolutePath `json:"home"`
	// Write also grants write under Home. Absent asks for read only.
	Write bool `json:"write,omitempty"`
}

// Validate checks the shape of an agent definition. It does not decide whether
// any runtime can translate it, nor read the index — those are the service's and
// the driver's, at the point they can say so truthfully.
func (a AgentSpec) Validate() error {
	if !agentNamePattern.MatchString(a.Name) {
		return fmt.Errorf("agentSpec.name %q must be 1-%d lower-case letters, digits or hyphens, "+
			"not starting or ending with a hyphen", a.Name, AgentSpecMaxNameLen)
	}
	if len(a.Description) > AgentSpecMaxDescriptionBytes {
		return fmt.Errorf("agentSpec.description is %d bytes; the limit is %d", len(a.Description), AgentSpecMaxDescriptionBytes)
	}
	if strings.ContainsAny(a.Description, "\r\n") {
		return fmt.Errorf("agentSpec.description must be one line")
	}
	if err := checkNoControl("agentSpec.description", a.Description, false); err != nil {
		return err
	}
	if len(a.Prompt) > AgentSpecMaxPromptBytes {
		return fmt.Errorf("agentSpec.prompt is %d bytes; the limit is %d", len(a.Prompt), AgentSpecMaxPromptBytes)
	}
	if err := checkNoControl("agentSpec.prompt", a.Prompt, true); err != nil {
		return err
	}
	if len(a.Instructions) > AgentSpecMaxInstructions {
		return fmt.Errorf("agentSpec.instructions has %d entries; the limit is %d", len(a.Instructions), AgentSpecMaxInstructions)
	}
	total := len(a.Description) + len(a.Prompt)
	for i, ins := range a.Instructions {
		field := fmt.Sprintf("agentSpec.instructions[%d]", i)
		if strings.TrimSpace(ins) == "" {
			return fmt.Errorf("%s is empty", field)
		}
		if len(ins) > AgentSpecMaxPromptBytes {
			return fmt.Errorf("%s is %d bytes; the limit is %d", field, len(ins), AgentSpecMaxPromptBytes)
		}
		if err := checkNoControl(field, ins, true); err != nil {
			return err
		}
		total += len(ins)
	}
	commandBytes, err := checkAgentCommands(a.Commands)
	if err != nil {
		return err
	}
	total += commandBytes
	if total > AgentSpecMaxTotalBytes {
		return fmt.Errorf("agentSpec description, prompt, instructions and command prompts total %d bytes; the limit is %d", total, AgentSpecMaxTotalBytes)
	}
	if err := checkAgentPartNames("agentSpec.mcpServers", a.McpServers, AgentSpecMaxMCPServers); err != nil {
		return err
	}
	if err := checkAgentPartNames("agentSpec.plugins", a.Plugins, AgentSpecMaxPlugins); err != nil {
		return err
	}
	if err := checkModelHint(a.Model); err != nil {
		return err
	}
	switch a.Access {
	case "", AgentAccessAsk, AgentAccessAllow, AgentAccessSandboxed:
	default:
		return fmt.Errorf("agentSpec.access %q is not one of %q, %q, %q",
			string(a.Access), AgentAccessAsk, AgentAccessAllow, AgentAccessSandboxed)
	}
	if k := a.Knowledge; k != nil {
		if err := k.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (k AgentKnowledge) validate() error {
	if err := checkSandboxPath("agentSpec.knowledge.home", k.Home); err != nil {
		return err
	}
	if err := checkSandboxPath("agentSpec.knowledge.index", k.Index); err != nil {
		return err
	}
	if sharedTemp(k.Home) {
		return fmt.Errorf("agentSpec.knowledge.home: %q is, or contains, a directory shared between sessions", string(k.Home))
	}
	rel, err := filepath.Rel(string(k.Home), string(k.Index))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("agentSpec.knowledge.index %q must be a file inside agentSpec.knowledge.home %q",
			string(k.Index), string(k.Home))
	}
	return nil
}

// checkAgentCommands checks a definition's commands and returns the bytes of their
// prompts, which count toward AgentSpecMaxTotalBytes. A repeated name is refused:
// commands are a list and not an object precisely so that a repeat is seen.
func checkAgentCommands(commands []AgentCommand) (int, error) {
	if len(commands) > AgentSpecMaxCommands {
		return 0, fmt.Errorf("agentSpec.commands has %d entries; the limit is %d", len(commands), AgentSpecMaxCommands)
	}
	total := 0
	seen := make(map[string]bool, len(commands))
	for i, c := range commands {
		field := fmt.Sprintf("agentSpec.commands[%d]", i)
		if !agentNamePattern.MatchString(c.Name) {
			return 0, fmt.Errorf("%s.name %q must be 1-%d lower-case letters, digits or hyphens, "+
				"not starting or ending with a hyphen", field, c.Name, AgentSpecMaxNameLen)
		}
		if seen[c.Name] {
			return 0, fmt.Errorf("%s.name %q is used twice", field, c.Name)
		}
		seen[c.Name] = true
		if strings.TrimSpace(c.Prompt) == "" {
			return 0, fmt.Errorf("%s.prompt is empty", field)
		}
		if len(c.Prompt) > AgentSpecMaxPromptBytes {
			return 0, fmt.Errorf("%s.prompt is %d bytes; the limit is %d", field, len(c.Prompt), AgentSpecMaxPromptBytes)
		}
		if err := checkNoControl(field+".prompt", c.Prompt, true); err != nil {
			return 0, err
		}
		total += len(c.Prompt)
	}
	return total, nil
}

// checkAgentPartNames checks a list of names of operator-configured things.
func checkAgentPartNames(field string, names []string, limit int) error {
	if len(names) > limit {
		return fmt.Errorf("%s has %d entries; the limit is %d", field, len(names), limit)
	}
	seen := make(map[string]bool, len(names))
	for i, n := range names {
		if !agentPartNamePattern.MatchString(n) {
			return fmt.Errorf("%s[%d] %q must be 1-64 letters, digits, - or _", field, i, n)
		}
		if seen[n] {
			return fmt.Errorf("%s[%d] %q is named twice", field, i, n)
		}
		seen[n] = true
	}
	return nil
}

// checkModelHint bounds a model hint the way every create does for a value that
// may reach a command line: no leading dash (it would read as a flag), no
// whitespace or control characters.
func checkModelHint(m string) error {
	if m == "" {
		return nil
	}
	if len(m) > AgentSpecMaxModelBytes {
		return fmt.Errorf("agentSpec.model is %d bytes; the limit is %d", len(m), AgentSpecMaxModelBytes)
	}
	if strings.HasPrefix(m, "-") {
		return fmt.Errorf("agentSpec.model %q must not start with a hyphen", m)
	}
	for _, r := range m {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("agentSpec.model %q must not contain whitespace or a control character", m)
		}
	}
	return nil
}

// checkNoControl refuses control characters other than, when multiline, the line
// breaks and tabs prose legitimately has. A NUL or an escape in a prompt is never
// prose.
func checkNoControl(field, s string, multiline bool) error {
	for _, r := range s {
		if !unicode.IsControl(r) {
			continue
		}
		if multiline && (r == '\n' || r == '\r' || r == '\t') {
			continue
		}
		return fmt.Errorf("%s contains a control character (U+%04X)", field, r)
	}
	return nil
}
