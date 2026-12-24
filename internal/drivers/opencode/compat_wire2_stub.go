package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// The model the 2.x compat check serves to the candidate (muster #797).
//
// 2.x stores no user message without running a turn: `resume:false` leaves it in
// the inbox, and `/shell` stores a record of a type the driver does not read. So
// the check runs one real turn, against this OpenAI-compatible server on
// loopback: no credential, no account, no spend. It answers one shell call, then
// text once the tool's result is back.

// compatStubProvider and compatStubModel name the model in the session's
// configuration; compatStubRef is the two as a create names them.
const (
	compatStubProvider = "muster-compat"
	compatStubModel    = "probe"
	compatStubRef      = compatStubProvider + "/" + compatStubModel
)

// compatStubCommand is the shell call the stub asks for: harmless, and a command
// on every platform's shell.
const compatStubCommand = "echo muster-compat"

// compatStubRequestLimit bounds one request body the stub reads.
const compatStubRequestLimit = 8 << 20

type compatStub struct {
	srv  *http.Server
	addr string
	hits atomic.Int64
}

func startCompatStub() (*compatStub, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("starting the check's model on loopback: %w", err)
	}
	s := &compatStub{addr: l.Addr().String()}
	s.srv = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := s.srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = l.Close()
		}
	}()
	return s, nil
}

func (s *compatStub) close() { _ = s.srv.Close() }

// config is the runtime configuration that defines the stub as the only model.
func (s *compatStub) config() (string, error) {
	raw, err := json.Marshal(map[string]any{
		"provider": map[string]any{compatStubProvider: map[string]any{
			"npm": "@ai-sdk/openai-compatible", "name": "muster compat check",
			"options": map[string]any{"baseURL": "http://" + s.addr + "/v1", "apiKey": "none"},
			"models": map[string]any{compatStubModel: map[string]any{
				"name": compatStubModel, "tool_call": true,
				"limit": map[string]any{"context": 100000, "output": 4000},
			}},
		}},
		"model": compatStubRef, "small_model": compatStubRef,
	})
	return string(raw), err
}

func (s *compatStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.hits.Add(1)
	var body struct {
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, compatStubRequestLimit)).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// A tool result after the newest user message means the call was made.
	answered := false
	for _, m := range body.Messages {
		switch m.Role {
		case "tool":
			answered = true
		case "user":
			answered = false
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := func(delta map[string]any, finish any, usage map[string]any) {
		o := map[string]any{
			"id": "muster-compat", "object": "chat.completion.chunk", "created": 1, "model": compatStubModel,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		if usage != nil {
			o["usage"] = usage
		}
		raw, _ := json.Marshal(o)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	finish := "stop"
	if !answered && len(body.Tools) > 0 {
		args, _ := json.Marshal(map[string]string{"command": compatStubCommand, "description": "muster compat check"})
		chunk(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
			"index": 0, "id": "call_compat", "type": "function",
			"function": map[string]any{"name": wire2ToolShell, "arguments": string(args)},
		}}}, nil, nil)
		finish = "tool_calls"
	} else {
		chunk(map[string]any{"role": "assistant", "content": "done"}, nil, nil)
	}
	chunk(map[string]any{}, finish, map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15})
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}
