package e2efake

// A scenario is what an engine does, said in words every engine has. A fake
// plays it in its own runtime's record format.

import (
	"encoding/json"
	"time"
)

type stepKind string

const (
	// stepEcho: the engine writes the message it was sent into its record.
	// Leaving it out, putting it late or repeating it is how a scenario makes an
	// engine that does so.
	stepEcho       stepKind = "echo"
	stepAssistant  stepKind = "assistant"
	stepToolCall   stepKind = "tool_call"
	stepToolResult stepKind = "tool_result"
	// stepAsk stops the turn until the ask is answered.
	stepAsk   stepKind = "ask"
	stepError stepKind = "error"
	// stepLimit is the account refusing the turn: a usage limit, in the words
	// the step carries.
	stepLimit stepKind = "limit"
	// stepBarrier stops the turn until the test releases the named barrier.
	stepBarrier stepKind = "barrier"
	// stepIdle ends the turn.
	stepIdle stepKind = "idle"
)

const (
	askPermission = "permission"
	askQuestion   = "question"
)

// Step is one thing an engine does in a turn.
type Step struct {
	Kind stepKind `json:"kind"`
	// Text is the assistant's words, the error's message or a tool's result.
	Text  string          `json:"text,omitempty"`
	Tool  string          `json:"tool,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// Ask is askPermission or askQuestion.
	Ask     string   `json:"ask,omitempty"`
	Options []string `json:"options,omitempty"`
	Barrier string   `json:"barrier,omitempty"`
	// AfterMs delays an echo the terminal stand-in writes as it takes a
	// message.
	AfterMs int `json:"afterMs,omitempty"`
	// Ago dates the answer or the refusal back by this much. A case that needs
	// an old one cannot wait for it, and has no clock to set.
	Ago time.Duration `json:"ago,omitempty"`
}

// Scenario is the turns an engine plays; each prompt starts the next one.
type Scenario struct {
	Turns [][]Step `json:"turns"`
}

func turns(t ...[]Step) Scenario { return Scenario{Turns: t} }
func turn(s ...Step) []Step      { return s }

func echo() Step                { return Step{Kind: stepEcho} }
func says(text string) Step     { return Step{Kind: stepAssistant, Text: text} }
func idle() Step                { return Step{Kind: stepIdle} }
func fails(message string) Step { return Step{Kind: stepError, Text: message} }
func barrier(name string) Step  { return Step{Kind: stepBarrier, Barrier: name} }
func limited(words string, ago time.Duration) Step {
	return Step{Kind: stepLimit, Text: words, Ago: ago}
}
func result(output string) Step { return Step{Kind: stepToolResult, Text: output} }
func calls(tool, input string) Step {
	return Step{Kind: stepToolCall, Tool: tool, Input: json.RawMessage(input)}
}
func asksPermission(tool string) Step { return Step{Kind: stepAsk, Ask: askPermission, Tool: tool} }
func asksQuestion(text string, options ...string) Step {
	return Step{Kind: stepAsk, Ask: askQuestion, Text: text, Options: options}
}
