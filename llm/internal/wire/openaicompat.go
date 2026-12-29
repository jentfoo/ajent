package wire

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/llm"
)

// compatProfile is what one provider changes about the shared chat-completions
// dialect. A provider needing a fourth hook belongs in the shared layer instead.
type compatProfile struct {
	name     string
	path     string                                                 // defaults to /chat/completions
	decorate func(body *compatRequest, req llm.Request)             // provider only request fields
	extra    func(raw json.RawMessage, st *compatState) []llm.Event // provider only delta fields
	classify func(status int, body []byte) error
}

// compatProvider serves the chat-completions dialect for one endpoint.
type compatProvider struct {
	client  *httpClient
	profile compatProfile

	// usageRejected latches a server that refused the usage key, so later
	// requests stop sending it instead of repeating the refused round trip
	usageRejected atomic.Bool
	// mandatoryReasoning latches, per model id, an endpoint that refused a
	// disabled-thinking request, so later requests to that model start at its
	// lowest depth. Keyed by model: one router serves models on both sides of
	// the mandate, and no catalogue reports which side a model is on.
	mandatoryReasoning sync.Map // model id -> struct{}
}

// deferredToolsKimi is the deferredToolsMode value activating Kimi's
// dynamic-tool protocol: tools a result loads leave the top level list and are
// re-offered by a system tool message at each load point.
const deferredToolsKimi = "kimi"

// inPlaceToolAdditions reports whether tools a result loads are re-offered on a
// system message at the load point, keeping the top level list the immediate
// set. Kimi's protocol by name, the only spelling: the knob duplicates it.
func inPlaceToolAdditions(caps llm.Capabilities) bool {
	return caps.DeferredTools == deferredToolsKimi
}

// Name returns the provider name.
func (p *compatProvider) Name() string { return p.profile.name }

// usesCompatBody reports whether caps build through the shared chat-completions
// body: the dialect itself, or a responses model riding the max_completion_tokens
// fallback. The split pass and the estimator gate on it together, so tool-result
// images reach the wire exactly when they are counted.
func usesCompatBody(caps llm.Capabilities) bool {
	return llm.UsesCompatBody(caps)
}

// Stream sends a request and returns its normalized event stream. Each runtime
// downgrade latches on its own refusal and retries once, so a first contact that
// refuses both costs two extra calls and nothing after that.
func (p *compatProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if p.usageRejected.Load() {
		req.Model.Caps.StreamUsage = false // the latched downgrade
	}
	if _, latched := p.mandatoryReasoning.Load(req.Model.ID); latched {
		req = requireReasoning(req) // the latched upgrade
	}
	// a disable marker is on the wire only when the model can honor off: a
	// declared or latched mandate already resolved off to the lowest depth
	offSent := req.Model.Caps.Reasoning && !reasoningOn(req.Model, req.Reasoning.Level)
	body, err := buildCompatBody(req, p.profile)
	if err != nil {
		return nil, err
	}
	path := p.profile.path
	if path == "" {
		path = "/chat/completions"
	}
	resp, err := p.open(ctx, req, path, body)
	// the local caps now report whether this attempt carried the key
	if err != nil && req.Model.Caps.StreamUsage && refusedStreamUsage(err) {
		// the endpoint rejected stream_options: latch the downgrade and retry
		// once without it, so an old engine costs one refused call
		p.usageRejected.Store(true)
		req.Model.Caps.StreamUsage = false
		if retryBody, berr := buildCompatBody(req, p.profile); berr == nil {
			resp, err = p.open(ctx, req, path, retryBody)
		}
	}
	if err != nil && offSent && refusedReasoningOff(err) {
		// the endpoint mandates reasoning: latch it and retry once at the lowest
		// depth, so one refused call teaches every later request to that model
		p.mandatoryReasoning.Store(req.Model.ID, struct{}{})
		req = requireReasoning(req)
		if retryBody, berr := buildCompatBody(req, p.profile); berr == nil {
			resp, err = p.open(ctx, req, path, retryBody)
		}
	}
	if err != nil {
		return nil, err
	}
	return newCompatStream(ctx, resp, req.Model.Caps, p.profile, p.client.log), nil
}

// requireReasoning returns req with its caps copy declaring reasoning mandatory,
// the same off:null a models.json entry carries, so EffectiveLevel resolves off to
// the lowest depth. The map is cloned first: the registry shares the original.
func requireReasoning(req llm.Request) llm.Request {
	caps := req.Model.Caps
	caps.LevelMap = maps.Clone(caps.LevelMap)
	if caps.LevelMap == nil {
		caps.LevelMap = make(map[llm.Level]*string)
	}
	caps.LevelMap[llm.LevelOff] = nil
	req.Model.Caps = caps
	return req
}

// open posts one chat request and returns the response whose headers arrived.
func (p *compatProvider) open(ctx context.Context, req llm.Request, path string, body []byte) (*http.Response, error) {
	return p.client.do(ctx, httpReq{
		method: http.MethodPost, path: path, body: body,
		headers: requestHeaders(req.Model.Headers, req), classify: p.profile.classify,
		retry: boundRetry(req.Retry),
	})
}

// refusedStreamUsage reports whether err is the endpoint rejecting the usage
// key. The body must name the key so an unrelated 400 keeps surfacing.
func refusedStreamUsage(err error) bool {
	var ae *llm.APIError
	if !errors.As(err, &ae) ||
		(ae.Status != http.StatusBadRequest && ae.Status != http.StatusUnprocessableEntity) {
		return false
	}
	return namesStreamUsage(ae.Message) || namesStreamUsage(string(ae.Body))
}

// namesStreamUsage reports whether s mentions the usage key in a spelling
// servers use for it.
func namesStreamUsage(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "stream_options") || strings.Contains(lower, "include_usage")
}

// mandatoryReasoningPhrases are the words a router's refusal of disabled
// reasoning carries, matched once the body also names reasoning or thinking.
// OpenRouter: "Reasoning is mandatory for this endpoint and cannot be disabled."
var mandatoryReasoningPhrases = []string{"mandatory", "cannot be disabled"}

// refusedReasoningOff reports whether err is the endpoint refusing a disabled
// reasoning request. The body must name the mandate so an unrelated 400 keeps
// surfacing.
func refusedReasoningOff(err error) bool {
	var ae *llm.APIError
	if !errors.As(err, &ae) ||
		(ae.Status != http.StatusBadRequest && ae.Status != http.StatusUnprocessableEntity) {
		return false
	}
	return namesMandatoryReasoning(ae.Message) || namesMandatoryReasoning(string(ae.Body))
}

// namesMandatoryReasoning reports whether s names reasoning and a mandate on it.
func namesMandatoryReasoning(s string) bool {
	lower := strings.ToLower(s)
	if !strings.Contains(lower, "reasoning") && !strings.Contains(lower, "thinking") {
		return false
	}
	return slices.ContainsFunc(mandatoryReasoningPhrases, func(phrase string) bool {
		return strings.Contains(lower, phrase)
	})
}

// buildCompatBody marshals a request into a chat-completions body. It is pure,
// so request shape can be asserted without a server.
func buildCompatBody(req llm.Request, profile compatProfile) ([]byte, error) {
	req = llm.Prepare(req)
	caps := req.Model.Caps
	msgs, err := compatMessages(req, caps)
	if err != nil {
		return nil, err
	}

	body := compatRequest{
		Model:    req.Model.ID,
		Messages: msgs,
		Stream:   true,
	}
	if caps.StreamUsage {
		body.StreamOptions = &compatStreamOpts{IncludeUsage: true}
	}
	if req.MaxTokens > 0 {
		if caps.MaxTokensField == llm.FieldMaxCompletion {
			body.MaxCompletion = &req.MaxTokens
		} else {
			body.MaxTokens = &req.MaxTokens
		}
	}
	if req.Temperature != nil && caps.Temperature {
		body.Temperature = req.Temperature
	}
	loaded := inPlaceTools(req, caps)
	if len(loaded) > 0 {
		body.Tools = &loaded
		if caps.ToolChoice {
			body.ToolChoice = compatToolChoice(req.ToolChoice)
		}
		if caps.ParallelTools {
			body.ParallelToolCalls = ptrOf(true)
		}
		if caps.ZaiToolStream {
			body.ToolStream = ptrOf(true)
		}
	} else if hasToolHistory(req.Messages) && (len(req.Tools) > 0 || caps.RequiresToolsWithToolHistory) {
		// endpoints needing the key once tool calls exist reject its absence, and
		// requiresToolsWithToolHistory extends that to a request offering no tools
		body.Tools = &[]compatTool{}
	}
	applyThinking(&body, req)
	if caps.Store {
		// store:false opts out of server-side storage, gated because not every
		// completions endpoint accepts the key unlike the responses dialect
		body.Store = ptrOf(false)
	}
	applyVercelGateway(&body, caps.VercelGatewayRouting)
	if profile.decorate != nil {
		profile.decorate(&body, req)
	}
	if req.Cache.Enabled && req.SessionID != "" && caps.PromptCacheKeyWanted() {
		body.PromptCacheKey = clampPromptCacheKey(req.SessionID)
	}
	// configured and per-request extra keys win over everything, including our
	// own dynamic ones; request-level wins over the model's
	return marshalMerged(body, mergeExtra(mergeExtra(body.extra, caps.ExtraBody), req.ExtraBody))
}

// mergeExtra overlays src keys onto a clone of base as verbatim request body
// additions. Neither input map is modified.
func mergeExtra(base, src map[string]json.RawMessage) map[string]json.RawMessage {
	out := maps.Clone(base)
	if out == nil {
		out = make(map[string]json.RawMessage, len(src))
	}
	maps.Copy(out, src)
	return out
}

// applyVercelGateway emits provider_options.gateway from configured {only,order} routing.
func applyVercelGateway(body *compatRequest, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var g compatGateway
	if err := json.Unmarshal(raw, &g); err != nil || (len(g.Only) == 0 && len(g.Order) == 0) {
		return // nothing usable
	}
	body.ProviderOptions = map[string]any{"gateway": g}
}

// inPlaceTools returns the top level tool list, dropping tools a result loaded
// when additions ride in place. Other models return it unchanged.
func inPlaceTools(req llm.Request, caps llm.Capabilities) []compatTool {
	if !inPlaceToolAdditions(caps) {
		return compatTools(req.Tools, caps.SupportsStrict)
	}
	deferred := bulk.SliceToSet(inPlaceLoadedNames(req.Messages))
	tools := bulk.SliceFilter(func(t llm.ToolSchema) bool {
		_, ok := deferred[t.Name]
		return !ok
	}, req.Tools)
	return compatTools(tools, caps.SupportsStrict)
}

// inPlaceLoadedNames returns every tool a result loaded in transcript order,
// deduplicated. Names absent from the offered set are not filtered here, since
// the load point builder skips them.
func inPlaceLoadedNames(msgs []llm.Message) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, m := range msgs {
		for _, b := range m.Content {
			tr, ok := b.(llm.ToolResultBlock)
			if !ok {
				continue
			}
			for _, name := range tr.AddedToolNames {
				if _, dup := seen[name]; !dup {
					seen[name] = struct{}{}
					out = append(out, name)
				}
			}
		}
	}
	return out
}

// hasToolHistory reports whether the transcript carries any tool call or result.
func hasToolHistory(msgs []llm.Message) bool {
	for _, m := range msgs {
		for _, b := range m.Content {
			switch b.(type) {
			case llm.ToolCallBlock, llm.ToolResultBlock:
				return true
			}
		}
	}
	return false
}

// compatMessages flattens the content model onto chat-completions messages.
func compatMessages(req llm.Request, caps llm.Capabilities) ([]compatMessage, error) {
	msgs := req.Messages // already normalized by llm.Prepare
	out := make([]compatMessage, 0, len(msgs)+1)
	// whether reasoning is on for this turn, which gates the empty replay field
	on := reasoningOn(req.Model, req.Reasoning.Level)
	var byName map[string]llm.ToolSchema // load-point lookup
	if inPlaceToolAdditions(caps) {
		byName = bulk.SliceToIndexBy(func(t llm.ToolSchema) string { return t.Name }, req.Tools)
	}

	if len(req.System) > 0 {
		role := roleSystem
		if caps.DeveloperRole {
			role = roleDeveloper
		}
		out = append(out, compatMessage{Role: role, Content: llm.BlocksText(req.System)})
	}
	for _, m := range msgs {
		converted, err := compatMessageFor(m, caps, on)
		if err != nil {
			return nil, err
		}
		out = append(out, converted...)
		if byName != nil {
			if load, ok := inPlaceLoadPoint(m, byName, caps); ok {
				out = append(out, load)
			}
		}
	}
	return out, nil
}

// inPlaceLoadPoint renders the system message re-offering the tools a result batch
// loaded, reported ok when at least one offered tool was loaded. The message
// carries tools and no content, the shape Kimi accepts.
func inPlaceLoadPoint(m llm.Message, byName map[string]llm.ToolSchema, caps llm.Capabilities) (compatMessage, bool) {
	var tools []llm.ToolSchema
	seen := make(map[string]struct{})
	for _, b := range m.Content {
		tr, ok := b.(llm.ToolResultBlock)
		if !ok {
			continue
		}
		for _, name := range tr.AddedToolNames {
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			if t, ok := byName[name]; ok {
				tools = append(tools, t)
			}
		}
	}
	if len(tools) == 0 {
		return compatMessage{}, false
	}
	return compatMessage{Role: roleSystem, Tools: compatTools(tools, caps.SupportsStrict)}, true
}

// compatMessageFor converts one message, which may expand into several when it
// carries tool results. on reports whether this turn reasons at all.
func compatMessageFor(m llm.Message, caps llm.Capabilities, on bool) ([]compatMessage, error) {
	// tool results become their own tool role messages
	var results []compatMessage
	for _, b := range m.Content {
		if tr, ok := b.(llm.ToolResultBlock); ok {
			rm := compatMessage{
				Role: roleTool, ToolCallID: tr.CallID, Content: llm.BlocksText(tr.Content),
			}
			if caps.RequiresToolResultName && tr.ToolName != "" {
				rm.Name = tr.ToolName
			}
			results = append(results, rm)
		}
	}
	if len(results) > 0 && len(results) == len(m.Content) {
		return results, nil
	}

	msg := compatMessage{Role: string(m.Role)}
	if m.Role == llm.RoleSystem && caps.DeveloperRole {
		msg.Role = roleDeveloper
	}
	parts, text, err := compatContent(m.Content, caps)
	if err != nil {
		return nil, err
	}
	if len(parts) > 0 {
		msg.Content = parts
	} else if text != "" {
		msg.Content = text
	}
	var thinkingTexts []string
	for _, b := range m.Content {
		switch v := b.(type) {
		case llm.ToolCallBlock:
			msg.ToolCalls = append(msg.ToolCalls, compatToolCall{
				ID: v.ID, Type: typeFunction,
				Function: compatToolFunction{Name: v.Name, Arguments: string(v.Input)},
			})
		case llm.ThinkingBlock:
			if strings.TrimSpace(v.Text) != "" {
				thinkingTexts = append(thinkingTexts, v.Text)
			}
			if len(v.ReasoningDetails) > 0 {
				msg.ReasoningDetails = v.ReasoningDetails
			}
		}
	}

	// reasoning replay rides the configured field or a surviving block's own source.
	// An empty field is forced only when this turn reasons, which keeps deepseek-style
	// models in thinking mode across turns.
	if len(thinkingTexts) > 0 {
		if msg.reasoningField = resolveReasonField(m, caps); msg.reasoningField != "" {
			msg.reasoningText = strings.Join(thinkingTexts, "\n")
		}
	} else if on && m.Role == llm.RoleAssistant {
		// force an empty reasoning field so a model stays in thinking mode across
		// turns. This defaults on for deepseek via detection and is user-overridable.
		// think-tags models never get it: they parse tags from content, not fields.
		if caps.ReplayReasoning {
			msg.reasoningField = resolveReasonField(m, caps)
			if msg.reasoningField == "" {
				msg.reasoningField = "reasoning_content"
			}
		}
	}
	// some proxies in front of anthropic reject omitted content on a tool-call-only replay
	if msg.Content == nil && len(msg.ToolCalls) > 0 && caps.RequiresNonNullAssistantContent {
		msg.Content = ""
	}
	// skip messages with neither content nor tool calls, which providers reject,
	// unless a bridging assistant placeholder must be emitted as explicit empty text.
	if msg.Content == nil && len(msg.ToolCalls) == 0 {
		if caps.RequiresAssistantAfterToolResult && m.Role == llm.RoleAssistant {
			msg.Content = ""
		} else {
			return results, nil
		}
	}
	return append(results, msg), nil
}

// compatContent renders blocks as a plain string, or as parts when an image is
// present. An error reports images on a model without image input.
func compatContent(blocks llm.BlockList, caps llm.Capabilities) ([]compatPart, string, error) {
	if !llm.HasImage(blocks) {
		return nil, llm.BlocksText(blocks), nil
	}
	if !caps.Images {
		return nil, "", errors.New("llm: model does not accept image input")
	}

	parts := make([]compatPart, 0, len(blocks))
	for _, b := range blocks {
		switch v := b.(type) {
		case llm.TextBlock:
			parts = append(parts, compatPart{Type: "text", Text: v.Text})
		case llm.ImageBlock:
			parts = append(parts, compatPart{Type: "image_url", ImageURL: &compatImageURL{
				URL: imageDataURL(v.MediaType, v.Data),
			}})
		}
	}
	return parts, "", nil
}

// resolveReasonField returns which key reasoning replays under: the configured
// field, else a surviving thinking block's own originating source.
func resolveReasonField(m llm.Message, caps llm.Capabilities) string {
	if caps.ReasoningField != "" {
		return caps.ReasoningField
	}
	for _, b := range m.Content {
		if tb, ok := b.(llm.ThinkingBlock); ok && tb.Field != "" {
			return tb.Field
		}
	}
	return ""
}

// imageDataURL renders an image as the base64 data URL both OpenAI dialects
// carry inline images in.
func imageDataURL(mediaType string, data []byte) string {
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// compatTools converts tool schemas to the chat-completions wire form. When
// strict is set every tool carries an explicit "strict": false rather than
// omitting the field.
func compatTools(tools []llm.ToolSchema, strict bool) []compatTool {
	out := make([]compatTool, len(tools))
	for i, t := range tools {
		schema := compatToolSchema{Name: t.Name, Description: t.Description, Parameters: t.Parameters}
		if strict {
			schema.Strict = ptrOf(false)
		}
		out[i] = compatTool{Type: typeFunction, Function: schema}
	}
	return out
}

// compatToolChoice renders the tool choice, nil when the default applies.
func compatToolChoice(tc llm.ToolChoice) any {
	switch tc.Mode {
	case llm.ToolChoiceNone:
		return llm.ValueNone
	case llm.ToolChoiceRequired:
		return "required"
	case llm.ToolChoiceSpecific:
		return map[string]any{
			"type": typeFunction, typeFunction: map[string]string{"name": tc.Name},
		}
	default:
		return nil
	}
}

// blockCounter allocates block indexes for one stream. Content regions and
// tool calls share it, so a region opening after calls were announced never
// reuses an index a call claimed, and a late call never reuses a region's.
type blockCounter struct {
	next int
}

// alloc returns the next unclaimed index.
func (b *blockCounter) alloc() int {
	i := b.next
	b.next++
	return i
}

// compatState is the mutable decode state one stream carries, shared by the
// chat-completions dialects: thinking and text regions alternate on it and tool
// calls claim block indexes from the same counter.
type compatState struct {
	caps        llm.Capabilities
	split       *thinkSplitter
	tools       *toolAccumulator
	blocks      *blockCounter
	thinkIdx    int
	textIdx     int
	thinkBuf    strings.Builder // accumulated for the end block
	textBuf     strings.Builder
	reasonField string // delta field that supplied the thinking text
	details     json.RawMessage
	usage       llm.Usage
	stop        llm.StopReason
	stopRaw     string // verbatim finish_reason
	sawFinish   bool   // a finish_reason frame arrived, whatever it mapped to
	sawMeta     bool
}

// newCompatState returns the decode state for a stream over caps, with no
// region open.
func newCompatState(caps llm.Capabilities) *compatState {
	return &compatState{
		caps:     caps,
		split:    newThinkSplitter(caps.ThinkOpen, caps.ThinkClose),
		blocks:   &blockCounter{},
		thinkIdx: -1,
		textIdx:  -1,
	}
}

// compatStream decodes a chat-completions event stream.
type compatStream struct {
	ctx     context.Context
	resp    *http.Response
	sse     *SSEReader
	profile compatProfile
	st      *compatState
	*streamPump
}

func newCompatStream(ctx context.Context, resp *http.Response, caps llm.Capabilities,
	profile compatProfile, log func(llm.HTTPLogEvent)) *compatStream {
	s := &compatStream{
		ctx:     ctx,
		resp:    resp,
		sse:     NewSSEReader(resp.Body, 0),
		profile: profile,
		st:      newCompatState(caps),
	}
	s.streamPump = newStreamPump(ctx, resp.Body, s.readFrame, log)
	return s
}

// readFrame decodes one SSE frame into zero or more events.
func (s *compatStream) readFrame() []llm.Event {
	frame, err := s.sse.Next(s.ctx)
	if err != nil {
		return s.finish(err)
	} else if frame.IsDone() {
		return s.finish(io.EOF)
	}

	var chunk compatChunk
	if err = json.Unmarshal(frame.Data, &chunk); err != nil {
		return s.finish(err)
	}
	if chunk.Error != nil {
		return s.finish(frameAPIError(s.profile.name,
			chunk.Error.codeString(), chunk.Error.Message))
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
	}
	if s.profile.extra != nil {
		events = append(events, s.profile.extra(frame.Data, s.st)...)
	}
	return events
}

// decodeDelta turns one choice delta into events.
func (s *compatStream) decodeDelta(c compatChoi) []llm.Event {
	st := s.st

	// the first non-empty of reasoning_content, reasoning, reasoning_text wins.
	// Chutes.ai sends the same text in two fields and this order picks the right one.
	reasoning, field := deltaReasonText(c.Delta)
	if field != "" {
		st.reasonField = field
	}
	content := c.Delta.Content
	if st.caps.ThinkOpen != "" && content != "" {
		var thinking string
		content, thinking = st.split.Write(content)
		reasoning += thinking
	}
	if len(c.Delta.ReasoningDetails) > 0 {
		st.details = c.Delta.ReasoningDetails
	}
	events := st.emitContent(reasoning, content)

	for _, tc := range c.Delta.ToolCalls {
		if st.tools == nil {
			st.tools = newToolAccumulator(st.blocks)
		}
		events = append(events, st.tools.Delta(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments)...)
	}
	if c.FinishReason != "" {
		st.stop = stopReasonFrom(c.FinishReason)
		st.stopRaw = c.FinishReason
		st.sawFinish = true
		if st.tools != nil {
			// the finish reason ends generation, so the streamed calls are complete:
			// a proxy restarting index numbering later in the same response must not
			// merge into them. Open regions close with the calls, keeping block order
			// aligned with the stream. n is always 1, so the whole stream closes here.
			events = append(events, st.closeBlocks()...)
		}
	}
	return events
}

// emitContent emits the block events for one reasoning/content pair, closing
// and opening blocks as the sides alternate. Either side may be empty.
func (st *compatState) emitContent(reasoning, content string) []llm.Event {
	var events []llm.Event
	if reasoning != "" {
		// entering thinking closes an open text segment, keeping block order
		if st.textIdx >= 0 {
			events = append(events, st.endText())
		}
		if st.thinkIdx < 0 {
			st.thinkIdx = st.blocks.alloc()
			events = append(events, llm.Event{Type: llm.EventThinkingStart, Index: st.thinkIdx})
		}
		st.thinkBuf.WriteString(reasoning)
		events = append(events, llm.Event{Type: llm.EventThinkingDelta, Index: st.thinkIdx, Text: reasoning})
	}
	if content != "" {
		// entering text closes an open thinking segment
		if st.thinkIdx >= 0 {
			events = append(events, st.endThinking())
		}
		if st.textIdx < 0 {
			st.textIdx = st.blocks.alloc()
			events = append(events, llm.Event{Type: llm.EventTextStart, Index: st.textIdx})
		}
		st.textBuf.WriteString(content)
		events = append(events, llm.Event{Type: llm.EventTextDelta, Index: st.textIdx, Text: content})
	}
	return events
}

// endThinking closes the thinking block, carrying the replay tokens and its
// originating field: the delta field, else the configured one when tag-split
// reasoning arrived on the content channel. Idempotent, since both the text
// transition and the terminal drain call it.
func (st *compatState) endThinking() llm.Event {
	idx := st.thinkIdx
	st.thinkIdx = -2 // closed, so a later drain does not repeat it
	field := st.reasonField
	if field == "" {
		field = st.caps.ReasoningField
	}
	event := llm.Event{Type: llm.EventThinkingEnd, Index: idx,
		Block: llm.ThinkingBlock{Text: st.thinkBuf.String(), ReasoningDetails: st.details, Field: field}}
	// reset per-block accumulators so a second region starts clean
	st.thinkBuf.Reset()
	st.details = nil
	st.reasonField = ""
	return event
}

// endText closes the text block, carrying its accumulated content. It is
// idempotent so both the thinking transition and the terminal drain may call it.
func (st *compatState) endText() llm.Event {
	idx := st.textIdx
	st.textIdx = -2 // closed, so a later drain does not repeat it
	event := llm.Event{Type: llm.EventTextEnd, Index: idx,
		Block: llm.TextBlock{Text: st.textBuf.String()}}
	// reset per-block accumulators so a second region starts clean
	st.textBuf.Reset()
	return event
}

// deltaReasonText returns the first non-empty reasoning field and its name.
func deltaReasonText(d compatDelta) (text, field string) {
	switch {
	case d.ReasoningContent != "":
		return d.ReasoningContent, "reasoning_content"
	case d.Reasoning != "":
		return d.Reasoning, "reasoning"
	case d.ReasoningText != "":
		return d.ReasoningText, "reasoning_text"
	default:
		return "", ""
	}
}

// closeBlocks drains the open thinking and text regions, then the tool calls,
// in stream order. Idempotent per block, so the finish reason boundary and the
// terminal drain may both call it.
func (st *compatState) closeBlocks() []llm.Event {
	var events []llm.Event
	if st.thinkIdx >= 0 {
		events = append(events, st.endThinking())
	}
	if st.textIdx >= 0 {
		events = append(events, st.endText())
	}
	if st.tools != nil {
		events = append(events, st.tools.Close()...)
	}
	return events
}

// drain closes every open block, releasing a withheld inline-tag tail through
// the same emit path as a delta first, so it reaches the end blocks.
func (st *compatState) drain() []llm.Event {
	var events []llm.Event
	if st.caps.ThinkOpen != "" {
		text, thinking := st.split.Flush()
		events = append(events, st.emitContent(thinking, text)...)
	}
	return append(events, st.closeBlocks()...)
}

// inferStop returns the received finish reason, else one inferred from the
// accumulated blocks.
func (st *compatState) inferStop() llm.StopReason {
	if st.stop != llm.StopUnknown {
		return st.stop
	}
	if st.tools != nil {
		return llm.StopToolUse
	}
	return llm.StopEndTurn
}

// terminate drains the open blocks and emits the terminal events through pump.
// A stream that reports finish reasons but saw none is truncated.
func (st *compatState) terminate(pump *streamPump, cause error) []llm.Event {
	events := st.drain()
	return append(events, pump.terminal(cause,
		st.sawFinish || !st.caps.SupportsFinishReason, st.inferStop, st.stopRaw, st.usage)...)
}

// finish drains the accumulators and emits the terminal events.
func (s *compatStream) finish(cause error) []llm.Event {
	if s.done {
		return nil
	}
	return s.st.terminate(s.streamPump, cause)
}
