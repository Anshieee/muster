package fleet

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func validAgentSpec() AgentSpec {
	return AgentSpec{
		Name:         "researcher",
		Description:  "finds things out",
		Prompt:       "You are a researcher.",
		Instructions: []string{"Be brief.", "Cite sources."},
		Knowledge: &AgentKnowledge{
			Index: "/srv/agents/researcher/memory/MEMORY.md",
			Home:  "/srv/agents/researcher/memory",
		},
		Model:  "provider/model-id",
		Access: AgentAccessSandboxed,
	}
}

func TestAgentSpecValidate_Valid(t *testing.T) {
	if err := validAgentSpec().Validate(); err != nil {
		t.Fatalf("a well-formed agent definition was refused: %v", err)
	}
	if err := (AgentSpec{Name: "a"}).Validate(); err != nil {
		t.Fatalf("a name alone is a valid definition: %v", err)
	}
	for _, a := range []AgentAccess{"", AgentAccessAsk, AgentAccessAllow, AgentAccessSandboxed} {
		s := validAgentSpec()
		s.Access = a
		if err := s.Validate(); err != nil {
			t.Fatalf("access %q refused: %v", a, err)
		}
	}
}

func TestAgentSpecValidate_Refusals(t *testing.T) {
	big := strings.Repeat("x", AgentSpecMaxPromptBytes+1)
	cases := []struct {
		name   string
		mutate func(*AgentSpec)
		want   string
	}{
		{"empty name", func(a *AgentSpec) { a.Name = "" }, "agentSpec.name"},
		{"upper-case name", func(a *AgentSpec) { a.Name = "Researcher" }, "agentSpec.name"},
		{"namespace separator in name", func(a *AgentSpec) { a.Name = "ns:researcher" }, "agentSpec.name"},
		{"leading hyphen name", func(a *AgentSpec) { a.Name = "-researcher" }, "agentSpec.name"},
		{"trailing hyphen name", func(a *AgentSpec) { a.Name = "researcher-" }, "agentSpec.name"},
		{"space in name", func(a *AgentSpec) { a.Name = "re searcher" }, "agentSpec.name"},
		{"slash in name", func(a *AgentSpec) { a.Name = "../x" }, "agentSpec.name"},
		{"name too long", func(a *AgentSpec) { a.Name = strings.Repeat("a", AgentSpecMaxNameLen+1) }, "agentSpec.name"},
		{"description too long", func(a *AgentSpec) { a.Description = strings.Repeat("d", AgentSpecMaxDescriptionBytes+1) }, "agentSpec.description"},
		{"description two lines", func(a *AgentSpec) { a.Description = "one\ntwo" }, "one line"},
		{"description control", func(a *AgentSpec) { a.Description = "a\x00b" }, "control"},
		{"prompt too long", func(a *AgentSpec) { a.Prompt = big }, "agentSpec.prompt"},
		{"prompt NUL", func(a *AgentSpec) { a.Prompt = "a\x00b" }, "control"},
		{"33 instructions", func(a *AgentSpec) { a.Instructions = make([]string, AgentSpecMaxInstructions+1) }, "instructions"},
		{"empty instruction", func(a *AgentSpec) { a.Instructions = []string{"ok", "  "} }, "instructions[1]"},
		{"instruction too long", func(a *AgentSpec) { a.Instructions = []string{big} }, "instructions[0]"},
		{"total too long", func(a *AgentSpec) {
			chunk := strings.Repeat("y", AgentSpecMaxPromptBytes)
			a.Prompt = chunk
			a.Instructions = []string{chunk, chunk, chunk, chunk}
		}, "total"},
		{"model leading hyphen", func(a *AgentSpec) { a.Model = "--evil" }, "agentSpec.model"},
		{"model whitespace", func(a *AgentSpec) { a.Model = "a b" }, "agentSpec.model"},
		{"model too long", func(a *AgentSpec) { a.Model = strings.Repeat("m", AgentSpecMaxModelBytes+1) }, "agentSpec.model"},
		{"unknown access", func(a *AgentSpec) { a.Access = "yolo" }, "agentSpec.access"},
		{"relative home", func(a *AgentSpec) { a.Knowledge.Home = "memory" }, "knowledge.home"},
		{"unclean home", func(a *AgentSpec) { a.Knowledge.Home = "/srv/agents/../x" }, "knowledge.home"},
		{"root home", func(a *AgentSpec) { a.Knowledge.Home = "/" }, "knowledge.home"},
		{"shared temp home", func(a *AgentSpec) {
			a.Knowledge.Home = "/tmp"
			a.Knowledge.Index = "/tmp/MEMORY.md"
		}, "shared between sessions"},
		{"relative index", func(a *AgentSpec) { a.Knowledge.Index = "MEMORY.md" }, "knowledge.index"},
		{"index outside home", func(a *AgentSpec) { a.Knowledge.Index = "/srv/other/MEMORY.md" }, "inside agentSpec.knowledge.home"},
		{"index is home", func(a *AgentSpec) { a.Knowledge.Index = a.Knowledge.Home }, "inside agentSpec.knowledge.home"},
		{"index in a sibling with the home as a prefix", func(a *AgentSpec) {
			a.Knowledge.Index = AbsolutePath(string(a.Knowledge.Home) + "-other/MEMORY.md")
		}, "inside agentSpec.knowledge.home"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := validAgentSpec()
			k := *s.Knowledge
			s.Knowledge = &k
			c.mutate(&s)
			err := s.Validate()
			if err == nil {
				t.Fatalf("a malformed definition was accepted: %+v", s)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("the refusal %q does not name %q", err, c.want)
			}
		})
	}
}

func TestAgentSpec_WireShape(t *testing.T) {
	var spec SessionSpec
	body := `{"machine":"m","runtime":"r","cwd":"/w","agentSpec":{"name":"researcher","instructions":["a","b"],` +
		`"knowledge":{"index":"/h/MEMORY.md","home":"/h","write":true},"model":"p/m","access":"allow"}}`
	if err := json.Unmarshal([]byte(body), &spec); err != nil {
		t.Fatal(err)
	}
	if spec.AgentSpec == nil || spec.AgentSpec.Name != "researcher" || spec.AgentSpec.Access != AgentAccessAllow ||
		spec.AgentSpec.Knowledge == nil || !spec.AgentSpec.Knowledge.Write {
		t.Fatalf("decoded %+v", spec.AgentSpec)
	}
	out, err := json.Marshal(SessionSpec{Machine: "m", Runtime: "r", Cwd: "/w"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "agentSpec") {
		t.Fatalf("an absent agentSpec must not be written: %s", out)
	}
}

func TestSupportsAgentSpec_TriState(t *testing.T) {
	c := DriverCapabilities{Source: CapabilitiesObserved}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "supportsAgentSpec") {
		t.Fatalf("an undeclared capability must be absent, not false: %s", b)
	}
	c.SupportsAgentSpec = Declared(false)
	b, _ = json.Marshal(c)
	if !strings.Contains(string(b), `"supportsAgentSpec":false`) {
		t.Fatalf("a declared false must be on the wire: %s", b)
	}
}

// muster #631: every bound of the three optional parts, and a repeat in each.
func TestAgentSpecValidate_PartsRefusals(t *testing.T) {
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "n" + strconv.Itoa(i)
		}
		return out
	}
	commands := func(n int, prompt string) []AgentCommand {
		out := make([]AgentCommand, n)
		for i := range out {
			out[i] = AgentCommand{Name: "c" + strconv.Itoa(i), Prompt: prompt}
		}
		return out
	}
	chunk := strings.Repeat("y", AgentSpecMaxPromptBytes)
	cases := []struct {
		name   string
		mutate func(*AgentSpec)
		want   string
	}{
		{"33 servers", func(a *AgentSpec) { a.McpServers = names(AgentSpecMaxMCPServers + 1) }, "agentSpec.mcpServers"},
		{"empty server name", func(a *AgentSpec) { a.McpServers = []string{""} }, "mcpServers[0]"},
		{"server name with a space", func(a *AgentSpec) { a.McpServers = []string{"a b"} }, "mcpServers[0]"},
		{"server name too long", func(a *AgentSpec) { a.McpServers = []string{strings.Repeat("s", 65)} }, "mcpServers[0]"},
		{"server named twice", func(a *AgentSpec) { a.McpServers = []string{"x", "x"} }, "named twice"},
		{"9 plugins", func(a *AgentSpec) { a.Plugins = names(AgentSpecMaxPlugins + 1) }, "agentSpec.plugins"},
		{"plugin path instead of a name", func(a *AgentSpec) { a.Plugins = []string{"/opt/guard.js"} }, "plugins[0]"},
		{"plugin named twice", func(a *AgentSpec) { a.Plugins = []string{"g", "g"} }, "named twice"},
		{"33 commands", func(a *AgentSpec) { a.Commands = commands(AgentSpecMaxCommands+1, "do") }, "agentSpec.commands"},
		{"upper-case command name", func(a *AgentSpec) { a.Commands = []AgentCommand{{Name: "Review", Prompt: "p"}} }, "commands[0].name"},
		{"slash in a command name", func(a *AgentSpec) { a.Commands = []AgentCommand{{Name: "/review", Prompt: "p"}} }, "commands[0].name"},
		{"command used twice", func(a *AgentSpec) {
			a.Commands = []AgentCommand{{Name: "review", Prompt: "p"}, {Name: "review", Prompt: "q"}}
		}, "used twice"},
		{"blank command prompt", func(a *AgentSpec) { a.Commands = []AgentCommand{{Name: "review", Prompt: " \n "}} }, "commands[0].prompt is empty"},
		{"command prompt too long", func(a *AgentSpec) { a.Commands = commands(1, chunk+"y") }, "commands[0].prompt"},
		{"command prompt NUL", func(a *AgentSpec) { a.Commands = commands(1, "a\x00b") }, "control"},
		{"command prompt escape", func(a *AgentSpec) { a.Commands = commands(1, "a\x1bb") }, "control"},
		{"command prompts count toward the total", func(a *AgentSpec) {
			a.Prompt = chunk
			a.Commands = commands(4, chunk)
		}, "total"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := validAgentSpec()
			c.mutate(&s)
			err := s.Validate()
			if err == nil {
				t.Fatal("a malformed definition was accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("the refusal %q does not name %q", err, c.want)
			}
		})
	}
	ok := validAgentSpec()
	ok.McpServers = names(AgentSpecMaxMCPServers)
	ok.Plugins = names(AgentSpecMaxPlugins)
	ok.Commands = commands(AgentSpecMaxCommands, "line one\n\tline two\r\n")
	if err := ok.Validate(); err != nil {
		t.Fatalf("a definition at every bound was refused: %v", err)
	}
}

// muster #631: the three parts as they are written on the wire.
func TestAgentSpec_PartsWireShape(t *testing.T) {
	var spec SessionSpec
	body := `{"agentSpec":{"name":"researcher","mcpServers":["cards"],"plugins":["guard"],` +
		`"commands":[{"name":"review","prompt":"Review the diff."}]}}`
	if err := json.Unmarshal([]byte(body), &spec); err != nil {
		t.Fatal(err)
	}
	a := spec.AgentSpec
	if a == nil || len(a.McpServers) != 1 || a.McpServers[0] != "cards" || len(a.Plugins) != 1 || a.Plugins[0] != "guard" ||
		len(a.Commands) != 1 || a.Commands[0] != (AgentCommand{Name: "review", Prompt: "Review the diff."}) {
		t.Fatalf("decoded %+v", a)
	}
	out, err := json.Marshal(AgentSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"name":"a"}` {
		t.Fatalf("absent parts must not be written: %s", out)
	}
}

// muster #631: a nil declaration declares nothing, and only used parts are missing.
func TestAgentSpecParts_Missing(t *testing.T) {
	all := AgentSpec{Name: "a", McpServers: []string{"s"}, Plugins: []string{"p"},
		Commands: []AgentCommand{{Name: "c", Prompt: "x"}}}
	var none *AgentSpecParts
	if got := strings.Join(none.Missing(all), ","); got != "agentSpec.commands,agentSpec.mcpServers,agentSpec.plugins" {
		t.Fatalf("nil declaration: %q", got)
	}
	some := &AgentSpecParts{Commands: true, McpServers: true}
	if got := strings.Join(some.Missing(all), ","); got != "agentSpec.plugins" {
		t.Fatalf("partial declaration: %q", got)
	}
	if got := none.Missing(AgentSpec{Name: "a"}); got != nil {
		t.Fatalf("a definition with no parts misses nothing, got %v", got)
	}
}

// muster #631: the reason on a refusal tells a client to start an agent by name,
// which starts it without the definition's plugins. So a definition that names one
// is refused with neither the reason nor the caller's advice.
func TestAgentSpec_ARefusalOfADefinitionNamingAPluginCarriesNoReason(t *testing.T) {
	const advice = "name an agent with `agent` instead"
	plain := AgentSpec{Name: "r", McpServers: []string{"cards"}, Commands: []AgentCommand{{Name: "c", Prompt: "p"}}}
	if reason, then := plain.UnsupportedRefusal(advice); reason != ReasonAgentSpecUnsupported || then != advice {
		t.Errorf("no plugin: reason %q, then %q", reason, then)
	}
	guarded := plain
	guarded.Plugins = []string{"guard"}
	if reason, then := guarded.UnsupportedRefusal(advice); reason != "" || strings.Contains(then, "`agent`") || !strings.Contains(then, "plugin") {
		t.Errorf("a plugin: reason %q, then %q", reason, then)
	}
}
