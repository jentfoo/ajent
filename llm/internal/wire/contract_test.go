package wire

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/go-analyze/bulk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
)

type contractDialect struct {
	name        string
	dir         string
	model       llm.Model
	newProvider func(*testing.T, string) llm.Provider
}

func contractDialects() []contractDialect {
	return []contractDialect{
		{
			name: "anthropic", dir: "anthropic", model: anthropicModel(nil),
			newProvider: func(t *testing.T, url string) llm.Provider { t.Helper(); return newAnthropicTestProvider(t, url) },
		}, {
			name: "responses", dir: "openai", model: responsesModel(nil),
			newProvider: func(t *testing.T, url string) llm.Provider { t.Helper(); return newResponsesTestProvider(t, url) },
		}, {
			name: "chat_completions", dir: "compat", model: compatModel(nil),
			newProvider: func(t *testing.T, url string) llm.Provider { t.Helper(); return newCompatTestProvider(t, url) },
		}, {
			name: "mistral", dir: "mistral", model: mistralModel(nil),
			newProvider: func(t *testing.T, url string) llm.Provider { t.Helper(); return newMistralTestProvider(t, url) },
		},
	}
}

// contractCall is a tool call stripped to what every dialect must agree on.
type contractCall struct {
	Name string
	Args string
}

// contractResult is one scenario's normalised outcome, the unit of comparison between dialects.
type contractResult struct {
	Text      string
	Thinking  string
	Calls     []contractCall
	Stop      llm.StopReason
	Input     int
	Output    int
	Reasoning int
	Kinds     []string
}

// runContract replays one dialect's encoding of a scenario and reduces the
// stream to its normalised outcome. A zero chunk writes whole frames.
func runContract(t *testing.T, d contractDialect, scenario string, chunk int) (contractResult, error) {
	t.Helper()

	srv, _ := sseServerChunked(t, filepath.Join("contract", d.dir, scenario+".sse"), chunk)
	p := d.newProvider(t, srv.URL)

	s, err := p.Stream(t.Context(), llm.Request{Model: d.model})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	var acc llm.Accumulator
	var events []llm.Event
	for ev, ok := s.Next(); ok; ev, ok = s.Next() {
		acc.Add(ev)
		events = append(events, ev)
	}

	got := contractResult{
		Text:      textOf(events),
		Thinking:  thinkingOf(events),
		Stop:      acc.StopReason(),
		Input:     acc.Usage().Input,
		Output:    acc.Usage().Output,
		Reasoning: acc.Usage().Reasoning,
		Kinds:     distinctKinds(events),
	}
	for _, b := range acc.Message().Content {
		if call, ok := b.(llm.ToolCallBlock); ok {
			got.Calls = append(got.Calls, contractCall{Name: call.Name, Args: canonicalJSON(t, call.Input)})
		}
	}
	return got, s.Err()
}

// distinctKinds is the sorted set of event kinds a stream produced, so the
// vocabulary is compared without pinning arrival order.
func distinctKinds(events []llm.Event) []string {
	kinds := bulk.SliceToSet(eventKinds(events))
	out := bulk.MapKeysSlice(kinds)
	slices.Sort(out)
	return out
}

// canonicalJSON re-marshals so formatting differences between fixtures cannot
// masquerade as a behaviour difference.
func canonicalJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()

	var v any
	require.NoError(t, json.Unmarshal(raw, &v))
	out, err := json.Marshal(v)
	require.NoError(t, err)
	return string(out)
}

func TestContractOrphanResultDropped(t *testing.T) {
	t.Parallel()

	// history surgery dropped the assistant turn that owned the second result.
	// Every dialect rejects a result no call in the request answers, so no wire
	// shape may carry it
	req := llm.Request{
		Messages: []llm.Message{
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "c1", Content: llm.BlockList{llm.TextBlock{Text: "paired"}}},
			}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "ghost", Content: llm.BlockList{llm.TextBlock{Text: "orphaned output"}}},
			}},
			llm.Text(llm.RoleUser, "next"),
		},
	}

	for _, d := range contractDialects() {
		t.Run(d.name, func(t *testing.T) {
			body := contractBody(t, d, req)

			calls, results := callsAndResults(t, body)
			assert.Len(t, calls, 1)
			assert.Equal(t, calls, results)
			assert.Contains(t, string(body), "paired")
			assert.NotContains(t, string(body), "orphaned output")
		})
	}
}

func TestContractStreamParity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		scenario string
		want     contractResult
		wantErr  bool
	}{
		{
			scenario: "text",
			want: contractResult{
				Text: "Hello there", Stop: llm.StopEndTurn, Input: 100, Output: 7,
				Kinds: []string{"done", "message_start", "text_delta", "text_end", "text_start", "usage"},
			},
		}, {
			scenario: "reasoning",
			want: contractResult{
				Text: "the answer", Thinking: "let me consider", Stop: llm.StopEndTurn,
				Input: 100, Output: 20, Reasoning: 12,
				Kinds: []string{"done", "message_start", "text_delta", "text_end", "text_start",
					"thinking_delta", "thinking_end", "thinking_start", "usage"},
			},
		}, {
			scenario: "tool_call",
			want: contractResult{
				Text:  "Checking",
				Calls: []contractCall{{Name: "read", Args: `{"path":"main.go"}`}},
				Stop:  llm.StopToolUse, Input: 100, Output: 37,
				Kinds: []string{"done", "message_start", "text_delta", "text_end", "text_start",
					"tool_call_delta", "tool_call_end", "tool_call_start", "usage"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.scenario, func(t *testing.T) {
			for _, d := range contractDialects() {
				got, err := runContract(t, d, tt.scenario, 0)
				require.NoError(t, err, d.name)
				assert.Equal(t, tt.want, got, "%s must normalise to the shared outcome", d.name)
			}
		})
	}
}

func TestContractErrorParity(t *testing.T) {
	t.Parallel()

	for _, d := range contractDialects() {
		t.Run(d.name, func(t *testing.T) {
			got, err := runContract(t, d, "error_midstream", 0)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "upstream exploded")
			assert.Equal(t, "partial", got.Text)
		})
	}
}

func TestContractChunkedParity(t *testing.T) {
	t.Parallel()

	for _, scenario := range []string{"text", "reasoning", "tool_call"} {
		t.Run(scenario, func(t *testing.T) {
			for _, d := range contractDialects() {
				whole, err := runContract(t, d, scenario, 0)
				require.NoError(t, err, d.name)
				// 17 is coprime with the frame lengths, so boundaries land mid-token
				split, err := runContract(t, d, scenario, 17)
				require.NoError(t, err, d.name)
				assert.Equal(t, whole, split, "%s must not depend on write boundaries", d.name)
			}
		})
	}
}

// contractBody builds one dialect's request body, the other half of the
// contract: llm.Prepare is the single normalisation pass every builder goes through.
func contractBody(t *testing.T, d contractDialect, req llm.Request) []byte {
	t.Helper()

	req.Model = d.model
	var body []byte
	var err error
	switch d.dir {
	case "anthropic":
		body, err = buildAnthropicBody(req)
	case "openai":
		body, err = buildResponsesBody(req)
	case "mistral":
		body, err = buildMistralBody(req)
	default:
		body, err = buildCompatBody(req, compatProfile{name: "lmstudio"})
	}
	require.NoError(t, err)
	return body
}

// callsAndResults walks a request body for the tool call ids it offers and the
// ids its results answer, whatever shape the dialect wraps them in.
func callsAndResults(t *testing.T, body []byte) ([]string, []string) {
	t.Helper()

	var root any
	require.NoError(t, json.Unmarshal(body, &root))

	var calls, results []string
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case map[string]any:
			typ, _ := node["type"].(string)
			switch {
			case typ == "tool_use":
				calls = append(calls, str(node["id"]))
			case typ == "function_call":
				calls = append(calls, str(node["call_id"]))
			case node["function"] != nil && node["id"] != nil:
				calls = append(calls, str(node["id"]))
			case node["tool_use_id"] != nil:
				results = append(results, str(node["tool_use_id"]))
			case node["tool_call_id"] != nil:
				results = append(results, str(node["tool_call_id"]))
			case typ == "function_call_output":
				results = append(results, str(node["call_id"]))
			}
			for _, child := range node {
				walk(child)
			}
		case []any:
			for _, child := range node {
				walk(child)
			}
		}
	}
	walk(root)
	return calls, results
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func TestContractRequestParity(t *testing.T) {
	t.Parallel()

	req := llm.Request{
		System:    llm.BlockList{llm.TextBlock{Text: "system rules"}},
		MaxTokens: 256,
		Tools: []llm.ToolSchema{{
			Name: "read", Description: "read a file",
			Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
		Messages: []llm.Message{
			llm.Text(llm.RoleUser, "read main.go"),
			{Role: llm.RoleAssistant, Content: llm.BlockList{
				llm.TextBlock{Text: "Checking"},
				// a responses-style id: replaying it to another dialect must rewrite
				// it, and the result has to follow (see normalizeCallID)
				llm.ToolCallBlock{ID: "call_abc|fc_1", Name: "read", Input: json.RawMessage(`{"path":"main.go"}`)},
			}},
			{Role: llm.RoleUser, Content: llm.BlockList{
				llm.ToolResultBlock{CallID: "call_abc|fc_1", ToolName: "read",
					Content: llm.BlockList{llm.TextBlock{Text: "package main"}}},
			}},
			llm.Text(llm.RoleUser, "thanks"),
		},
	}

	for _, d := range contractDialects() {
		t.Run(d.name, func(t *testing.T) {
			body := contractBody(t, d, req)
			text := string(body)

			for _, want := range []string{"system rules", "read main.go", "Checking", "package main", "thanks"} {
				assert.Contains(t, text, want)
			}
			assert.Contains(t, text, `"read"`)

			calls, results := callsAndResults(t, body)
			require.Len(t, calls, 1)
			require.Len(t, results, 1)
			require.NotEmpty(t, calls[0])
			assert.Equal(t, calls[0], results[0])
		})
	}
}

func TestCallErrorContract(t *testing.T) {
	t.Parallel()

	// a malformed tool call fails that one call, never the turn. Both real
	// adapters carry the failure on its end event with the raw arguments riding
	// the block; the accumulator keeps it beside the message for Complete.
	tests := []struct {
		name    string
		fixture string
		model   llm.Model
		newP    func(t *testing.T, url string) llm.Provider
		callID  string
	}{
		{
			name: "chat_completions", fixture: "compat/malformed_tool_args.sse",
			model: compatModel(nil), callID: "call_1",
			newP: func(t *testing.T, url string) llm.Provider {
				t.Helper()
				return newCompatTestProvider(t, url)
			},
		},
		{
			name: "anthropic", fixture: "anthropic/malformed_tool_args.sse",
			model: anthropicModel(nil), callID: "toolu_01",
			newP: func(t *testing.T, url string) llm.Provider {
				t.Helper()
				return newAnthropicTestProvider(t, url)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := sseServer(t, tc.fixture)
			p := tc.newP(t, srv.URL)

			s, err := p.Stream(t.Context(), llm.Request{Model: tc.model})
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })

			var acc llm.Accumulator
			for ev, ok := s.Next(); ok; ev, ok = s.Next() {
				acc.Add(ev)
			}
			require.NoError(t, s.Err()) // the stream stays clean
			assert.NoError(t, acc.Err())

			callErrs := acc.CallErrors()
			require.Len(t, callErrs, 1) // only the malformed one failed
			assert.Equal(t, tc.callID, callErrs[0].CallID)
			require.ErrorIs(t, callErrs[0].Err, llm.ErrMalformedToolArgs)

			// both calls reach the agent for dispatch, raw bytes on the failed block
			msg := acc.Message()
			require.Len(t, msg.Content, 2)
			failed, ok := msg.Content[0].(llm.ToolCallBlock)
			require.True(t, ok)
			assert.Equal(t, tc.callID, failed.ID)
		})
	}
}
