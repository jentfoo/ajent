package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/llm"
)

// responsesProvider serves the OpenAI Responses API, falling back to the shared
// chat-completions dialect for a model whose compat block asks for it.
type responsesProvider struct {
	client   *httpClient
	name     string
	fallback *compatProvider
}

// newResponsesProvider returns a Responses API provider with a chat-completions
// fallback for models that lack it.
func newResponsesProvider(name string, client *httpClient) *responsesProvider {
	// the fallback rides the endpoint's own chat-completions profile
	profile := profileFor(name, llm.FlavorOpenAI, client.base.String(), nil)
	return &responsesProvider{
		client:   client,
		name:     name,
		fallback: &compatProvider{client: client, profile: profile},
	}
}

// Name returns the provider name.
func (p *responsesProvider) Name() string { return p.name }

// Stream sends a request and returns its normalized event stream. The dialect
// is chosen per model from the resolved capabilities, not sniffed at runtime.
func (p *responsesProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if usesCompatBody(req.Model.Caps) {
		return p.fallback.Stream(ctx, req) // this model speaks chat-completions
	}
	body, err := buildResponsesBody(req)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.do(ctx, httpReq{
		method: http.MethodPost, path: "/responses", body: body,
		headers: requestHeaders(req.Model.Headers, req), classify: compatClassifier(p.name, llm.FlavorOpenAI),
		retry: boundRetry(req.Retry),
	})
	if err != nil {
		return nil, err
	}
	return newResponsesStream(ctx, resp, p.name, p.client.log), nil
}

// buildResponsesBody marshals a request into a Responses API body. It is pure,
// so request shape can be asserted without a server.
func buildResponsesBody(req llm.Request) ([]byte, error) {
	req = llm.Prepare(req)
	caps := req.Model.Caps
	items, err := responsesInput(req, caps)
	if err != nil {
		return nil, err
	}

	body := respRequest{
		Model:        req.Model.ID,
		Input:        items,
		Instructions: llm.BlocksText(req.System),
		Stream:       true,
	}
	if req.MaxTokens > 0 {
		// openai rejects a max_output_tokens below its floor
		body.MaxOutputTokens = ptrOf(max(req.MaxTokens, respMinOutputTokens))
	}
	if req.Temperature != nil && caps.Temperature {
		body.Temperature = req.Temperature
	}
	if len(req.Tools) > 0 {
		// deferred tools load via injected items, not the top-level list
		body.Tools = responsesTools(bulk.SliceFilter(func(t llm.ToolSchema) bool { return !t.Deferred }, req.Tools), caps)
		if caps.ToolChoice {
			body.ToolChoice = responsesToolChoice(req.ToolChoice)
		}
		if caps.ParallelTools {
			body.ParallelTools = ptrOf(true)
		}
	}
	if caps.Dialect == llm.DialectOpenAIResponses && caps.Reasoning {
		// the responses dialect stays ungated by SupportsReasoningEffort. It
		// clamps internally like every encoder so a bare build is self-contained.
		level := llm.EffectiveLevel(req.Model, req.Reasoning.Level)
		if level != llm.LevelUnset { // unset writes no reasoning field at all
			if on := level != llm.LevelOff; on {
				if effort, ok := levelValue(caps, level); ok && effort != "" {
					body.Reasoning = &respReasoning{Effort: effort, Summary: "auto"}
					// the encrypted payload is requested whenever a non-off reasoning
					// param is sent, independent of server-side store state
					body.Include = []string{respEncryptedInclude}
				}
			} else if e, ok := offValue(caps, llm.ValueNone); ok {
				// explicit off still names an effort so the model stops thinking. A
				// model that cannot stop resolved off to its lowest depth above instead.
				body.Reasoning = &respReasoning{Effort: e}
			}
		}
	}
	// replay rides the encrypted payload, never server-side state. The key is
	// first-class on this dialect so it is always accepted
	body.Store = ptrOf(false)
	if req.Cache.Enabled && req.SessionID != "" && caps.SupportsExplicitPromptCache {
		body.PromptCacheKey = clampPromptCacheKey(req.SessionID)
	}
	// configured extra keys win over our own, like the compat dialect
	return marshalMerged(body, mergeExtra(caps.ExtraBody, req.ExtraBody))
}

// responsesInput converts the content model to the typed input item list.
func responsesInput(req llm.Request, caps llm.Capabilities) ([]respItem, error) {
	msgs := req.Messages // already normalized by llm.Prepare
	out := make([]respItem, 0, len(msgs))
	schemaByName := bulk.SliceToIndexBy(func(t llm.ToolSchema) string { return t.Name }, req.Tools)
	// loaded tracks names already materialized by an earlier result this turn,
	// so a repeated reference does not re-emit the same tool definition.
	loaded := make(map[string]bool)

	// msgIndex counts every converted message so fallback ids stay unique across
	// turns. Every message counts once.
	var msgIndex int
	for _, m := range msgs {
		items, err := responsesItems(m, caps, schemaByName, loaded, msgIndex)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		msgIndex++
	}
	return out, nil
}

// responsesItems converts one message, which expands into several items when it
// carries reasoning, tool calls or tool results alongside text. Items follow
// block order. A run of text is flushed as one message item whenever a non-text
// block interrupts it and at the end of the message.
func responsesItems(m llm.Message, caps llm.Capabilities, schemaByName map[string]llm.ToolSchema,
	loaded map[string]bool, msgIndex int) ([]respItem, error) {
	var out []respItem
	var content []respContent
	var id, phase string
	var textN int // text-block counter for fallback ids within this message

	flushMessage := func() {
		if len(content) == 0 {
			return
		}
		role := string(m.Role)
		switch m.Role {
		case llm.RoleTool:
			role = roleUser
		case llm.RoleSystem:
			// a mid-conversation system message uses the developer role when the
			// model accepts it, else stays as system
			if caps.DeveloperRole {
				role = roleDeveloper
			}
		}
		out = append(out, respItem{Type: respTypeMessage, Role: role,
			Content: content, Status: "completed", ID: id, Phase: phase})
		content = nil
		id, phase = "", ""
	}

	for _, b := range m.Content {
		switch v := b.(type) {
		case llm.TextBlock:
			if v.Text == "" {
				continue
			}
			iid, ph := parseTextSignature(v.Signature)
			// a signed block whose id differs from the open run starts its own
			// message item, so commentary and final answer keep distinct ids across turns
			if len(content) > 0 && iid != "" {
				if nid := shortenTextID(iid); nid != id {
					flushMessage()
				}
			}
			kind := respInputText
			if m.Role == llm.RoleAssistant {
				kind = respOutputText
			}
			content = append(content, respContent{Type: kind, Text: v.Text})
			switch {
			case iid != "": // the original item id keeps the replay stable
				id, phase = shortenTextID(iid), ph
			case len(content) > 1:
				// an unsigned continuation merges into the open run, keeping its identity
			default: // first block of a message gets a fresh fallback id
				if textN > 0 {
					id = fmt.Sprintf("msg_pi_%d_%d", msgIndex, textN)
				} else {
					id = fmt.Sprintf("msg_pi_%d", msgIndex)
				}
				phase = ""
			}
			textN++
		case llm.ImageBlock:
			if !caps.Images {
				return nil, errors.New("llm: model does not accept image input")
			}
			content = append(content, respContent{Type: respInputImage,
				ImageURL: imageDataURL(v.MediaType, v.Data)})
		case llm.ThinkingBlock:
			flushMessage()
			switch {
			case len(v.Item) > 0: // replay the original serialized item verbatim
				out = append(out, respItem{Type: respTypeReasoning, Raw: slices.Clone(v.Item)})
			case v.ItemID != "" && v.Encrypted != "":
				// transcripts written before verbatim capture fall back to a stub
				out = append(out, respItem{Type: respTypeReasoning, ID: v.ItemID,
					EncryptedContent: v.Encrypted, Summary: []any{}})
			}
			// else nothing replayable: an id alone cannot resolve with store:false
		case llm.ToolCallBlock:
			flushMessage()
			callID, itemID, _ := strings.Cut(v.ID, "|") // the piped id splits into call and item parts
			if !strings.HasPrefix(itemID, "fc_") {
				itemID = "" // the API rejects a function_call id in any other form
			}
			out = append(out, respItem{Type: respTypeFunction, CallID: callID,
				Name: v.Name, Arguments: string(v.Input), ID: itemID})
		case llm.ToolResultBlock:
			flushMessage()
			callID, _, _ := strings.Cut(v.CallID, "|")
			out = append(out, respItem{Type: respTypeFuncOutput, CallID: callID,
				Output: toolResultOutput(caps, v.Content)})
			if len(v.AddedToolNames) > 0 && (caps.SupportsAdditionalTools || caps.SupportsToolSearch) {
				out = append(out, responsesAddedTools(v.AddedToolNames, schemaByName, loaded, caps)...)
			}
		}
	}
	flushMessage()
	return out, nil
}

// toolResultOutput renders a tool result's output for function_call_output: a
// plain text string, or an array of input_text/input_image parts when the result
// kept images and the model accepts them.
func toolResultOutput(caps llm.Capabilities, blocks llm.BlockList) any {
	text := llm.BlocksText(blocks)
	if caps.Dialect != llm.DialectOpenAIResponses || !caps.Images || !llm.HasImage(blocks) {
		return text
	}
	parts := make([]respContent, 0, len(blocks))
	if text != "" {
		parts = append(parts, respContent{Type: respInputText, Text: text})
	}
	for _, img := range llm.ImageBlocks(blocks) {
		parts = append(parts, respContent{Type: respInputImage,
			ImageURL: imageDataURL(img.MediaType, img.Data)})
	}
	return parts
}

// responsesAddedTools materializes the tools a result references. additional_tools
// injects them directly, while tool_search pairs a client-executed search call with its
// deferred output so the model can load on demand.
func responsesAddedTools(names []string, schemaByName map[string]llm.ToolSchema,
	loaded map[string]bool, caps llm.Capabilities) []respItem {
	tools := make([]respTool, 0, len(names))
	added := make([]string, 0, len(names))
	for _, name := range names {
		if loaded[name] {
			continue // already materialized this turn
		}
		t, ok := schemaByName[name]
		// only load-on-demand tools are injected, since an immediate one is already in the top list
		if !ok || !t.Deferred {
			continue
		}
		loaded[name] = true
		added = append(added, name)
		tools = append(tools, responsesLoadedTool(t, caps))
	}
	if len(tools) == 0 {
		return nil
	}
	if !caps.SupportsToolSearch {
		// message-anchored injection is the default when tool search is off
		return []respItem{{Type: respTypeAdditionalTls, Role: roleDeveloper, Tools: tools}}
	}
	callID := "tool_load_" + shortHash(strings.Join(added, ","))
	search := make([]respItem, 0, 2)
	search = append(search, respItem{
		Type: respTypeToolSearchCall, CallID: callID,
		Execution: &respExec{Mode: valueClient}, Status: statusCompleted,
		Query: strings.Join(added, " "), SearchLimit: ptrOf(len(tools)),
	})
	deferred := slices.Clone(tools)
	for i := range deferred {
		// the output lists them as load-on-demand so only a search materializes one
		deferred[i].DeferLoading = ptrOf(true)
	}
	return append(search, respItem{Type: respTypeToolSearchOut, CallID: callID,
		Execution: &respExec{Mode: valueClient}, Status: statusCompleted, Tools: deferred})
}

// responsesLoadedTool converts one tool schema to the responses wire shape,
// shared by the top-level tools list and added-tools payloads.
func responsesLoadedTool(t llm.ToolSchema, caps llm.Capabilities) respTool {
	if caps.SupportsGrammarTools && t.Grammar != nil {
		return respTool{Type: respTypeCustom, Name: t.Name, Description: t.Description,
			Format: &respToolFormat{Type: "grammar", Syntax: t.Grammar.Syntax,
				Definition: t.Grammar.Definition}}
	}
	out := respTool{Type: typeFunction, Name: t.Name, Description: t.Description,
		Parameters: t.Parameters}
	if caps.SupportsStrict {
		// explicit non-strict mirrors the chat-completions compat shape
		out.Strict = ptrOf(false)
	}
	return out
}

// responsesTools converts tool schemas to the flat Responses form, reusing the
// same per-tool shape as added-tools payloads.
func responsesTools(tools []llm.ToolSchema, caps llm.Capabilities) []respTool {
	out := make([]respTool, 0, len(tools))
	for _, t := range tools {
		out = append(out, responsesLoadedTool(t, caps))
	}
	return out
}

// responsesToolChoice renders the tool choice, nil when the default applies.
func responsesToolChoice(tc llm.ToolChoice) any {
	switch tc.Mode {
	case llm.ToolChoiceNone:
		return llm.ValueNone
	case llm.ToolChoiceRequired:
		return "required"
	case llm.ToolChoiceSpecific:
		return map[string]string{"type": typeFunction, "name": tc.Name}
	default:
		return nil
	}
}

// textSignatureV1 is the versioned form a text block carries its message id and
// phase in, so replays stay stable across turns.
type textSignatureV1 struct {
	V     int    `json:"v"`
	ID    string `json:"id"`
	Phase string `json:"phase,omitempty"`
}

// encodeTextSignature renders a responses message id and phase into the signature
// a text block carries.
func encodeTextSignature(id, phase string) string {
	b, _ := json.Marshal(textSignatureV1{V: 1, ID: id, Phase: phase})
	return string(b)
}

// parseTextSignature returns the message id and phase a signature carries,
// accepting both the versioned object and a bare legacy id.
func parseTextSignature(sig string) (id, phase string) {
	sig = strings.TrimSpace(sig)
	if !strings.HasPrefix(sig, "{") || len(sig) == 0 {
		return sig, "" // a bare or empty signature is the id itself
	}
	var v textSignatureV1
	if err := json.Unmarshal([]byte(sig), &v); err != nil {
		return strings.TrimSpace(sig), ""
	}
	id = v.ID
	switch v.Phase { // only the phases that round-trip are accepted back
	case "commentary", "final_answer":
		phase = v.Phase
	}
	return id, phase
}

// shortHash returns an FNV-64a base36 digest of s, for generated ids that must
// be bounded and stable. Only determinism matters here.
func shortHash(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return strconv.FormatUint(h.Sum64(), 36)
}

// shortenTextID hashes an overlong message id so replays stay bounded. Ids at or
// under the limit pass through unchanged.
func shortenTextID(id string) string {
	if len(id) > maxReplayTextID {
		return "msg_" + shortHash(id)
	}
	return id
}

// marshalMerged marshals a body and folds configured extra keys over it.
func marshalMerged(body any, extra map[string]json.RawMessage) ([]byte, error) {
	data, err := json.Marshal(body)
	if err != nil || len(extra) == 0 {
		return data, err
	}
	var merged map[string]json.RawMessage
	if err = json.Unmarshal(data, &merged); err != nil {
		return nil, err
	}
	maps.Copy(merged, extra)
	return json.Marshal(merged)
}

// responsesStream decodes a Responses API event stream.
type responsesStream struct {
	ctx      context.Context
	resp     *http.Response
	sse      *SSEReader
	provider string
	*streamPump

	items map[int]*respOpenItem
	// emittedReasoning remembers each thinking block's output index so a terminal
	// response that supplies an encrypted payload the done event omitted can
	// re-emit it (azure backfill). keyed by reasoning item id.
	emittedReasoning map[string]respEmittedThink
	usage            llm.Usage
	status           string
	incomplete       string // incomplete_details.reason, when the response stopped short
	sawTool          bool
	// textDeltas marks output indexes that surfaced a text delta, so the
	// terminal refusal backfill does not duplicate what already streamed.
	textDeltas map[int]bool
}

// respEmittedThink is a thinking block already emitted for an output index,
// kept so the azure backfill can replace it with one carrying encrypted content.
type respEmittedThink struct {
	idx   int
	block llm.ThinkingBlock
}

// respOpenItem is an output item being streamed.
type respOpenItem struct {
	kind   string
	id     string
	callID string
	name   string
	text   strings.Builder
	raw    json.RawMessage // completed item, for verbatim replay

	// pendingSep defers the inter-part separator to the next delta: part.done also
	// fires after the final part, so emitting there would trail every block.
	pendingSep bool
}

func newResponsesStream(ctx context.Context, resp *http.Response, provider string,
	log func(llm.HTTPLogEvent)) *responsesStream {
	s := &responsesStream{
		ctx: ctx, resp: resp, provider: provider,
		sse:              NewSSEReader(resp.Body, 0),
		items:            make(map[int]*respOpenItem),
		emittedReasoning: make(map[string]respEmittedThink),
		textDeltas:       make(map[int]bool),
	}
	s.streamPump = newStreamPump(ctx, resp.Body, s.readFrame, log)
	return s
}

// readFrame decodes one SSE frame into zero or more events.
func (s *responsesStream) readFrame() []llm.Event {
	frame, err := s.sse.Next(s.ctx)
	if err != nil {
		return s.finish(err)
	}

	var ev respEvent
	if err = json.Unmarshal(frame.Data, &ev); err != nil {
		return s.finish(err)
	}

	switch ev.Type {
	case "response.created":
		meta := &llm.StreamMeta{}
		if ev.Response != nil {
			meta.Model, meta.RequestID = ev.Response.Model, ev.Response.ID
		}
		return []llm.Event{{Type: llm.EventMessageStart, Meta: meta}}
	case "response.output_item.added":
		return s.onItemAdded(ev)
	case "response.output_text.delta", "response.refusal.delta":
		// refusal is assistant output, streamed and persisted like text
		return s.onDelta(ev, llm.EventTextDelta)
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		// reasoning_text is the inline content form, while summary_text streams the
		// condensed version. Both feed the thinking block.
		return s.onDelta(ev, llm.EventThinkingDelta)
	case "response.reasoning_summary_part.done":
		return s.onSummaryDone(ev)
	case "response.function_call_arguments.delta":
		return s.onDelta(ev, llm.EventToolCallDelta)
	case "response.output_item.done":
		return s.onItemDone(ev)
	case "response.completed", "response.incomplete":
		return s.onCompleted(ev)
	case "response.failed", "error":
		return s.finish(s.frameError(ev))
	default:
		return nil // lifecycle frames we do not need
	}
}

// frameError builds the error a failure frame carries, verdicted like a
// pre-stream response when its code names a status.
func (s *responsesStream) frameError(ev respEvent) error {
	msg, code := ev.Message, ev.Code
	if ev.Response != nil && ev.Response.Error != nil {
		msg, code = ev.Response.Error.Message, ev.Response.Error.Code
	}
	if msg == "" {
		msg = "stream error"
	}
	return frameAPIError(s.provider, code, msg)
}

func (s *responsesStream) onItemAdded(ev respEvent) []llm.Event {
	if ev.Item == nil {
		return nil
	}
	it := &respOpenItem{kind: ev.Item.Type, id: ev.Item.ID,
		callID: ev.Item.CallID, name: ev.Item.Name}
	s.items[ev.OutputIndex] = it

	switch it.kind {
	case respTypeReasoning:
		return []llm.Event{{Type: llm.EventThinkingStart, Index: ev.OutputIndex}}
	case respTypeMessage:
		return []llm.Event{{Type: llm.EventTextStart, Index: ev.OutputIndex}}
	case respTypeFunction:
		s.sawTool = true
		return []llm.Event{{Type: llm.EventToolCallStart, Index: ev.OutputIndex,
			ToolCallID: it.callID, ToolName: it.name}}
	default:
		return nil
	}
}

func (s *responsesStream) onDelta(ev respEvent, typ llm.EventType) []llm.Event {
	it := s.items[ev.OutputIndex]
	if it == nil || ev.Delta == "" {
		return nil
	}
	if typ == llm.EventTextDelta {
		s.textDeltas[ev.OutputIndex] = true
	}
	text := ev.Delta
	if typ == llm.EventThinkingDelta && it.pendingSep {
		it.pendingSep = false // consume the deferred separator
		text = "\n\n" + text
	}
	it.text.WriteString(text)

	out := llm.Event{Type: typ, Index: ev.OutputIndex, Text: text}
	if typ == llm.EventToolCallDelta {
		out.ToolCallID = it.callID
	}
	return []llm.Event{out}
}

// onSummaryDone defers a blank-line separator onto the open reasoning item so
// the next thinking delta joins completed summary parts with it. Emits no events.
func (s *responsesStream) onSummaryDone(ev respEvent) []llm.Event {
	if it := s.items[ev.OutputIndex]; it != nil {
		it.pendingSep = true
	}
	return nil
}

func (s *responsesStream) onItemDone(ev respEvent) []llm.Event {
	it := s.items[ev.OutputIndex]
	if it == nil {
		return nil
	}
	delete(s.items, ev.OutputIndex)
	if ev.Item != nil { // the completed item carries the replay tokens
		if ev.Item.ID != "" {
			it.id = ev.Item.ID
		}
		if ev.Item.CallID != "" {
			it.callID = ev.Item.CallID
		}
		if ev.Item.Name != "" {
			it.name = ev.Item.Name
		}
		if len(ev.Item.Raw) > 0 {
			it.raw = slices.Clone(ev.Item.Raw)
		}
	}

	switch it.kind {
	case respTypeReasoning:
		block := llm.ThinkingBlock{Text: it.text.String(), ItemID: it.id, Item: it.raw}
		if ev.Item != nil && ev.Item.EncryptedContent != "" {
			block.Encrypted = ev.Item.EncryptedContent
		}
		// remember the emission so a terminal response that supplies an encrypted
		// payload this done event omitted can re-emit it before llm.EventDone
		s.emittedReasoning[block.ItemID] = respEmittedThink{idx: ev.OutputIndex, block: block}
		return []llm.Event{{Type: llm.EventThinkingEnd, Index: ev.OutputIndex, Block: block}}
	case respTypeMessage:
		var sig string
		if ev.Item != nil {
			sig = encodeTextSignature(ev.Item.ID, ev.Item.Phase)
		}
		return []llm.Event{{Type: llm.EventTextEnd, Index: ev.OutputIndex,
			Block: llm.TextBlock{Text: it.text.String(), Signature: sig}}}
	case respTypeFunction:
		args := it.text.String()
		if ev.Item != nil && ev.Item.Arguments != "" {
			args = ev.Item.Arguments
		}
		input, err := finishToolInput(args)
		// the item id pairs with the tool result for same-model reasoning reuse.
		// It is appended only when present so bare ids stay unchanged.
		toolID := it.callID
		if ev.Item != nil && strings.HasPrefix(ev.Item.ID, "fc_") {
			toolID = it.callID + "|" + ev.Item.ID
		}
		return []llm.Event{{Type: llm.EventToolCallEnd, Index: ev.OutputIndex,
			ToolCallID: it.callID, ToolName: it.name,
			Block: llm.ToolCallBlock{ID: toolID, Name: it.name, Input: input}, Err: err}}
	default:
		return nil
	}
}

func (s *responsesStream) onCompleted(ev respEvent) []llm.Event {
	var out []llm.Event
	if ev.Response != nil {
		s.status = ev.Response.Status
		if d := ev.Response.IncompleteDetails; d != nil && d.Reason != "" {
			s.incomplete = d.Reason
		}
		// azure can omit reasoning.encrypted_content from output_item.done and give
		// it only in response.completed.output, so re-emit any thinking block that was
		// missing one before llm.EventDone to keep stateless replay working
		for _, item := range ev.Response.Output {
			if item.Type != respTypeReasoning || item.EncryptedContent == "" {
				continue
			}
			got, ok := s.emittedReasoning[item.ID]
			if !ok || got.block.Encrypted != "" {
				continue // already captured or unknown id
			}
			blk := llm.ThinkingBlock{Text: got.block.Text, ItemID: item.ID,
				Encrypted: item.EncryptedContent, Item: slices.Clone(item.Raw)}
			out = append(out, llm.Event{Type: llm.EventThinkingEnd, Index: got.idx, Block: blk})
		}
		out = append(out, s.refusalBackfill(ev.Response.Output)...)
		if ev.Response.Usage != nil {
			s.usage = ev.Response.Usage.toUsage()
			out = append(out, llm.Event{Type: llm.EventUsage, Usage: s.usage})
		}
	}
	return append(out, s.finish(io.EOF)...)
}

// refusalBackfill re-surfaces refusal content a terminal response carries for
// message items that streamed no text delta, so a refusal-only response does
// not collapse into an empty turn. Events mirror a streamed text block.
func (s *responsesStream) refusalBackfill(output []respItem) []llm.Event {
	var out []llm.Event
	for i, item := range output {
		if item.Type != respTypeMessage || s.textDeltas[i] {
			continue
		}
		var b strings.Builder
		for _, c := range item.Content {
			if c.Type == respContentRefusal {
				b.WriteString(c.Refusal)
			}
		}
		refusal := b.String()
		if refusal == "" {
			continue
		}
		out = append(out,
			llm.Event{Type: llm.EventTextStart, Index: i},
			llm.Event{Type: llm.EventTextDelta, Index: i, Text: refusal},
			llm.Event{Type: llm.EventTextEnd, Index: i, Block: llm.TextBlock{
				Text: refusal, Signature: encodeTextSignature(item.ID, item.Phase)}},
		)
	}
	return out
}

// respStopReason maps a terminal response status. An incomplete stop is
// output-token truncation only when the API says so, since other reasons (content
// filter) are not truncation and must not be retried as one.
func respStopReason(status string, sawToolCall bool, incompleteReason string) llm.StopReason {
	switch status {
	case "incomplete":
		if strings.EqualFold(incompleteReason, llm.FieldMaxOutputTokens) || incompleteReason == "" {
			// an absent reason keeps the safe truncation default: partial text is never acted on
			return llm.StopMaxTokens
		}
		return llm.StopIncomplete
	case "failed":
		return llm.StopError
	default:
		// completed, or an unrecognized status resolving like an absent one: decide
		// on the accumulated blocks. The module cannot call what it cannot name a
		// refusal; StopRaw keeps the spelling for logs.
		if sawToolCall {
			return llm.StopToolUse
		}
		return llm.StopEndTurn
	}
}

// finish emits the one terminal llm.EventDone carrying stop reason and usage.
func (s *responsesStream) finish(cause error) []llm.Event {
	// responses carries no finish_reason; its lifecycle status is the nearest
	// spelling, so it rides StopRaw for logs
	return s.terminal(cause, s.status != "", s.inferStop, s.status, s.usage)
}

// inferStop maps the terminal response status, never returning unknown.
func (s *responsesStream) inferStop() llm.StopReason {
	return respStopReason(s.status, s.sawTool, s.incomplete)
}
