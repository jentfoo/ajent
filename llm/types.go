package llm

import (
	"encoding/json"
	"fmt"
	"slices"
)

// Role is who produced a message.
type Role string

const (
	RoleSystem    Role = "system" // in Messages, see Request.System
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	// RoleTool is decode only: transcripts from providers that use the role carry
	// it. Tool replies are built as user turns via ToolResult.
	RoleTool Role = "tool"
)

// BlockType discriminates a Block, and is what the transcript stores.
type BlockType string

const (
	BlockText       BlockType = "text"
	BlockThinking   BlockType = "thinking"
	BlockToolCall   BlockType = "tool_call"
	BlockToolResult BlockType = "tool_result"
	BlockImage      BlockType = "image"
)

// BlockTypes returns every block discriminator in declaration order, as a fresh
// copy so a caller cannot mutate the module's notion of the set. Code that
// switches over block types (the JSON decoder, the token estimator) is expected
// to cover all of them, and their tests walk this list, so a new block type
// belongs here as well as in its own switch.
func BlockTypes() []BlockType {
	return []BlockType{BlockText, BlockThinking, BlockToolCall, BlockToolResult, BlockImage}
}

// Origin records which provider, dialect and model produced a message. It is
// populated on response and rebuild for identity comparisons, and never reaches
// the transcript.
type Origin struct {
	Provider string
	Dialect  Dialect
	Model    string
}

// Message is one turn of the conversation.
type Message struct {
	Role    Role      `json:"role"`
	Content BlockList `json:"content"`
	// Meta is harness-owned data riding with the message, never sent to a
	// provider. Values must be JSON-serialisable, and decoding yields what
	// encoding/json produces (numbers as float64).
	Meta map[string]any `json:"meta,omitempty"`
	// Effort is the provider effort a reply ran at. Set by adapters whose dialect
	// replays effort changes in the conversation, read by those adapters alone.
	Effort string `json:"effort,omitempty"`

	// Origin is the model that produced this message, never serialized. Prepare
	// treats a mismatching Origin as foreign history. Set it per message on
	// rebuild, or StampOrigin for single-model history.
	Origin *Origin `json:"-"`
	// Stop is the reply's terminal reason, never serialized. Prepare drops a
	// StopError turn and its results, so a rebuilding harness sets it again.
	Stop StopReason `json:"-"`
}

// Block is one piece of message content. The unexported method seals the set.
// Values are the contract and every reader switches on them. A pointer to a
// block satisfies the interface through the value receivers and is tolerated,
// never the intended construction. Prepare normalises pointers away, and the
// public readers accept both forms.
type Block interface {
	blockType() BlockType
}

// BlockList is a block slice that round trips through JSON with the type
// discriminator each block needs to be decoded back.
type BlockList []Block

// TextBlock is plain text content.
type TextBlock struct {
	Text      string `json:"text"`
	Signature string `json:"signature,omitempty"` // responses item id + phase
}

// ThinkingBlock is model reasoning. It carries every provider's replay token,
// since dropping one is what breaks multi turn reasoning.
type ThinkingBlock struct {
	Text             string          `json:"text,omitempty"`
	Signature        string          `json:"signature,omitempty"`        // anthropic
	Redacted         string          `json:"redacted,omitempty"`         // anthropic redacted_thinking, base64 verbatim
	ItemID           string          `json:"itemId,omitempty"`           // openai responses item id
	Encrypted        string          `json:"encrypted,omitempty"`        // openai encrypted_content
	ReasoningDetails []byte          `json:"reasoningDetails,omitempty"` // openrouter reasoning_details, verbatim
	Field            string          `json:"field,omitempty"`            // originating reasoning delta name
	Item             json.RawMessage `json:"item,omitempty"`             // full serialized responses item
}

// ToolCallBlock is a tool invocation requested by the model.
type ToolCallBlock struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// ToolResultBlock is the outcome of a tool call, sent back to the model.
type ToolResultBlock struct {
	CallID   string    `json:"callId"`
	ToolName string    `json:"toolName,omitempty"` // matching call name, for result-name providers
	Content  BlockList `json:"content"`
	Display  string    `json:"display,omitempty"` // what history shows when it differs from Content
	Details  any       `json:"details,omitempty"` // structured detail for extensions and the transcript
	IsError  bool      `json:"isError,omitempty"`

	AddedToolNames []string `json:"addedToolNames,omitempty"` // tool references materialized into tools
}

// ImageBlock is image content.
type ImageBlock struct {
	MediaType string `json:"mediaType"`
	Data      []byte `json:"data"`
}

func (TextBlock) blockType() BlockType       { return BlockText }
func (ThinkingBlock) blockType() BlockType   { return BlockThinking }
func (ToolCallBlock) blockType() BlockType   { return BlockToolCall }
func (ToolResultBlock) blockType() BlockType { return BlockToolResult }
func (ImageBlock) blockType() BlockType      { return BlockImage }

// UnmarshalJSON reads the reasoningDetails key and the details key transcripts
// wrote before the rename, so a stored block stays replayable across it. The
// current key wins when a block carries both.
func (t *ThinkingBlock) UnmarshalJSON(b []byte) error {
	type plain ThinkingBlock // no methods, so no recursion
	var p struct {
		plain
		Details []byte `json:"details"`
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	if len(p.ReasoningDetails) == 0 {
		p.ReasoningDetails = p.Details
	}
	*t = ThinkingBlock(p.plain)
	return nil
}

// Text returns the message's text blocks joined with newlines. Thinking,
// tool-call and tool-result blocks do not contribute.
func (m Message) Text() string { return BlocksText(m.Content) }

// ToolCalls returns the assistant's tool-call blocks in content order. A
// pointer-held block is tolerated and returned as its value.
func (m Message) ToolCalls() []ToolCallBlock {
	var out []ToolCallBlock
	for _, b := range m.Content {
		if tc, ok := derefBlock(b).(ToolCallBlock); ok {
			out = append(out, tc)
		}
	}
	return out
}

// HasToolResults reports whether the message carries any tool result.
func (m Message) HasToolResults() bool {
	return slices.ContainsFunc(m.Content, func(b Block) bool { return b.blockType() == BlockToolResult })
}

// Text returns a message holding a single text block.
func Text(role Role, text string) Message {
	return Message{Role: role, Content: BlockList{TextBlock{Text: text}}}
}

// ToolResult returns block as the canonical tool reply: a user turn carrying
// that single block, the shape every dialect accepts.
func ToolResult(block ToolResultBlock) Message {
	return Message{Role: RoleUser, Content: BlockList{block}}
}

// blockEnvelope pairs a block with its discriminator on the wire.
type blockEnvelope struct {
	Type BlockType       `json:"type"`
	Data json.RawMessage `json:"data"`
}

// MarshalJSON encodes each block tagged with its type.
func (l BlockList) MarshalJSON() ([]byte, error) {
	envs := make([]blockEnvelope, len(l))
	for i, b := range l {
		data, err := json.Marshal(b)
		if err != nil {
			return nil, err
		}
		envs[i] = blockEnvelope{Type: b.blockType(), Data: data}
	}
	return json.Marshal(envs)
}

// UnmarshalJSON decodes blocks written by MarshalJSON.
func (l *BlockList) UnmarshalJSON(data []byte) error {
	var envs []blockEnvelope
	if err := json.Unmarshal(data, &envs); err != nil {
		return err
	}
	out := make(BlockList, len(envs))
	for i, e := range envs {
		b, err := decodeBlock(e)
		if err != nil {
			return err
		}
		out[i] = b
	}
	*l = out
	return nil
}

func decodeBlock(e blockEnvelope) (Block, error) {
	switch e.Type {
	case BlockText:
		return unmarshalBlock[TextBlock](e.Data)
	case BlockThinking:
		return unmarshalBlock[ThinkingBlock](e.Data)
	case BlockToolCall:
		return unmarshalBlock[ToolCallBlock](e.Data)
	case BlockToolResult:
		return unmarshalBlock[ToolResultBlock](e.Data)
	case BlockImage:
		return unmarshalBlock[ImageBlock](e.Data)
	default:
		return nil, fmt.Errorf("llm: unknown block type %q", e.Type)
	}
}

func unmarshalBlock[T Block](data []byte) (Block, error) {
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	return v, nil
}
