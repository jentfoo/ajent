package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/llm"
)

// mistralChatPath is the chat completions endpoint of the conversations dialect.
const mistralChatPath = "/chat/completions"

// mistralPromptModeReasoning asks a model without effort levels to reason.
const mistralPromptModeReasoning = "reasoning"

// mistralFinishError is the finish reason Mistral reports for a failed generation.
const mistralFinishError = "error"

// mistralAffinityHeader routes a request to the pod holding its cached prefix.
const mistralAffinityHeader = "x-affinity"

// chunk type names of Mistral's content lists.
const (
	chunkTypeText     = "text"
	chunkTypeThinking = "thinking"
	chunkTypeImageURL = "image_url"
)

// mistralProvider serves the mistral-conversations dialect.
type mistralProvider struct {
	client *httpClient
	name   string
}

// newMistralProvider returns a mistral-conversations provider.
func newMistralProvider(name string, client *httpClient) *mistralProvider {
	return &mistralProvider{client: client, name: name}
}

// Name returns the provider name.
func (p *mistralProvider) Name() string { return p.name }

// Stream sends a request and returns its normalized event stream.
func (p *mistralProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	body, err := buildMistralBody(req)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.do(ctx, httpReq{
		method: http.MethodPost, path: mistralChatPath, body: body,
		headers: mistralHeaders(req), classify: mistralClassifier(p.name),
		retry: boundRetry(req.Retry),
	})
	if err != nil {
		return nil, err
	}
	return newMistralStream(ctx, resp, req.Model.Caps, p.name, p.client.log), nil
}

// buildMistralBody marshals a request into a mistral-conversations body. It is
// pure, so request shape can be asserted without a server.
func buildMistralBody(req llm.Request) ([]byte, error) {
	req = llm.Prepare(req)
	caps := req.Model.Caps
	msgs, err := mistralMessages(req, caps)
	if err != nil {
		return nil, err
	}

	body := mistralRequest{Model: req.Model.ID, Messages: msgs, Stream: true}
	if req.MaxTokens > 0 {
		body.MaxTokens = &req.MaxTokens
	}
	if req.Temperature != nil && caps.Temperature {
		body.Temperature = req.Temperature
	}
	if len(req.Tools) > 0 {
		body.Tools = mistralTools(req.Tools, caps.SupportsStrict)
		if caps.ToolChoice {
			body.ToolChoice = compatToolChoice(req.ToolChoice)
		}
		// the wire default is on, so a model without parallel calls says so
		parallel := caps.ParallelTools
		body.ParallelToolCalls = &parallel
	}
	applyMistralReasoning(&body, req)
	if mistralCacheGate(req) {
		body.PromptCacheKey = clampPromptCacheKey(req.SessionID)
	}
	// configured and per-request extra keys win over our own, as on compat
	return marshalMerged(body, mergeExtra(caps.ExtraBody, req.ExtraBody))
}

// applyMistralReasoning writes the reasoning directive: prompt_mode under the
// mistral thinking format, else an effort whose off is Mistral's own "none".
// Unset sends nothing, leaving the model's default.
func applyMistralReasoning(body *mistralRequest, req llm.Request) {
	caps := req.Model.Caps
	if !caps.Reasoning {
		return
	}
	lvl := llm.EffectiveLevel(req.Model, req.Reasoning.Level)
	if lvl == llm.LevelUnset {
		return
	}
	if caps.Thinking == llm.ThinkingMistral {
		if lvl != llm.LevelOff {
			body.PromptMode = mistralPromptModeReasoning
		}
		return
	}
	if !caps.SupportsReasoningEffort {
		return
	}
	if lvl == llm.LevelOff {
		if e, ok := offValue(caps, llm.ValueNone); ok {
			body.ReasoningEffort = &e
		}
		return
	}
	if e, ok := levelValue(caps, lvl); ok && e != "" {
		body.ReasoningEffort = &e
	}
}

// mistralTools converts tool schemas, each carrying an explicit strict flag
// since Mistral's function tool shape spells it out.
func mistralTools(tools []llm.ToolSchema, strict bool) []compatTool {
	out := make([]compatTool, len(tools))
	for i, t := range tools {
		params := t.Parameters
		if len(params) == 0 {
			params = json.RawMessage("{}") // the parameters object is required
		}
		out[i] = compatTool{Type: typeFunction, Function: compatToolSchema{
			Name: t.Name, Description: t.Description, Parameters: params, Strict: &strict,
		}}
	}
	return out
}

// mistralMessages flattens the content model onto Mistral's message shapes. The
// prompt and any leading system messages render as one leading system message. A
// later one survives only on a model that accepts it, since Prepare folds the rest.
func mistralMessages(req llm.Request, caps llm.Capabilities) ([]mistralMessage, error) {
	ids := newMistralCallIDs()
	var lead []string
	if text := llm.BlocksText(req.System); strings.TrimSpace(text) != "" {
		lead = append(lead, text)
	}
	msgs := req.Messages
	for len(msgs) > 0 && msgs[0].Role == llm.RoleSystem {
		if text := llm.BlocksText(msgs[0].Content); strings.TrimSpace(text) != "" {
			lead = append(lead, text)
		}
		msgs = msgs[1:]
	}
	out := make([]mistralMessage, 0, len(msgs)+1)
	if len(lead) > 0 {
		out = append(out, mistralMessage{Role: roleSystem, Content: strings.Join(lead, "\n")})
	}
	for _, m := range msgs {
		if m.Role == llm.RoleSystem {
			if text := llm.BlocksText(m.Content); strings.TrimSpace(text) != "" {
				out = append(out, mistralMessage{Role: roleSystem, Content: text})
			}
			continue
		}
		converted, err := mistralMessageFor(m, caps, ids)
		if err != nil {
			return nil, err
		}
		out = append(out, converted...)
	}
	return out, nil
}

// mistralMessageFor converts one message, which may expand into several when it
// carries tool results. Tool call ids rewrite onto Mistral's form, each result
// in step with its call.
func mistralMessageFor(m llm.Message, caps llm.Capabilities, ids *mistralCallIDs) ([]mistralMessage, error) {
	var results []mistralMessage
	for _, b := range m.Content {
		tr, ok := b.(llm.ToolResultBlock)
		if !ok {
			continue
		}
		content, err := mistralResultContent(tr.Content, caps)
		if err != nil {
			return nil, err
		}
		results = append(results, mistralMessage{
			Role: roleTool, ToolCallID: ids.rewrite(tr.CallID), Name: tr.ToolName, Content: content,
		})
	}
	if len(results) > 0 && len(results) == len(m.Content) {
		return results, nil
	}

	msg := mistralMessage{Role: string(m.Role)}
	var chunks []mistralContentChunk
	for _, b := range m.Content {
		if tc, ok := b.(llm.ToolCallBlock); ok {
			msg.ToolCalls = append(msg.ToolCalls, mistralToolCall{
				ID: ids.rewrite(tc.ID), Type: typeFunction, Index: len(msg.ToolCalls),
				Function: compatToolFunction{Name: tc.Name, Arguments: string(tc.Input)},
			})
			continue
		}
		chunk, ok, err := mistralChunkFor(b, caps)
		if err != nil {
			return nil, err
		}
		if ok {
			chunks = append(chunks, chunk)
		}
	}
	if m.Role == llm.RoleAssistant {
		msg.Prefix = ptrOf(false)
		if len(chunks) > 0 {
			msg.Content = chunks // always the chunk list: thinking rides only in it
		}
	} else if content, ok := mistralPlainContent(chunks); ok {
		msg.Content = content
	} else if len(chunks) > 0 {
		msg.Content = chunks
	}
	// a message with nothing to send is dropped, unless a bridging assistant
	// placeholder must be spelled out
	if msg.Content == nil && len(msg.ToolCalls) == 0 {
		if caps.RequiresAssistantAfterToolResult && m.Role == llm.RoleAssistant {
			msg.Content = ""
		} else {
			return results, nil
		}
	}
	return append(results, msg), nil
}

// mistralResultContent renders a tool result's blocks as Mistral's tool message
// content: a plain string, or chunks once an image rides along.
func mistralResultContent(blocks llm.BlockList, caps llm.Capabilities) (any, error) {
	var chunks []mistralContentChunk
	for _, b := range blocks {
		chunk, ok, err := mistralChunkFor(b, caps)
		if err != nil {
			return nil, err
		}
		if ok {
			chunks = append(chunks, chunk)
		}
	}
	if content, ok := mistralPlainContent(chunks); ok {
		return content, nil
	}
	return chunks, nil
}

// mistralChunkFor converts one block into its chunk, reporting false for a
// block that sends nothing. An image on a model without image input is an error.
func mistralChunkFor(b llm.Block, caps llm.Capabilities) (mistralContentChunk, bool, error) {
	switch v := b.(type) {
	case llm.TextBlock:
		if strings.TrimSpace(v.Text) == "" {
			return mistralContentChunk{}, false, nil
		}
		return mistralContentChunk{Type: chunkTypeText, Text: v.Text}, true, nil
	case llm.ThinkingBlock:
		if strings.TrimSpace(v.Text) == "" {
			return mistralContentChunk{}, false, nil
		}
		return mistralContentChunk{Type: chunkTypeThinking,
			Thinking: []mistralTextChunk{{Type: chunkTypeText, Text: v.Text}}}, true, nil
	case llm.ImageBlock:
		if !caps.Images {
			return mistralContentChunk{}, false, errors.New("llm: model does not accept image input")
		}
		return mistralContentChunk{Type: chunkTypeImageURL,
			ImageURL: imageDataURL(v.MediaType, v.Data)}, true, nil
	}
	return mistralContentChunk{}, false, nil
}

// mistralPlainContent collapses text-only chunks into the string Mistral also
// accepts, reporting false when an image or thinking chunk keeps the list form.
func mistralPlainContent(chunks []mistralContentChunk) (string, bool) {
	if len(chunks) == 0 {
		return "", false
	}
	texts := make([]string, 0, len(chunks))
	for _, c := range chunks {
		if c.Type != chunkTypeText {
			return "", false
		}
		texts = append(texts, c.Text)
	}
	return strings.Join(texts, "\n"), true
}

// mistralCallIDs pairs each tool call with its result under one wire id for the
// life of one request, whatever the transcript recorded. Prepare already put a
// foreign id in Mistral's nine-character form, but two sources can land on the
// same one, so the first to claim a form keeps it and the next derives another.
type mistralCallIDs struct {
	wire  map[string]string // source id -> wire id
	owner map[string]string // wire id -> the source id that claimed it
}

func newMistralCallIDs() *mistralCallIDs {
	return &mistralCallIDs{wire: make(map[string]string), owner: make(map[string]string)}
}

// rewrite returns the wire id for id, deriving another one while a different
// source id holds its natural form.
func (m *mistralCallIDs) rewrite(id string) string {
	if w, ok := m.wire[id]; ok {
		return w
	}
	w := llm.MistralCallID(id)
	for attempt := 1; m.owner[w] != ""; attempt++ {
		w = llm.MistralCallID(id + ":" + strconv.Itoa(attempt))
	}
	m.wire[id] = w
	m.owner[w] = id
	return w
}

// mistralCacheGate reports whether this request carries the session cache key:
// caching active on a model that takes the explicit key. The affinity header
// shares it.
func mistralCacheGate(req llm.Request) bool {
	return req.Cache.Enabled && req.SessionID != "" && req.Model.Caps.SupportsExplicitPromptCache
}

// mistralHeaders overlays the cache-routing affinity key and the request's own
// headers onto the model's. The affinity key rides the prompt-cache gate, and
// a caller that set it keeps their value.
func mistralHeaders(req llm.Request) map[string]string {
	base := req.Model.Headers
	if setsAffinity(req) {
		base = maps.Clone(base)
		if base == nil {
			base = make(map[string]string, 1)
		}
		base[mistralAffinityHeader] = req.SessionID
	}
	return requestHeaders(base, req)
}

// setsAffinity reports whether the adapter sets the affinity key itself: the
// prompt-cache gate, never over a value the caller already carries.
func setsAffinity(req llm.Request) bool {
	return mistralCacheGate(req) &&
		!namesHeader(req.Model.Headers, mistralAffinityHeader) &&
		!namesHeader(req.Headers, mistralAffinityHeader)
}

// namesHeader reports whether headers carries key, whatever its case.
func namesHeader(headers map[string]string, key string) bool {
	return slices.ContainsFunc(bulk.MapKeysSlice(headers), func(k string) bool {
		return strings.EqualFold(k, key)
	})
}

// mistralClassifier returns the error classifier for the mistral-conversations
// dialect: the shared overflow and message-shape tables over Mistral's own
// error spellings.
func mistralClassifier(provider string) func(int, []byte) error {
	return func(status int, body []byte) error {
		var frame mistralErrFrame
		_ = json.Unmarshal(body, &frame)

		msg := strings.TrimSpace(string(body))
		if text := frame.errorText(); text != "" {
			msg = text
		}
		err := &llm.APIError{
			Provider: provider, Status: status, Code: frame.code(), Message: msg, Body: body,
		}
		text := msg + " " + err.Code
		if carriesOverflow(status, text) {
			return err.Overflow()
		}
		if is4xxStatus(status) && matchesMessageShape(text) {
			return err.MessageShape()
		}
		return err
	}
}

// mistralStream decodes a mistral-conversations event stream.
type mistralStream struct {
	ctx  context.Context
	resp *http.Response
	sse  *SSEReader
	name string
	st   *compatState
	*streamPump
}

func newMistralStream(ctx context.Context, resp *http.Response, caps llm.Capabilities,
	name string, log func(llm.HTTPLogEvent)) *mistralStream {
	s := &mistralStream{
		ctx: ctx, resp: resp, name: name,
		sse: NewSSEReader(resp.Body, 0),
		st:  newCompatState(caps),
	}
	s.streamPump = newStreamPump(ctx, resp.Body, s.readFrame, log)
	return s
}

// readFrame decodes one SSE frame into zero or more events.
func (s *mistralStream) readFrame() []llm.Event {
	frame, err := s.sse.Next(s.ctx)
	if err != nil {
		return s.finish(err)
	} else if frame.IsDone() {
		return s.finish(io.EOF)
	}

	var chunk mistralChunk
	if err = json.Unmarshal(frame.Data, &chunk); err != nil {
		return s.finish(err)
	}
	if len(chunk.Choices) == 0 && chunk.isError() {
		return s.finish(frameAPIError(s.name, chunk.frameCode(), chunk.errorText()))
	}

	var events []llm.Event
	if !s.st.sawMeta {
		s.st.sawMeta = true
		events = append(events, llm.Event{
			Type: llm.EventMessageStart, Meta: &llm.StreamMeta{Model: chunk.Model, RequestID: chunk.ID},
		})
	}
	if chunk.Usage != nil {
		s.st.usage = chunk.Usage.toUsage()
		events = append(events, llm.Event{Type: llm.EventUsage, Usage: s.st.usage})
	}
	for _, c := range chunk.Choices {
		events = append(events, s.decodeDelta(c)...)
		if s.done {
			break // an error finish reason ended the stream mid-frame
		}
	}
	return events
}

// decodeDelta turns one choice delta into events. Content arrives as a string
// or as typed chunks, and an empty text delta opens nothing, so thinking
// framed by empty deltas still assembles one block.
func (s *mistralStream) decodeDelta(c mistralChoi) []llm.Event {
	st := s.st
	var events []llm.Event
	for _, part := range c.Delta.Content.parts() {
		text := part.text
		if st.caps.ThinkOpen != "" && text != "" {
			var thinking string
			text, thinking = st.split.Write(text)
			part.thinking += thinking
		}
		events = append(events, st.emitContent(part.thinking, text)...)
	}
	for _, tc := range c.Delta.ToolCalls {
		if st.tools == nil {
			st.tools = newToolAccumulator(st.blocks)
		}
		id := tc.ID
		if id == jsonNull { // Mistral's spelling of an absent id
			id = ""
		}
		events = append(events, st.tools.Delta(tc.Index, id, tc.Function.Name, tc.Function.arguments())...)
	}
	if c.FinishReason == "" {
		return events
	}
	st.stopRaw = c.FinishReason
	st.sawFinish = true
	if c.FinishReason == mistralFinishError {
		// a failed generation keeps what streamed. Mistral reports transient
		// server failures this way, so the turn retries
		err := &llm.APIError{Provider: s.name, Retryable: true,
			Message: fmt.Sprintf("generation failed (finish_reason %q)", c.FinishReason)}
		return append(events, s.finish(err)...)
	}
	st.stop = mistralStopReason(c.FinishReason)
	if st.tools != nil {
		// the finish reason ends generation, so the streamed calls are complete
		events = append(events, st.closeBlocks()...)
	}
	return events
}

// finish drains the accumulators and emits the terminal events.
func (s *mistralStream) finish(cause error) []llm.Event {
	if s.done {
		return nil
	}
	return s.st.terminate(s.streamPump, cause)
}

// mistralStopReason maps a Mistral finish_reason onto the shared vocabulary.
// The error reason never reaches here: it ends the stream with an error.
func mistralStopReason(s string) llm.StopReason {
	if strings.EqualFold(s, "model_length") {
		return llm.StopMaxTokens
	}
	return stopReasonFrom(s)
}

// mistralPart is one content item's contribution: a thinking delta, a text
// delta, or either once an inline tag split ran over the text.
type mistralPart struct {
	thinking string
	text     string
}

// parts flattens the content field into items in arrival order. Empty text and
// unknown chunk types contribute nothing.
func (c mistralContent) parts() []mistralPart {
	if c.Text != "" {
		return []mistralPart{{text: c.Text}}
	}
	var out []mistralPart
	for _, ch := range c.Chunks {
		switch ch.Type {
		case chunkTypeThinking:
			var b strings.Builder
			for _, t := range ch.Thinking {
				b.WriteString(t.Text)
			}
			if b.Len() > 0 {
				out = append(out, mistralPart{thinking: b.String()})
			}
		case chunkTypeText:
			if ch.Text != "" {
				out = append(out, mistralPart{text: ch.Text})
			}
		}
	}
	return out
}
