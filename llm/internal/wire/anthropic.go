package wire

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/llm/config"
)

const (
	// minThinkingBudget is the smallest budget the Messages API accepts.
	minThinkingBudget = 1024
	// betaInterleavedThinking enables interleaved thinking, which streams each
	// thought as it happens. Without it thoughts arrive only at message_stop.
	betaInterleavedThinking = "interleaved-thinking-2025-05-14"
	// betaFineGrainedTools streams tool input arguments in smaller deltas when
	// eager streaming is off.
	betaFineGrainedTools = "fine-grained-tool-streaming-2025-05-14"
	// betaTools2025 enables message tool references for defer_loading tools.
	betaTools2025 = "tools-2025-05-19"
	// maxCacheBreakpoints is the API limit on cache_control markers.
	maxCacheBreakpoints = 4
	// longCacheTTL is the extended retention tier, for models that offer it.
	longCacheTTL = "1h"
)

// Session-affinity header names, hyphenated: nginx drops underscore
// names by default and Envoy rejects them.
const (
	// clientRequestIDHeader carries a caller-supplied id for proxy pinning.
	clientRequestIDHeader = "x-client-request-id"
	// sessionIDHeader is read by the Codex backend on the Responses dialect.
	sessionIDHeader = "session-id"
	// routerSessionIDHeader is read by routing proxies on OpenAI-compatible endpoints.
	routerSessionIDHeader = "x-session-id"
	// affinityHeader is the cache-routing name gateways and the Anthropic dialect read.
	affinityHeader = "x-session-affinity"
	// opencodeSessionHeader is the per-conversation routing name OpenCode reads
	// on every protocol it serves, and rejects a request without.
	opencodeSessionHeader = "x-opencode-session"
)

// affinityNoSession is the SessionAffinityFormat for OpenAI-compatible servers
// with no session header, leaving only the request id for affinity.
const affinityNoSession = "openai-nosession"

// anthropicProvider serves the Messages API.
type anthropicProvider struct {
	client *httpClient
	name   string
}

// parseAnthropicModels turns the /v1/models response into model entries.
func parseAnthropicModels(body []byte) ([]config.ModelConfig, error) {
	var wire antModels
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, err
	}
	out := make([]config.ModelConfig, 0, len(wire.Data))
	for _, d := range wire.Data {
		if d.ID == "" {
			continue
		}
		m := config.ModelConfig{ID: d.ID, Name: d.ID}
		if d.DisplayName != "" {
			m.Name = d.DisplayName
		}
		out = append(out, m)
	}
	return out, nil
}

// newAnthropicProvider returns a Messages API provider.
func newAnthropicProvider(name string, client *httpClient) *anthropicProvider {
	return &anthropicProvider{client: client, name: name}
}

// Name returns the provider name.
func (p *anthropicProvider) Name() string { return p.name }

// Stream sends a request and returns its normalized event stream.
func (p *anthropicProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	body, err := buildAnthropicBody(req)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.do(ctx, httpReq{
		method: http.MethodPost, path: "/v1/messages", body: body,
		headers: anthropicHeaders(req), classify: anthropicClassifier(p.name),
		retry: boundRetry(req.Retry),
	})
	if err != nil {
		return nil, err
	}
	return newAnthropicStream(ctx, resp, p.name, p.client.log), nil
}

// CountTokens returns the exact input token count from the provider. It costs a
// network round trip per call, so callers use it on demand rather than per keystroke.
func (p *anthropicProvider) CountTokens(ctx context.Context, req llm.Request) (int, error) {
	body, err := buildAnthropicBody(req)
	if err != nil {
		return 0, err
	}
	// count_tokens rejects the streaming, sampling and extra-body fields
	var trimmed map[string]json.RawMessage
	if err = json.Unmarshal(body, &trimmed); err != nil {
		return 0, err
	}
	for _, k := range []string{"stream", llm.FieldMaxTokens, "temperature", "output_config"} {
		delete(trimmed, k)
	}
	for k := range anthropicExtra(req) {
		delete(trimmed, k)
	}
	body, err = json.Marshal(trimmed)
	if err != nil {
		return 0, err
	}

	resp, err := p.client.do(ctx, httpReq{
		method: http.MethodPost, path: "/v1/messages/count_tokens", body: body,
		headers: anthropicHeaders(req), classify: anthropicClassifier(p.name),
	})
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	var out antCountResponse
	if err = json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.InputTokens, nil
}

// buildAnthropicBody marshals a request into a Messages API body. It is pure,
// so request shape can be asserted without a server.
func buildAnthropicBody(req llm.Request) ([]byte, error) {
	req = llm.Prepare(req)
	caps := req.Model.Caps
	deferred := anthropicDeferredNames(req.Tools, caps)
	msgs, err := anthropicMessages(req, caps, deferred)
	if err != nil {
		return nil, err
	}

	level := llm.EffectiveLevel(req.Model, req.Reasoning.Level)
	// unset writes no thinking field at all, off still names its disabled marker
	writeThinking := caps.Dialect == llm.DialectAnthropic && caps.Reasoning && level != llm.LevelUnset
	on := writeThinking && level != llm.LevelOff

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = req.Model.MaxOutput
	}
	// the thinking budget eats into max_tokens, so it is inflated to keep a full
	// answer window. Adaptive models replace the budget with an effort instead.
	var budget int
	if on && !caps.ForceAdaptiveThinking {
		// the ceiling is model-fixed, so budget_tokens never drifts mid-session
		budget = thinkingBudget(caps, level, req.Reasoning.Budget, llm.MaxOutputFor(req.Model, 0))
		maxTokens += budget
		if req.Model.MaxOutput > 0 {
			maxTokens = min(maxTokens, req.Model.MaxOutput)
		}
	}

	body := antRequest{
		Model:     req.Model.ID,
		MaxTokens: maxTokens,
		Messages:  msgs,
		Stream:    true,
	}
	if len(req.System) > 0 {
		body.System = []antBlock{{Type: antTypeText, Text: llm.BlocksText(req.System)}}
	}
	if len(req.Tools) > 0 {
		body.Tools = anthropicTools(req.Tools, caps, deferred)
		body.ToolChoice = anthropicToolChoice(req.ToolChoice)
	}

	switch {
	case on && caps.ForceAdaptiveThinking:
		// display summarized keeps thinking text streaming on adaptive models
		body.Thinking = &antThinking{Type: antThinkAdaptive, Display: "summarized"}
		if effort := anthropicEffort(caps, level); effort != "" {
			body.OutputConfig = &antOutputConfig{Effort: effort}
		}
	case on && budget > 0:
		body.Thinking = &antThinking{Type: antThinkEnabled, BudgetTokens: budget,
			Display: "summarized"}
	case writeThinking && !on:
		// a model that can honor off gets the explicit shape, deepseek parity
		body.Thinking = &antThinking{Type: antThinkDisabled}
	default:
	}

	if body.Thinking == nil || body.Thinking.Type == antThinkDisabled {
		if req.Temperature != nil && caps.Temperature {
			// the API rejects any temperature but the default while thinking is on,
			// so it is dropped rather than surfaced as an error the user cannot act on
			body.Temperature = req.Temperature
		}
	}

	if req.Cache.Enabled && caps.PromptCache {
		applyCacheBreakpoints(&body, req.Cache.KeepLast, caps.LongCache, caps.CacheControlOnTools)
	}
	// configured extra keys win over our own, like the openai dialects
	return marshalMerged(body, anthropicExtra(req))
}

// anthropicExtra returns the request's extra body keys over the model's.
func anthropicExtra(req llm.Request) map[string]json.RawMessage {
	return mergeExtra(req.Model.Caps.ExtraBody, req.ExtraBody)
}

// thinkingBudget returns the reasoning token budget for a resolved level, or zero
// when it cannot fit under ceiling with the answer floor kept.
func thinkingBudget(caps llm.Capabilities, level llm.Level, explicitBudget int, ceiling int) int {
	if caps.Dialect != llm.DialectAnthropic || !caps.Reasoning || level == llm.LevelOff {
		return 0
	}
	budget := explicitBudget
	if budget <= 0 {
		budget = caps.Budgets[level]
	}
	// the API rejects budgets below its minimum, so small explicit ones are raised
	if budget < minThinkingBudget {
		budget = minThinkingBudget
	}
	// the shared answer floor keeps reasoning from eating the whole output, and a
	// ceiling too small to leave any room drops thinking entirely
	headroom := max(0, ceiling-minAnswerTokens)
	if budget > headroom {
		budget = headroom
	}
	if budget < minThinkingBudget {
		return 0
	}
	return budget
}

// anthropicEffort returns the adaptive-thinking effort for a level: the model's
// configured value when it has one, else low for minimal and low, medium for
// medium, and high for everything above.
func anthropicEffort(caps llm.Capabilities, l llm.Level) string {
	if v, ok := caps.LevelMap[l]; ok && v != nil {
		return *v
	}
	switch l {
	case llm.LevelMinimal, llm.LevelLow:
		return "low"
	case llm.LevelMedium:
		return "medium"
	default:
		return "high"
	}
}

// anthropicMessages converts the content model, collapsing to the user and
// assistant roles the API accepts. A system role that still reaches it is
// mid-conversation, since llm.Prepare lifts a leading one into System, and the
// dialect has no slot for it, so the request fails rather than lose it.
func anthropicMessages(req llm.Request, caps llm.Capabilities, deferred map[string]struct{}) ([]antMessage, error) {
	msgs := req.Messages // already normalized by llm.Prepare
	out := make([]antMessage, 0, len(msgs))
	// loaded dedups reference materialization across the whole request so a name
	// listed by two results is not offered twice.
	loaded := make(map[string]bool)

	for i, m := range msgs {
		if m.Role == llm.RoleSystem {
			return nil, fmt.Errorf("llm: system message at index %d has no slot on the anthropic dialect; "+
				"put the prompt in Request.System or at the head of Messages", i)
		}
		blocks, err := anthropicBlocks(m.Content, caps, deferred, loaded)
		if err != nil {
			return nil, err
		} else if len(blocks) == 0 {
			continue
		}
		role := roleAssistant
		if m.Role != llm.RoleAssistant {
			role = roleUser // tool results ride on a user message
		}
		// consecutive same role messages must be merged, which is what a tool
		// result following a user turn would otherwise produce
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, blocks...)
			continue
		}
		out = append(out, antMessage{Role: role, Content: blocks})
	}
	return out, nil
}

// anthropicBlocks converts content blocks to their wire form. deferred names the
// tools offered load-on-demand and loaded tracks which have already been referenced
// this request. Both are unused for providers without tool references.
func anthropicBlocks(blocks llm.BlockList, caps llm.Capabilities, deferred map[string]struct{},
	loaded map[string]bool) ([]antBlock, error) {
	out := make([]antBlock, 0, len(blocks))
	// sibling content of reference-bearing results follows every tool_result block
	var displaced []antBlock
	for _, b := range blocks {
		switch v := b.(type) {
		case llm.TextBlock:
			if v.Text != "" {
				out = append(out, antBlock{Type: antTypeText, Text: v.Text})
			}
		case llm.ThinkingBlock:
			sig := strings.TrimSpace(v.Signature)
			switch {
			case v.Redacted != "":
				out = append(out, antBlock{Type: antTypeRedacted, Data: v.Redacted})
			case sig != "": // a signature replays even when the text is empty
				out = append(out, antBlock{Type: antTypeThinking, Thinking: v.Text, Signature: &sig})
			case strings.TrimSpace(v.Text) == "":
				continue // nothing to send
			case caps.AllowEmptySignature:
				out = append(out, antBlock{Type: antTypeThinking, Thinking: v.Text, Signature: ptrOf("")})
			default:
				// an aborted stream's reasoning survives as visible text
				out = append(out, antBlock{Type: antTypeText, Text: v.Text})
			}
		case llm.ToolCallBlock:
			input := v.Input
			if len(input) == 0 {
				input = json.RawMessage("{}")
			}
			out = append(out, antBlock{Type: antTypeToolUse, ID: v.ID, Name: v.Name, Input: input})
		case llm.ToolResultBlock:
			nested, err := anthropicBlocks(v.Content, caps, deferred, loaded)
			if err != nil {
				return nil, err
			}
			result := antBlock{
				Type: antTypeToolRes, ToolUseID: v.CallID, Content: nested, IsError: v.IsError,
			}
			if len(deferred) > 0 && len(v.AddedToolNames) > 0 {
				// only tools offered defer_loading are referenced, once each request
				refs := make([]antBlock, 0, len(v.AddedToolNames))
				for _, name := range v.AddedToolNames {
					if _, ok := deferred[name]; !ok || loaded[name] {
						continue // not deferred this request, or already materialized
					}
					loaded[name] = true
					refs = append(refs, antBlock{Type: antTypeToolRef, ToolName: name})
				}
				if len(refs) > 0 {
					result.Content = refs
					displaced = append(displaced, nested...)
				}
			}
			out = append(out, result)
		case llm.ImageBlock:
			if !caps.Images {
				return nil, errors.New("llm: model does not accept image input")
			}
			out = append(out, antBlock{Type: antTypeImage, Source: &antSource{
				Type: "base64", MediaType: v.MediaType,
				Data: base64.StdEncoding.EncodeToString(v.Data),
			}})
		}
	}
	if len(displaced) > 0 {
		out = append(out, displaced...)
	}
	return out, nil
}

// anthropicHeaders returns the request headers: model headers with an
// anthropic-beta value merged over them. It never mutates req.Model.Headers.
func anthropicHeaders(req llm.Request) map[string]string {
	caps := req.Model.Caps
	var values []string
	if len(req.Tools) > 0 && !caps.EagerToolInputStreaming {
		values = append(values, betaFineGrainedTools)
	}
	// message tool references are a beta feature until the API stabilizes them
	if caps.ToolReferences {
		values = append(values, betaTools2025)
	}
	// interleaving is built into the adaptive shape, so it is only requested for
	// budget models that actually reason
	if caps.Reasoning && !caps.ForceAdaptiveThinking {
		values = append(values, betaInterleavedThinking)
	}
	base := req.Model.Headers
	if len(values) > 0 {
		base = maps.Clone(base)
		if base == nil {
			base = make(map[string]string, 1)
		}
		// values join in order and last-win over a model-declared beta value
		base["anthropic-beta"] = strings.Join(values, ",")
	}
	return requestHeaders(base, req)
}

// sessionAffinityKeys returns the header names to carry SessionID for caps,
// empty when no affinity applies.
func sessionAffinityKeys(caps llm.Capabilities) []string {
	if !caps.SessionAffinity {
		return nil
	}
	if caps.SessionAffinityFormat == llm.AffinityOpenCode {
		return []string{opencodeSessionHeader} // dialect-independent by definition
	}
	if caps.Dialect == llm.DialectAnthropic {
		return []string{affinityHeader} // format ignored, self-hosted routers read this name
	}
	// the openrouter and nosession formats mean the same on both OpenAI dialects
	switch caps.SessionAffinityFormat {
	case llm.AffinityOpenRouter:
		return []string{routerSessionIDHeader}
	case affinityNoSession:
		return []string{clientRequestIDHeader}
	}
	if caps.Dialect == llm.DialectOpenAIResponses {
		// the Codex backend name plus the gateway routing names
		return []string{sessionIDHeader, routerSessionIDHeader, clientRequestIDHeader}
	}
	return []string{routerSessionIDHeader, clientRequestIDHeader, affinityHeader} // completions: the routing ecosystem
}

// requestHeaders overlays the session-affinity keys and the request's own
// headers onto base, cloning only when something is added so the common path
// allocates nothing. Request headers win over everything: they are the most
// specific layer and the caller owns the override.
func requestHeaders(base map[string]string, req llm.Request) map[string]string {
	keys := sessionAffinityKeys(req.Model.Caps)
	if len(req.Headers) == 0 && (len(keys) == 0 || req.SessionID == "") {
		return base
	}
	out := maps.Clone(base)
	if out == nil {
		out = make(map[string]string, len(req.Headers)+len(keys))
	}
	for _, k := range keys {
		out[k] = req.SessionID
	}
	maps.Copy(out, req.Headers) // request headers win
	return out
}

// anthropicDeferredNames returns the tool names offered load-on-demand this request.
// Deferral needs at least one immediate (non-deferred) tool to reference later, so when
// every offered tool is deferred they are all promoted and none is named here.
func anthropicDeferredNames(tools []llm.ToolSchema, caps llm.Capabilities) map[string]struct{} {
	if !caps.ToolReferences || len(tools) == 0 {
		return nil
	}
	hasImmediate := slices.ContainsFunc(tools, func(t llm.ToolSchema) bool { return !t.Deferred })
	if !hasImmediate {
		return map[string]struct{}{} // all promoted, so nothing is deferred
	}
	deferred := bulk.SliceFilter(func(t llm.ToolSchema) bool { return t.Deferred }, tools)
	return bulk.SliceToSetBy(func(t llm.ToolSchema) string { return t.Name }, deferred)
}

// anthropicTools converts tool schemas. Strict tools are rewritten to the strict
// subset when supported, and deferred tools offer defer_loading for later references.
func anthropicTools(tools []llm.ToolSchema, caps llm.Capabilities, deferred map[string]struct{}) []antTool {
	out := make([]antTool, len(tools))
	for i, t := range tools {
		schema := t.Parameters
		var strict bool
		if caps.SupportsStrictTools && schema != nil {
			// strict is an all-or-nothing opt in: one unserializable tool drops it
			if rewritten, ok := makeStrictAnthropicSchema(schema); ok {
				schema, strict = rewritten, true
			}
		}
		out[i] = antTool{Name: t.Name, Description: t.Description, InputSchema: schema}
		if strict {
			out[i].Strict = ptrOf(true)
		}
		if _, ok := deferred[t.Name]; ok {
			out[i].DeferLoading = ptrOf(true)
		}
		if caps.EagerToolInputStreaming {
			out[i].EagerInputStreaming = ptrOf(true)
		}
	}
	return out
}

// anthropicToolChoice renders the tool choice, nil when the default applies.
func anthropicToolChoice(tc llm.ToolChoice) *antToolChoi {
	switch tc.Mode {
	case llm.ToolChoiceNone:
		return &antToolChoi{Type: llm.ValueNone}
	case llm.ToolChoiceRequired:
		return &antToolChoi{Type: "any"}
	case llm.ToolChoiceSpecific:
		return &antToolChoi{Type: "tool", Name: tc.Name}
	default:
		return nil
	}
}

// applyCacheBreakpoints marks the stable prefix so the cache grows with the
// conversation. Breakpoints are recomputed every request, and the same history
// always produces the same ones.
func applyCacheBreakpoints(body *antRequest, keepLast int, longTTL bool, cacheOnTools bool) {
	remaining := maxCacheBreakpoints
	mark := func() *antCache {
		c := &antCache{Type: antCacheEphemeral}
		if longTTL {
			c.TTL = longCacheTTL
		}
		return c
	}

	if n := len(body.System); n > 0 {
		body.System[n-1].CacheControl = mark()
		remaining--
	}
	// a model that cannot cache tool definitions leaves the budget for prompts
	if cacheOnTools {
		if n := len(body.Tools); n > 0 && remaining > 0 {
			body.Tools[n-1].CacheControl = mark()
			remaining--
		}
	}
	// assembly is pure and state only appends, so the newest message is final
	// and takes a marker like the rest
	for i := len(body.Messages) - 1; i >= 0 && keepLast > 0 && remaining > 0; i-- {
		blocks := body.Messages[i].Content
		var marked bool
		for j := len(blocks) - 1; j >= 0; j-- {
			// thinking-family blocks cannot carry cache_control
			if t := blocks[j].Type; t != antTypeThinking && t != antTypeRedacted {
				blocks[j].CacheControl = mark()
				marked = true
				break
			}
		}
		if !marked {
			continue // thinking-only message: no boundary to mark
		}
		keepLast--
		remaining--
	}
}

// anthropicClassifier returns the error classifier for the Messages API. The
// returned func builds an llm.APIError from status and body, reports context
// overflow on 400s, and hints at the compat flag a rejected setting asks for.
func anthropicClassifier(provider string) func(int, []byte) error {
	return func(status int, body []byte) error {
		var wire antErrBody
		_ = json.Unmarshal(body, &wire)

		msg := strings.TrimSpace(string(body))
		var code string
		if wire.Error != nil {
			if wire.Error.Message != "" {
				msg = wire.Error.Message
			}
			code = wire.Error.Type
		}
		err := &llm.APIError{
			Provider: provider, Status: status, Code: code, Message: msg, Body: body,
		}
		if status == http.StatusBadRequest {
			if matchesOverflow(msg) {
				return err.Overflow()
			}
			// a template server's rejection of the message array is a shape verdict,
			// not a refusal of the content
			if matchesMessageShape(msg) {
				return err.MessageShape()
			}
			// name the compat flag a rejection asks for: these two default to the
			// value newer models reject, and the provider's message never mentions
			// the setting that would fix it
			l := strings.ToLower(msg)
			switch {
			case strings.Contains(l, "temperature"):
				err.Hint = `set compat.supportsTemperature to false for this model`
			case strings.Contains(l, "thinking"), strings.Contains(l, "effort"):
				err.Hint = `set compat.forceAdaptiveThinking to true for this model`
			}
		}
		return err
	}
}

// anthropicStream decodes a Messages API event stream.
type anthropicStream struct {
	ctx      context.Context
	resp     *http.Response
	sse      *SSEReader
	provider string
	*streamPump

	blocks map[int]*antOpenBlock
	usage  llm.Usage
	stop   llm.StopReason
	// stopRaw is the verbatim stop_reason, kept beside its normalized enum
	stopRaw string
	// terminated records that a terminal frame arrived, since a clean body EOF
	// is indistinguishable from message_stop at the read layer
	terminated bool
}

// antOpenBlock is a content block being streamed.
type antOpenBlock struct {
	kind      string
	text      strings.Builder
	signature string
	data      string
	id        string
	name      string
}

func newAnthropicStream(ctx context.Context, resp *http.Response, provider string,
	log func(llm.HTTPLogEvent)) *anthropicStream {
	s := &anthropicStream{
		ctx: ctx, resp: resp, provider: provider,
		sse:    NewSSEReader(resp.Body, 0),
		blocks: make(map[int]*antOpenBlock),
	}
	s.streamPump = newStreamPump(ctx, resp.Body, s.readFrame, log)
	return s
}

// readFrame decodes one SSE frame into zero or more events.
func (s *anthropicStream) readFrame() []llm.Event {
	frame, err := s.sse.Next(s.ctx)
	if err != nil {
		return s.finish(err)
	}

	var ev antEvent
	if err = json.Unmarshal(frame.Data, &ev); err != nil {
		return s.finish(err)
	}

	switch ev.Type {
	case "message_start":
		return s.onMessageStart(ev)
	case "content_block_start":
		return s.onBlockStart(ev)
	case "content_block_delta":
		return s.onBlockDelta(ev)
	case "content_block_stop":
		return s.onBlockStop(ev)
	case "message_delta":
		return s.onMessageDelta(ev)
	case "message_stop":
		s.terminated = true
		return s.finish(io.EOF)
	case "error":
		msg, typ := "stream error", ""
		if ev.Error != nil {
			msg, typ = ev.Error.Message, ev.Error.Type
		}
		return s.finish(frameAPIError(s.provider, typ, msg))
	default:
		return nil // ping and anything added later
	}
}

func (s *anthropicStream) onMessageStart(ev antEvent) []llm.Event {
	out := []llm.Event{{Type: llm.EventMessageStart}}
	if ev.Message != nil {
		out[0].Meta = &llm.StreamMeta{Model: ev.Message.Model, RequestID: ev.Message.ID}
		if ev.Message.Usage != nil {
			mergeUsage(&s.usage, ev.Message.Usage.toUsage())
			out = append(out, llm.Event{Type: llm.EventUsage, Usage: s.usage})
		}
	}
	return out
}

func (s *anthropicStream) onBlockStart(ev antEvent) []llm.Event {
	if ev.ContentBlock == nil {
		return nil
	}
	b := &antOpenBlock{kind: ev.ContentBlock.Type, id: ev.ContentBlock.ID, name: ev.ContentBlock.Name}
	if ev.ContentBlock.Type == antTypeRedacted {
		b.data = ev.ContentBlock.Data
	}
	var start llm.Event
	switch b.kind {
	case antTypeThinking, antTypeRedacted:
		start = llm.Event{Type: llm.EventThinkingStart, Index: ev.Index}
	case antTypeText:
		start = llm.Event{Type: llm.EventTextStart, Index: ev.Index}
	case antTypeToolUse:
		start = llm.Event{Type: llm.EventToolCallStart, Index: ev.Index, ToolCallID: b.id, ToolName: b.name}
	default:
		return nil
	}
	s.blocks[ev.Index] = b

	// interleaved thinking seeds a partial signature at start, and deltas append to it
	if ev.ContentBlock.Signature != nil {
		b.signature = *ev.ContentBlock.Signature
	}
	if ev.ContentBlock.Thinking != "" {
		// re-emit seeded text as a delta so live views match the assembled block
		b.text.WriteString(ev.ContentBlock.Thinking)
		return []llm.Event{start, {Type: llm.EventThinkingDelta, Index: ev.Index, Text: ev.ContentBlock.Thinking}}
	}
	return []llm.Event{start}
}

func (s *anthropicStream) onBlockDelta(ev antEvent) []llm.Event {
	b := s.blocks[ev.Index]
	if b == nil || ev.Delta == nil {
		return nil
	}
	switch ev.Delta.Type {
	case "text_delta":
		b.text.WriteString(ev.Delta.Text)
		return []llm.Event{{Type: llm.EventTextDelta, Index: ev.Index, Text: ev.Delta.Text}}
	case "thinking_delta":
		b.text.WriteString(ev.Delta.Thinking)
		return []llm.Event{{Type: llm.EventThinkingDelta, Index: ev.Index, Text: ev.Delta.Thinking}}
	case "signature_delta":
		b.signature += ev.Delta.Signature // accumulated, emitted with the end event
		return nil
	case "input_json_delta":
		b.text.WriteString(ev.Delta.PartialJSON)
		return []llm.Event{{Type: llm.EventToolCallDelta, Index: ev.Index,
			ToolCallID: b.id, Text: ev.Delta.PartialJSON}}
	default:
		return nil
	}
}

func (s *anthropicStream) onBlockStop(ev antEvent) []llm.Event {
	b := s.blocks[ev.Index]
	if b == nil {
		return nil
	}
	delete(s.blocks, ev.Index)

	switch b.kind {
	case antTypeThinking, antTypeRedacted:
		return []llm.Event{{Type: llm.EventThinkingEnd, Index: ev.Index, Block: llm.ThinkingBlock{
			Text: b.text.String(), Signature: b.signature, Redacted: b.data,
		}}}
	case antTypeText:
		return []llm.Event{{Type: llm.EventTextEnd, Index: ev.Index,
			Block: llm.TextBlock{Text: b.text.String()}}}
	case antTypeToolUse:
		input, err := finishToolInput(b.text.String())
		return []llm.Event{{Type: llm.EventToolCallEnd, Index: ev.Index,
			ToolCallID: b.id, ToolName: b.name,
			Block: llm.ToolCallBlock{ID: b.id, Name: b.name, Input: input}, Err: err}}
	default:
		return nil
	}
}

func (s *anthropicStream) onMessageDelta(ev antEvent) []llm.Event {
	if ev.Delta != nil && ev.Delta.StopReason != "" {
		s.stop = antStopReason(ev.Delta.StopReason)
		s.stopRaw = ev.Delta.StopReason
	}
	if ev.Usage == nil {
		return nil
	}
	// every report covers the whole response. Thinking and cache numbers may
	// arrive only here, so what message_start reported must survive.
	mergeUsage(&s.usage, ev.Usage.toUsage())
	return []llm.Event{{Type: llm.EventUsage, Usage: s.usage}}
}

// finish emits the one terminal llm.EventDone carrying stop reason and usage. Open
// blocks are dropped without end events.
func (s *anthropicStream) finish(cause error) []llm.Event {
	return s.terminal(cause, s.terminated, s.inferStop, s.stopRaw, s.usage)
}

// mergeUsage folds another whole-response report into u, field by field, so a
// number only one report carries survives. Reports must be whole-response
// totals: an increment would be counted twice. Anthropic splits cumulative
// numbers across message_start and message_delta, which is why reports merge
// rather than add.
func mergeUsage(u *llm.Usage, o llm.Usage) {
	u.Input = max(u.Input, o.Input)
	u.Output = max(u.Output, o.Output)
	u.CacheRead = max(u.CacheRead, o.CacheRead)
	u.CacheWrite = max(u.CacheWrite, o.CacheWrite)
	u.Reasoning = max(u.Reasoning, o.Reasoning)
}

// inferStop returns the terminal stop reason, promoting unknown to end turn.
func (s *anthropicStream) inferStop() llm.StopReason {
	if s.stop == llm.StopUnknown {
		return llm.StopEndTurn
	}
	return s.stop
}
