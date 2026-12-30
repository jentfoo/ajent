package wire

import (
	"encoding/json"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

// openCodeProtocol is a protocol OpenCode serves a model on, spelled as its
// model list spells it.
type openCodeProtocol string

const (
	openCodeResponses   openCodeProtocol = "responses"
	openCodeMessages    openCodeProtocol = "messages"
	openCodeCompletions openCodeProtocol = "chat-completions"
)

// openCodeDialects maps the protocols ajent speaks onto their dialects. A model
// listed only on another one (Google's, embeddings, System One) is skipped.
var openCodeDialects = map[openCodeProtocol]llm.Dialect{
	openCodeResponses:   llm.DialectOpenAIResponses,
	openCodeMessages:    llm.DialectAnthropic,
	openCodeCompletions: llm.DialectOpenAICompletions,
}

// openCodePreference orders the speakable protocols when the list recommends
// none of them: the native protocols before generic chat-completions.
var openCodePreference = []openCodeProtocol{openCodeResponses, openCodeMessages, openCodeCompletions}

// openCodeAPI is one protocol endpoint a model is served on.
type openCodeAPI struct {
	BaseURL string `json:"base_url"`
}

// openCodeModels is the OpenCode GET /v1/models response: every model names
// the protocol endpoints it is served on and the one OpenCode recommends.
type openCodeModels struct {
	Data []struct {
		ID             string                 `json:"id"`
		Name           string                 `json:"name"`
		RecommendedAPI string                 `json:"recommended_api"`
		API            map[string]openCodeAPI `json:"api"`
		Capabilities   openCodeCapabilities   `json:"capabilities"`
		Modalities     struct {
			Input []string `json:"input"`
		} `json:"modalities"`
		Limit struct {
			Context int `json:"context"`
			Output  int `json:"output"`
		} `json:"limit"`
	} `json:"data"`
}

// openCodeCapabilities is what the list says a model accepts. Nil means the
// list said nothing.
type openCodeCapabilities struct {
	Tools *struct {
		Supported bool `json:"supported"`
	} `json:"tools"`
	Reasoning *struct {
		Supported bool `json:"supported"`
	} `json:"reasoning"`
}

// parseOpenCodeModels turns the OpenCode list into model entries carrying the
// api and baseUrl each model is served on, so one provider serves several
// dialects at once.
func parseOpenCodeModels(body []byte) ([]config.ModelConfig, error) {
	var wire openCodeModels
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, err
	}
	var out []config.ModelConfig
	for _, d := range wire.Data {
		dialect, baseURL, ok := openCodeEndpoint(d.API, d.RecommendedAPI)
		if d.ID == "" || !ok || (d.Capabilities.Tools != nil && !d.Capabilities.Tools.Supported) {
			continue
		}
		m := config.ModelConfig{ID: d.ID, Name: d.Name, API: dialect, BaseURL: baseURL}
		if m.Name == "" {
			m.Name = d.ID
		}
		if d.Capabilities.Reasoning != nil {
			m.Reasoning = PtrOf(d.Capabilities.Reasoning.Supported)
		}
		if d.Limit.Context > 0 {
			m.ContextWindow = &d.Limit.Context
		}
		if d.Limit.Output > 0 {
			m.MaxTokens = &d.Limit.Output
		}
		if imageModality(d.Modalities.Input) {
			m.Input = []llm.Modality{llm.ModalityText, llm.ModalityImage}
		}
		out = append(out, m)
	}
	return out, nil
}

// openCodeEndpoint returns the dialect and base URL a model is served on: its
// recommended protocol when ajent speaks it, else the first preferred one
// listed. False when the model sits only on a protocol ajent cannot speak.
func openCodeEndpoint(apis map[string]openCodeAPI, recommended string) (llm.Dialect, string, bool) {
	order := bulk.SlicePrepend(openCodeProtocol(recommended), openCodePreference)
	for _, p := range order {
		dialect, speakable := openCodeDialects[p]
		api, listed := apis[string(p)]
		if !speakable || !listed || api.BaseURL == "" {
			continue
		}
		// the messages adapter spells /v1/messages out itself, so the listed /v1
		// is dropped, as the Anthropic SDK convention does
		if p == openCodeMessages {
			api.BaseURL = stripV1Suffix(api.BaseURL)
		}
		return dialect, api.BaseURL, true
	}
	return llm.DialectUnset, "", false
}
