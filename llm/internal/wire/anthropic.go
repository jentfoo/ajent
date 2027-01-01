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
	// betaInlineTools enables tool_addition blocks on system messages.
	betaInlineTools = "inline-tools-2026-09-15"
	// betaServerFallback enables the fallbacks request field.
	betaServerFallback = "server-side-fallback-2026-07-01"
	// betaMidConvoOutputConfig enables effort markers on system messages, and
	// betaThinkingBinding adds the prefix mismatch behavior they rely on.
	betaMidConvoOutputConfig = "mid-conversation-output-config-2026-07-01"
	betaThinkingBinding      = "thinking-binding-controls-2026-08-01"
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
	body, opts, err := buildAnthropicRequest(req)
	if err != nil {
		return nil, err
	}
	resp, err := p.send(ctx, req, body, opts)
	if err != nil {
		return nil, err
	}
	return newAnthropicStream(ctx, resp, opts, p.name, p.client.log), nil
}

// send posts one Messages API request.
func (p *anthropicProvider) send(ctx context.Context, req llm.Request, body antRequest, opts antMsgOptions) (*http.Response, error) {
	betas := anthropicBetas(req, opts)
	payload, err := marshalAnthropic(body, req)
	if err != nil {
		return nil, err
	}
	return p.client.do(ctx, httpReq{
		method: http.MethodPost, path: "/v1/messages", body: payload,
		headers: anthropicHeaders(req, betas), classify: anthropicClassifier(p.name),
		retry: boundRetry(req.Retry),
	})
}

// marshalAnthropic renders a request body with the extra keys folded over it.
func marshalAnthropic(body antRequest, req llm.Request) ([]byte, error) {
	return marshalMerged(body, anthropicExtra(req))
}

// CountTokens returns the exact input token count from the provider. It costs a
// network round trip per call, so callers use it on demand rather than per keystroke.
func (p *anthropicProvider) CountTokens(ctx context.Context, req llm.Request) (int, error) {
	body, opts, err := buildAnthropicRequest(req)
	if err != nil {
		return 0, err
	}
	// the count is over the whole conversation. count_tokens rejects the streaming,
	// sampling, effort and fallback fields: top level keys drop, and every effort
	// marker loses its output_config
	for i := range body.Messages {
		body.Messages[i].OutputConfig = nil
	}
	body.OutputConfig, body.Fallbacks = nil, nil
	payload, err := marshalAnthropic(body, req)
	if err != nil {
		return 0, err
	}
	var trimmed map[string]json.RawMessage
	if err = json.Unmarshal(payload, &trimmed); err != nil {
		return 0, err
	}
	for _, k := range []string{"stream", llm.FieldMaxTokens, "temperature"} {
		delete(trimmed, k)
	}
	for k := range anthropicExtra(req) {
		delete(trimmed, k)
	}
	counted, err := json.Marshal(trimmed)
	if err != nil {
		return 0, err
	}

	resp, err := p.client.do(ctx, httpReq{
		method: http.MethodPost, path: "/v1/messages/count_tokens", body: counted,
		headers: anthropicHeaders(req, anthropicBetas(req, opts)), classify: anthropicClassifier(p.name),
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

// antMsgOptions is what anthropicMessages reads beyond the messages.
type antMsgOptions struct {
	caps     llm.Capabilities
	deferred map[string]struct{}
	// effort is the active effort when markers ride the conversation, else empty
	effort string
	loaded map[string]bool // tool names a tool_addition already offered this request
	native bool            // tool additions ride in place rather than as result references
}

// buildAnthropicRequest assembles the whole Messages API request for req. It is
// pure: the extra body keys are layered over it by the caller.
func buildAnthropicRequest(req llm.Request) (antRequest, antMsgOptions, error) {
	req = llm.Prepare(req)
	caps := req.Model.Caps
	level := llm.EffectiveLevel(req.Model, req.Reasoning.Level)
	// unset writes no thinking field at all, off still names its disabled marker
	writeThinking := caps.Dialect == llm.DialectAnthropic && caps.Reasoning && level != llm.LevelUnset
	on := writeThinking && level != llm.LevelOff
	opts := anthropicOptions(req, level)
	msgs, err := anthropicMessages(req.Messages, opts)
	if err != nil {
		return antRequest{}, antMsgOptions{}, err
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = req.Model.MaxOutput
	}
	// the thinking budget eats into max_tokens, so it is inflated to keep a full
	// answer window. Adaptive models replace the budget with an effort instead.
	var budget int
	if on && !caps.ForceAdaptiveThinking && opts.effort == "" {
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
		body.Tools = anthropicTools(req.Tools, caps, opts.deferred)
		body.ToolChoice = anthropicToolChoice(req.ToolChoice)
	}
	for _, name := range caps.FallbackModels {
		body.Fallbacks = append(body.Fallbacks, antFallback{Model: name})
	}

	switch {
	case opts.effort != "":
		// markers set the level per reply, so the top level effort stays fixed and
		// cached at low, which an organization effort cap cannot reject
		body.Thinking = &antThinking{Type: antThinkAdaptive, Display: "summarized",
			BlockBinding: &antBlockBinding{PrefixMismatch: dropBlock}}
		body.OutputConfig = &antOutputConfig{Effort: "low"}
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
	return body, opts, nil
}

// anthropicExtra returns the request's extra body keys over the model's.
func anthropicExtra(req llm.Request) map[string]json.RawMessage {
	return MergeExtra(req.Model.Caps.ExtraBody, req.ExtraBody)
}

// thinkingBudget returns the reasoning token budget for a resolved level, or zero
// when the ceiling leaves no room above the answer floor.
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

// anthropicOptions resolves what message conversion reads beyond the messages.
func anthropicOptions(req llm.Request, level llm.Level) antMsgOptions {
	caps := req.Model.Caps
	o := antMsgOptions{caps: caps, deferred: anthropicDeferredNames(req.Tools, caps),
		native: nativeToolChanges(caps)}
	// effort markers need thinking on: the API rejects an effort change while off
	if caps.Dialect == llm.DialectAnthropic && caps.Reasoning && level != llm.LevelUnset &&
		level != llm.LevelOff && caps.SupportsMidConvoEffort {
		o.effort = anthropicEffort(caps, level)
	}
	if len(o.deferred) > 0 {
		o.loaded = make(map[string]bool) // each deferred name is offered once per request
	}
	return o
}

// anthropicMessages converts the content model onto the wire: user and assistant
// roles, with kept system messages, tool additions and effort markers anchored
// per the API's placement rule. A system role that still reaches it fails the
// request.
func anthropicMessages(msgs []llm.Message, o antMsgOptions) ([]antMessage, error) {
	out := make([]antMessage, 0, len(msgs))
	// references ride inside results unless additions ride in place
	refs := o.deferred
	if o.native {
		refs = nil
	}
	var additions []antBlock // tool_addition blocks from the user run so far
	var pending []antMessage // system messages waiting for an anchor
	// a system message anchors only after a user turn, one per anchor
	anchored := func() bool {
		return len(out) > 0 && out[len(out)-1].Role == roleUser
	}
	stage := func() {
		if len(additions) > 0 {
			pending = append(pending, antMessage{Role: roleSystem, Content: additions})
			additions = nil
		}
	}
	flush := func() {
		stage()
		if len(pending) == 0 {
			return
		}
		if !anchored() {
			return // keep waiting for a user turn
		}
		merged := antMessage{Role: roleSystem, Content: []antBlock{}}
		for _, p := range pending {
			merged.Content = append(merged.Content, p.Content...)
			if p.OutputConfig != nil {
				merged.OutputConfig = p.OutputConfig // one marker per anchor, the latest level
			}
		}
		out = append(out, merged)
		pending = nil
	}

	for i, m := range msgs {
		if m.Role == llm.RoleSystem {
			if !o.caps.SupportsMidConvoSystemMessages {
				return nil, fmt.Errorf("llm: system message at index %d has no slot on the anthropic dialect; "+
					"put the prompt in Request.System or at the head of Messages", i)
			}
			// a leading system message stays in place, a later one waits for the
			// user run it sits in to end
			blocks, err := anthropicBlocks(m.Content, o.caps, nil, nil)
			if err != nil {
				return nil, err
			}
			if len(blocks) == 0 {
				continue
			}
			if len(out) == 0 && len(pending) == 0 {
				out = append(out, antMessage{Role: roleSystem, Content: blocks})
				continue
			}
			stage()
			pending = append(pending, antMessage{Role: roleSystem, Content: blocks})
			continue
		}
		blocks, err := anthropicBlocks(m.Content, o.caps, refs, o.loaded)
		if err != nil {
			return nil, err
		}
		if o.native {
			additions = append(additions, toolAdditions(m, o)...)
		}
		if len(blocks) == 0 {
			continue
		}
		if m.Role == llm.RoleAssistant {
			if o.effort != "" && m.Effort != "" {
				// the marker the reply ran under, where its request put it
				pending = append(pending, antEffortMarker(m.Effort))
			}
			flush()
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
	if o.effort != "" {
		pending = append(pending, antEffortMarker(o.effort)) // the level the reply to come runs at
	}
	flush()
	// an unanchored tail marker rides alone: effort-only needs no anchor
	if len(pending) > 0 && o.effort != "" {
		out = append(out, antEffortMarker(o.effort))
	}
	return out, nil
}

// antEffortMarker is the effort-only system message: no content, the level for
// every reply after it.
func antEffortMarker(effort string) antMessage {
	return antMessage{Role: roleSystem, Content: []antBlock{}, OutputConfig: &antOutputConfig{Effort: effort}}
}

// toolAdditions returns the tool_addition blocks for the deferred tools the
// results in m load, each name at most once per request.
func toolAdditions(m llm.Message, o antMsgOptions) []antBlock {
	var out []antBlock
	for _, b := range m.Content {
		tr, ok := b.(llm.ToolResultBlock)
		if !ok {
			continue
		}
		for _, name := range tr.AddedToolNames {
			if _, deferred := o.deferred[name]; !deferred || o.loaded[name] {
				continue // not deferred this request, or already offered
			}
			o.loaded[name] = true
			out = append(out, antBlock{Type: antTypeToolAdd, Tool: &antToolChange{Type: antTypeToolRef, Name: name}})
		}
	}
	return out
}

// nativeToolChanges reports whether tool additions ride on system messages. It
// needs a model that keeps later system messages in place.
func nativeToolChanges(caps llm.Capabilities) bool {
	return caps.SupportsMidConvoToolChanges && caps.SupportsMidConvoSystemMessages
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
				out = append(out, antBlock{Type: antTypeThinking, Thinking: v.Text, Signature: PtrOf("")})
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
func anthropicHeaders(req llm.Request, betas []string) map[string]string {
	base := req.Model.Headers
	if len(betas) > 0 {
		base = maps.Clone(base)
		if base == nil {
			base = make(map[string]string, 1)
		}
		// values join in order and last-win over a model-declared beta value
		base["anthropic-beta"] = strings.Join(betas, ",")
	}
	return requestHeaders(base, req)
}

// anthropicBetas lists the beta features a request needs, in a stable order so
// a request's header never drifts between retries.
func anthropicBetas(req llm.Request, o antMsgOptions) []string {
	caps := req.Model.Caps
	var values []string
	if len(req.Tools) > 0 && !caps.EagerToolInputStreaming {
		values = append(values, betaFineGrainedTools)
	}
	// additions in place carry their own header
	if caps.ToolReferences && !o.native {
		values = append(values, betaTools2025)
	}
	// interleaving is built into the adaptive shape, so only budget models ask,
	// and effort markers ride adaptive thinking
	if o.effort == "" && caps.Reasoning && !caps.ForceAdaptiveThinking {
		values = append(values, betaInterleavedThinking)
	}
	if len(caps.FallbackModels) > 0 {
		values = append(values, betaServerFallback)
	}
	if o.effort != "" {
		values = append(values, betaMidConvoOutputConfig, betaThinkingBinding)
	}
	if o.native && len(req.Tools) > 0 {
		values = append(values, betaInlineTools)
	}
	return values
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
// headers onto base, cloning only when something is added. Request headers win.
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
// Deferral needs at least one immediate (non-deferred) tool to reference later, so
// when every offered tool is deferred they are all promoted and none is named here.
func anthropicDeferredNames(tools []llm.ToolSchema, caps llm.Capabilities) map[string]struct{} {
	if (!caps.ToolReferences && !nativeToolChanges(caps)) || len(tools) == 0 {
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
			out[i].Strict = PtrOf(true)
		}
		if _, ok := deferred[t.Name]; ok {
			out[i].DeferLoading = PtrOf(true)
		}
		if caps.EagerToolInputStreaming {
			out[i].EagerInputStreaming = PtrOf(true)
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
		for i := len(body.Tools) - 1; i >= 0; i-- {
			// a deferred definition cannot carry a marker
			if deferred := body.Tools[i].DeferLoading; deferred != nil && *deferred {
				continue
			}
			body.Tools[i].CacheControl = mark()
			remaining--
			break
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
	effort     string // the effort the request ran at, reported on the reply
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

func newAnthropicStream(ctx context.Context, resp *http.Response, opts antMsgOptions,
	provider string, log func(llm.HTTPLogEvent)) *anthropicStream {
	s := &anthropicStream{
		ctx: ctx, resp: resp, provider: provider,
		sse:    NewSSEReader(resp.Body, 0),
		blocks: make(map[int]*antOpenBlock),
		effort: opts.effort,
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
		out[0].Meta = &llm.StreamMeta{Model: ev.Message.Model, RequestID: ev.Message.ID, Effort: s.effort}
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

// mergeUsage folds another whole-response report into u field by field, so a
// number only one report carries survives. Reports must be whole-response
// totals: an increment would be counted twice.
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
