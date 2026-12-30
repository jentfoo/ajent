package wire

import (
	"encoding/json"
	"slices"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// vercelChatType is the gateway's type for a chat model.
const vercelChatType = "language"

// vercelToolTag marks a gateway model that accepts tool calls.
const vercelToolTag = "tool-use"

// vercelReasoningTag marks a gateway model that reasons.
const vercelReasoningTag = "reasoning"

// vercelModels is the Vercel AI Gateway GET /v1/models response. Ids are
// provider/model slugs, and the list covers every modality the gateway routes.
type vercelModels struct {
	Data []struct {
		ID            string   `json:"id"`
		Name          string   `json:"name"`
		Type          string   `json:"type"`
		ContextWindow int      `json:"context_window"`
		MaxTokens     int      `json:"max_tokens"`
		Tags          []string `json:"tags"`
		Modalities    struct {
			Input []string `json:"input"`
		} `json:"modalities"`
	} `json:"data"`
}

// parseVercelGatewayModels turns the gateway list into model entries, keeping
// the chat models that take tools: an agent cannot use the rest, and the list
// also carries embeddings, images, audio and evaluation models.
func parseVercelGatewayModels(body []byte) ([]config.ModelConfig, error) {
	var wire vercelModels
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, err
	}
	var out []config.ModelConfig
	for _, d := range wire.Data {
		if d.ID == "" || (d.Type != "" && d.Type != vercelChatType) ||
			!slices.Contains(d.Tags, vercelToolTag) {
			continue
		}
		m := config.ModelConfig{
			ID:        d.ID,
			Name:      d.Name,
			Reasoning: PtrOf(slices.Contains(d.Tags, vercelReasoningTag)),
		}
		if m.Name == "" {
			m.Name = d.ID
		}
		if d.ContextWindow > 0 {
			m.ContextWindow = &d.ContextWindow
		}
		if d.MaxTokens > 0 {
			m.MaxTokens = &d.MaxTokens
		}
		if imageModality(d.Modalities.Input) {
			m.Input = []llm.Modality{llm.ModalityText, llm.ModalityImage}
		}
		out = append(out, m)
	}
	return out, nil
}
