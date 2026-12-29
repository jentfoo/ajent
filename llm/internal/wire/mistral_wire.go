package wire

import (
	"encoding/json"

	"github.com/jentfoo/ajent/llm"
)

// jsonNull is the JSON literal a vendor sends for an absent value.
const jsonNull = "null"

// mistralRequest is a mistral-conversations request body: the chat-completions
// scalar keys under Mistral's own spellings, over its message chunk shapes.
type mistralRequest struct {
	Model             string           `json:"model"`
	Messages          []mistralMessage `json:"messages"`
	Stream            bool             `json:"stream"`
	MaxTokens         *int             `json:"max_tokens,omitempty"`
	Temperature       *float64         `json:"temperature,omitempty"`
	Tools             []compatTool     `json:"tools,omitempty"`
	ToolChoice        any              `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool            `json:"parallel_tool_calls,omitempty"`
	PromptMode        string           `json:"prompt_mode,omitempty"`
	ReasoningEffort   *string          `json:"reasoning_effort,omitempty"`
	PromptCacheKey    string           `json:"prompt_cache_key,omitempty"`
}

// mistralMessage is one message on the wire. Content is a string or a chunk
// list. Prefix rides on assistant messages only.
type mistralMessage struct {
	Role       string            `json:"role"`
	Content    any               `json:"content,omitempty"`
	ToolCalls  []mistralToolCall `json:"tool_calls,omitempty"`
	ToolCallID string            `json:"tool_call_id,omitempty"`
	Name       string            `json:"name,omitempty"`
	Prefix     *bool             `json:"prefix,omitempty"`
}

// mistralToolCall is a tool invocation on an assistant message.
type mistralToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Index    int                `json:"index"`
	Function compatToolFunction `json:"function"`
}

// mistralContentChunk is one typed item of a content list: text, replayed
// thinking, or an inline image. The chunk type names which fields it carries.
type mistralContentChunk struct {
	Type     string             `json:"type"`
	Text     string             `json:"text,omitempty"`
	Thinking []mistralTextChunk `json:"thinking,omitempty"`
	ImageURL string             `json:"image_url,omitempty"`
}

// mistralTextChunk is one text part inside a thinking chunk.
type mistralTextChunk struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// mistralChunk is one streamed chat completion chunk. The embedded error
// frame is set only on a frame carrying an error instead of content.
type mistralChunk struct {
	ID      string        `json:"id"`
	Model   string        `json:"model"`
	Choices []mistralChoi `json:"choices"`
	Usage   *mistralUsage `json:"usage"`
	mistralErrFrame
}

// mistralErrFrame is the error-bearing part of a Mistral response: flat as
// Mistral reports it, or nested under error as an OpenAI-compatible proxy
// wraps it. Message and detail may be a string or a structured value.
type mistralErrFrame struct {
	Message json.RawMessage `json:"message"`
	Type    string          `json:"type"`
	Code    any             `json:"code"`
	Detail  json.RawMessage `json:"detail"`
	Error   *compatErrObj   `json:"error"`
}

// isError reports a body carrying an error rather than content. A field spelled
// as the JSON null is an absent value, as on a final choices-empty chunk.
func (f mistralErrFrame) isError() bool {
	if f.Error != nil {
		return true
	}
	for _, raw := range []json.RawMessage{f.Message, f.Detail} {
		if len(raw) > 0 && string(raw) != jsonNull {
			return true
		}
	}
	return false
}

// code returns the vendor code: Mistral's digits, else its error type.
func (f mistralErrFrame) code() string {
	if f.Error != nil {
		return f.Error.codeString()
	}
	if c := (&compatErrObj{Code: f.Code}).codeString(); c != "" {
		return c
	}
	return f.Type
}

// frameCode names the code a mid-stream frame resolves to a status: the type
// when the shared table knows it, else the vendor code.
func (f mistralErrFrame) frameCode() string {
	typ := f.Type
	if f.Error != nil {
		typ = f.Error.Type
	}
	if _, ok := frameStatuses[typ]; ok {
		return typ
	}
	return f.code()
}

// errorText picks the readable text out of Mistral's spellings: the message, a
// bare detail (401 and validation failures), or the nested object's message.
func (f mistralErrFrame) errorText() string {
	if f.Error != nil {
		return f.Error.Message
	}
	for _, raw := range []json.RawMessage{f.Message, f.Detail} {
		if len(raw) == 0 || string(raw) == jsonNull {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return string(raw) // a structured validation detail rides as its JSON
	}
	return ""
}

type mistralChoi struct {
	Index        int          `json:"index"`
	Delta        mistralDelta `json:"delta"`
	FinishReason string       `json:"finish_reason"`
}

// mistralDelta is the incremental content of one choice.
type mistralDelta struct {
	Content   mistralContent     `json:"content"`
	ToolCalls []mistralToolDelta `json:"tool_calls"`
}

// mistralContent is a delta content field: a bare string or a chunk list, null
// or absent when the frame carries none.
type mistralContent struct {
	Text   string
	Chunks []mistralContentChunk
}

// UnmarshalJSON decodes either spelling of the content field.
func (c *mistralContent) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == jsonNull {
		return nil
	}
	if data[0] == '"' {
		return json.Unmarshal(data, &c.Text)
	}
	return json.Unmarshal(data, &c.Chunks)
}

// mistralToolDelta is one tool_calls entry of a delta. Arguments arrive as
// JSON fragments in a string, or whole as an object. Index defaults to zero.
type mistralToolDelta struct {
	ID       string          `json:"id"`
	Index    int             `json:"index"`
	Function mistralFunction `json:"function"`
}

type mistralFunction struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// arguments renders the delta's argument fragment: the string verbatim, an
// object as its own JSON text, nothing when absent or null.
func (f mistralFunction) arguments() string {
	raw := f.Arguments
	if len(raw) == 0 || string(raw) == jsonNull {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	return string(raw)
}

// mistralUsage is the token report on the final chunk. Cached prompt tokens
// arrive under several spellings across Mistral's API generations.
type mistralUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	PromptTokenDetails struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_token_details"`
	PromptTokensDetailsCamel struct {
		CachedTokens *int `json:"cachedTokens"`
	} `json:"promptTokensDetails"`
	PromptTokenDetailsCamel struct {
		CachedTokens *int `json:"cachedTokens"`
	} `json:"promptTokenDetails"`
	NumCachedTokens         *int `json:"num_cached_tokens"`
	NumCachedTokensCamel    *int `json:"numCachedTokens"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// toUsage converts a wire usage report. Cached tokens never exceed the prompt.
func (u *mistralUsage) toUsage() llm.Usage {
	if u == nil {
		return llm.Usage{}
	}
	var cacheRead int
	for _, c := range []*int{
		u.PromptTokensDetails.CachedTokens, u.PromptTokenDetails.CachedTokens,
		u.PromptTokensDetailsCamel.CachedTokens, u.PromptTokenDetailsCamel.CachedTokens,
		u.NumCachedTokens, u.NumCachedTokensCamel,
	} {
		if c != nil {
			cacheRead = *c
			break
		}
	}
	cacheRead = min(u.PromptTokens, max(0, cacheRead))
	return llm.Usage{
		Input:     max(0, u.PromptTokens-cacheRead),
		Output:    u.CompletionTokens,
		CacheRead: cacheRead,
		Reasoning: u.CompletionTokensDetails.ReasoningTokens,
	}
}
