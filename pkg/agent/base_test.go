package agent

import (
	"context"
	"testing"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/tokens"
	"github.com/stretchr/testify/assert"
)

func TestAgentBaseEstimate(t *testing.T) {
	t.Parallel()

	t.Run("system_only", func(t *testing.T) {
		a := newTestAgent(nil, &llm.ScriptedProvider{}, nil)
		assert.Positive(t, a.BaseEstimate(false))
	})

	t.Run("with_tools", func(t *testing.T) {
		st := &State{Model: llm.Model{ID: "test"}, Reasoning: llm.ReasoningConfig{}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}
		a := newTestAgent(st, &llm.ScriptedProvider{}, nil)
		sysOnly := a.BaseEstimate(false)

		set := &mapSet{tools: map[string]Tool{
			"read": fakeRead{},
		}}
		a.opts.Tools = set
		assert.Greater(t, a.BaseEstimate(true), sysOnly)
	})

	t.Run("zero_while_running", func(t *testing.T) {
		st := &State{Model: llm.Model{ID: "test"}, Reasoning: llm.ReasoningConfig{}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}
		a := newTestAgent(st, &llm.ScriptedProvider{}, nil)
		a.mu.Lock()
		a.running = true
		a.mu.Unlock()
		assert.Zero(t, a.BaseEstimate(false))
	})

	t.Run("includes_project_instructions", func(t *testing.T) {
		st := &State{Model: llm.Model{ID: "test"}, Reasoning: llm.ReasoningConfig{}, Tokens: tokens.New(llm.Model{ID: "test"}, 0)}
		a := newTestAgent(st, &llm.ScriptedProvider{}, nil)
		bare := a.BaseEstimate(false)

		a.opts.ProjectInstructions = []ProjectInstruction{{Body: "the entire AGENTS.md body rides in the system block"}}
		assert.Greater(t, a.BaseEstimate(false), bare)
	})
}

func TestAgentSetProjectInstructions(t *testing.T) {
	t.Parallel()

	t.Run("applies_when_idle", func(t *testing.T) {
		st := &State{Model: llm.Model{ID: "test"}, Reasoning: llm.ReasoningConfig{}}
		a := newTestAgent(st, &llm.ScriptedProvider{}, nil)
		bare := a.BaseEstimate(false)

		assert.True(t, a.SetProjectInstructions([]ProjectInstruction{
			{Body: "the entire AGENTS.md body rides in the system block"},
		}))
		assert.Greater(t, a.BaseEstimate(false), bare)
	})
	t.Run("refused_while_running", func(t *testing.T) {
		st := &State{Model: llm.Model{ID: "test"}, Reasoning: llm.ReasoningConfig{}}
		a := newTestAgent(st, &llm.ScriptedProvider{}, nil)
		a.mu.Lock()
		a.running = true
		a.mu.Unlock()

		assert.False(t, a.SetProjectInstructions([]ProjectInstruction{{Body: "x"}}))
		assert.Empty(t, a.opts.ProjectInstructions)
	})
}

// fakeRead is a minimal tool so mapSet has something to expose schemas for.
type fakeRead struct{}

func (fakeRead) Name() string          { return "read" }
func (fakeRead) Label(ToolCall) string { return "read" }
func (fakeRead) Description() string   { return "reads a file" }
func (fakeRead) Schema() llm.ToolSchema {
	return llm.ToolSchema{Name: "read", Parameters: []byte(`{}`)}
}
func (fakeRead) Mode() ExecutionMode { return ModeParallel }
func (fakeRead) Close()              {}
func (fakeRead) Execute(context.Context, ToolCall, Output) (ToolResult, error) {
	return ToolResult{}, nil
}

// buildRequest assembles the request a turn would send, through the same
// decorate path the kernel's Decorate hook runs, for tests that assert request
// shape outside a turn.
func (a *Agent) buildRequest() llm.Request {
	req := llm.Request{
		Model:    a.state.Model,
		System:   buildSystem(a.opts.Env, a.opts.ProjectInstructions, a.opts.SystemSnippets, a.opts.SystemPrompt),
		Messages: assemble(a.state, a.opts.Transforms),
	}
	a.decorateRequest(&req)
	return req
}
