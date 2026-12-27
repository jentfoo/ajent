package wire

import (
	"encoding/json"
	"slices"

	"github.com/jentfoo/ajent/llm"
)

const (
	respTypeMessage        = "message"
	respTypeFunction       = "function_call"
	respTypeFuncOutput     = "function_call_output"
	respTypeReasoning      = "reasoning"
	respTypeAdditionalTls  = "additional_tools" // injects deferred tools mid-conversation
	respTypeToolSearchCall = "tool_search_call"
	// respTypeToolSearchOut is the client-supplied tool list answering a search call.
	respTypeToolSearchOut = "tool_search_output"
	// valueClient is the client-executed tool search execution mode.
	valueClient        = "client"
	statusCompleted    = "completed"
	respInputText      = "input_text"
	respOutputText     = "output_text"
	respInputImage     = "input_image"
	respContentRefusal = "refusal" // message content part carrying a refusal
	respTypeCustom     = "custom"  // grammar-constrained tool on openai responses
	// respEncryptedInclude asks for the reasoning payload needed to replay a
	// turn without the server storing it.
	respEncryptedInclude = "reasoning.encrypted_content"
)

// respMinOutputTokens is openai's floor on max_output_tokens, below which a request is rejected.
const respMinOutputTokens = 16

// openaiPromptCacheKeyLimit is the API's cap on prompt_cache_key length.
const openaiPromptCacheKeyLimit = 64

// clampPromptCacheKey trims a session id to the key length openai accepts.
func clampPromptCacheKey(key string) string {
	if len(key) <= openaiPromptCacheKeyLimit {
		return key
	}
	return key[:openaiPromptCacheKeyLimit]
}

// respRequest is a Responses API request body.
type respRequest struct {
	Model           string         `json:"model"`
	Input           []respItem     `json:"input"`
	Instructions    string         `json:"instructions,omitempty"`
	Tools           []respTool     `json:"tools,omitempty"`
	ToolChoice      any            `json:"tool_choice,omitempty"`
	MaxOutputTokens *int           `json:"max_output_tokens,omitempty"`
	Temperature     *float64       `json:"temperature,omitempty"`
	Reasoning       *respReasoning `json:"reasoning,omitempty"`
	Include         []string       `json:"include,omitempty"`
	Store           *bool          `json:"store,omitempty"`
	Stream          bool           `json:"stream"`
	ParallelTools   *bool          `json:"parallel_tool_calls,omitempty"`
	PromptCacheKey  string         `json:"prompt_cache_key,omitempty"`
}

// respReasoning asks for reasoning at a given effort.
type respReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// respItem is one element of the input list. Only the fields for its type are
// set, which is why they are all optional.
type respItem struct {
	Type    string        `json:"type"`
	Role    string        `json:"role,omitempty"`
	Content []respContent `json:"content,omitempty"`

	ID          string     `json:"id,omitempty"`
	CallID      string     `json:"call_id,omitempty"`
	Name        string     `json:"name,omitempty"`
	Arguments   string     `json:"arguments,omitempty"`
	Execution   *respExec  `json:"execution,omitempty"` // tool_search execution mode
	Status      string     `json:"status,omitempty"`
	Tools       []respTool `json:"tools,omitempty"` // additional_tools / tool_search_output payloads
	SearchLimit *int       `json:"limit,omitempty"` // tool_search_call result cap
	Query       string     `json:"query,omitempty"` // tool_search_call query text
	// Output is a plain text string or an array of input_text/input_image parts
	// when a tool result carries images the model accepts.
	Output any `json:"output,omitempty"`

	EncryptedContent string `json:"encrypted_content,omitempty"`
	// Summary is the decoded reasoning summary. A replay stub sets it to an
	// empty non-nil slice so "summary":[] survives omitempty on the wire.
	Summary any             `json:"summary,omitempty"`
	Phase   string          `json:"phase,omitempty"` // responses message phase
	Raw     json.RawMessage `json:"-"`               // verbatim item, for replay
}

// MarshalJSON returns the captured raw item verbatim when present so a reasoning
// block replays byte-identical. Otherwise it encodes the fields.
func (i respItem) MarshalJSON() ([]byte, error) {
	if len(i.Raw) > 0 {
		return i.Raw, nil
	}
	type alias respItem
	return json.Marshal(alias(i))
}

// UnmarshalJSON decodes the fields and keeps a clone of the input for verbatim
// replay. The type alias drops these methods so no recursion happens.
func (i *respItem) UnmarshalJSON(data []byte) error {
	type alias respItem
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	a.Raw = slices.Clone(data)
	*i = respItem(a)
	return nil
}

// respContent is one piece of message content. Output refusals carry their text
// in the refusal field, not text.
type respContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Refusal  string `json:"refusal,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

// respTool is a tool definition. Unlike chat-completions it is flat, not nested under a function key.
type respTool struct {
	Type         string          `json:"type"`
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	Parameters   json.RawMessage `json:"parameters,omitempty"` // function tools
	Format       *respToolFormat `json:"format,omitempty"`     // custom grammar tools
	Strict       *bool           `json:"strict,omitempty"`     // explicit non-strict under the strict gate
	DeferLoading *bool           `json:"defer_loading,omitempty"`
}

// respToolFormat is the constrained-sampling shape of a custom tool.
type respToolFormat struct {
	Type       string `json:"type"` // grammar
	Syntax     string `json:"syntax,omitempty"`
	Definition string `json:"definition,omitempty"`
}

// respExec names the deferred-tool search execution mode.
type respExec struct {
	Mode string `json:"type"` // client for tool_search
}

type respEvent struct {
	Type           string       `json:"type"`
	OutputIndex    int          `json:"output_index"`
	ItemID         string       `json:"item_id"`
	Delta          string       `json:"delta"`
	Item           *respItem    `json:"item"`
	Response       *respPayload `json:"response"`
	SequenceNumber int          `json:"sequence_number"`
	Message        string       `json:"message"`
	Code           string       `json:"code"`
}

// respPayload is the response object carried by lifecycle frames.
type respPayload struct {
	ID                string                 `json:"id"`
	Model             string                 `json:"model"`
	Status            string                 `json:"status"`
	Output            []respItem             `json:"output"`
	Usage             *respUsage             `json:"usage"`
	Error             *respError             `json:"error"`
	IncompleteDetails *respIncompleteDetails `json:"incomplete_details,omitempty"`
}

// respIncompleteDetails names why a response stopped before completing.
type respIncompleteDetails struct {
	Reason string `json:"reason"`
}

type respError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type respUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	InputTokensDetails struct {
		CachedTokens     *int `json:"cached_tokens,omitempty"`
		CacheWriteTokens *int `json:"cache_write_tokens,omitempty"`
	} `json:"input_tokens_details,omitempty"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details,omitempty"`
}

// toUsage converts a wire usage report.
func (u *respUsage) toUsage() llm.Usage {
	if u == nil {
		return llm.Usage{}
	}
	var cacheRead int
	if u.InputTokensDetails.CachedTokens != nil {
		cacheRead = *u.InputTokensDetails.CachedTokens
	}
	var cacheWrite int
	if u.InputTokensDetails.CacheWriteTokens != nil {
		cacheWrite = *u.InputTokensDetails.CacheWriteTokens
	}
	return llm.Usage{
		Input:      max(0, u.InputTokens-cacheRead-cacheWrite),
		Output:     u.OutputTokens,
		CacheRead:  cacheRead,
		CacheWrite: cacheWrite,
		Reasoning:  u.OutputTokensDetails.ReasoningTokens,
	}
}

const maxReplayTextID = 64
