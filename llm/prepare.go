package llm

import (
	"encoding/json"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"

	"github.com/go-analyze/bulk"
)

// maxCompatCallID is openai's cap on a chat-completions tool_call_id.
const maxCompatCallID = 40

// imageOmitted and toolImageOmitted are the placeholders a text-only model
// receives in place of an unsupported image block.
const (
	imageOmitted     = "(image omitted: model does not support images)"
	toolImageOmitted = "(tool image omitted: model does not support images)"
)

// noResult is the synthetic content answering an orphaned tool call.
const noResult = "No result provided"

// processedTools is the bridging assistant reply some chat-completions providers
// require between a tool-result turn and the next user message.
const processedTools = "I have processed the tool results."

// userOpener is the synthetic first user turn template-rendering servers need to
// see on an assistant-first history.
const userOpener = "Continue."

// toolImageLead introduces a user message carrying images split out of compat
// tool results.
const toolImageLead = "Attached image(s) from tool result:"

// Prepare returns req with its messages normalized for the target model:
// system lifted or folded, images downgraded, reasoning split, degraded or
// dropped per retention and origin, tool-call ids made legal and reused ones
// disambiguated, unanswered calls answered, dangling results dropped or moved
// to their call, malformed inputs replaced with {}, and the user opener or tail
// injected when required. Idempotent, and never writes through its input: clean
// stages share the caller's arrays, and pointer-held blocks become values.
// Every request path passes through it, so the estimator and the wire agree.
//
// A nil Origin reads as unknown provenance and gets foreign handling; a harness
// rebuilding history from persistence calls StampOrigin once per rebuild.
func Prepare(req Request) Request { return prepare(req, nil) }

// PrepareWithReport returns Prepare(req) beside a deterministic report of every
// change; a settled pass reports Empty. One carve-out: a model requiring
// thinking as text re-splits its own output every pass, so it reports
// ChangeInlineThinkingSplit and ChangeThinkingAsText each time.
func PrepareWithReport(req Request) (Request, Report) {
	var rep Report
	return prepare(req, &rep), rep
}

// prepare runs the normalization passes, recording every edit when rec is set.
func prepare(req Request, rec *Report) Request {
	caps := req.Model.Caps
	target := Origin{Provider: req.Model.Provider, Dialect: caps.Dialect, Model: req.Model.ID}

	// readers type-switch on values, so pointer-held blocks normalise away first
	req.System, _ = derefBlocks(req.System)
	req.Messages = derefMessages(req.Messages)

	req = liftSystem(req, caps, rec)
	req = foldSystem(req, caps, rec)
	msgs := downgradeImages(req.Messages, caps, rec)
	msgs = splitInlineThinking(msgs, caps, rec)
	msgs = normalizeContent(msgs, req.Reasoning.Retain, caps, target, rec)
	msgs = splitToolResultImages(msgs, caps, rec) // compat carries tool images separately
	msgs = repairToolInputs(msgs, rec)            // invalid args ride as {}, never raw
	msgs = pullLateResults(msgs, rec)             // separated answers ride back to their calls
	msgs = repairTurns(msgs, caps, rec)
	// repairs can expose a new leading system message, so lift once more
	req.Messages = msgs
	req = liftSystem(req, caps, rec)
	msgs = req.Messages
	msgs = repairUserOpener(msgs, caps, rec) // template servers raise on assistant-first histories
	msgs = repairUserTail(msgs, caps, rec)   // and on a history ending on tool results

	// stamp the resolved origin so a later Prepare pass sees same-model messages.
	// Writes clone first: msgs may share the caller's backing array by now, and an
	// in-place stale origin would reclassify id normalization on the next switch
	var stamped []Message // cloned messages once a stamp lands; nil while none do
	for i := range msgs {
		m := msgs[i]
		if m.Origin != nil && *m.Origin == target {
			continue
		}
		if stamped == nil {
			stamped = slices.Clone(msgs)
		}
		m.Origin = &target
		stamped[i] = m
	}
	if stamped != nil {
		msgs = stamped
	}
	req.Messages = msgs
	return req
}

// withContent returns m with content replaced, every other field carried, so a
// new Message field rides along. Messages built from nothing stay literals.
func withContent(m Message, content BlockList) Message {
	m.Content = content
	return m
}

// derefBlock returns b as a value block: pointer-held blocks dereference, so
// they type-switch downstream like every other block.
func derefBlock(b Block) Block {
	switch v := b.(type) {
	case *TextBlock:
		return *v
	case *ThinkingBlock:
		return *v
	case *ToolCallBlock:
		return *v
	case *ToolResultBlock:
		return *v
	case *ImageBlock:
		return *v
	default:
		return b
	}
}

// derefBlocks replaces every pointer-held block with its value, cloning only
// when one is found, so a clean list shares the caller's array.
func derefBlocks(blocks BlockList) (BlockList, bool) {
	var out BlockList
	for i, b := range blocks {
		if !pointerBlock(b) {
			if out != nil {
				out = append(out, b)
			}
			continue
		}
		if out == nil {
			out = make(BlockList, 0, len(blocks))
			out = append(out, blocks[:i]...)
		}
		out = append(out, derefBlock(b))
	}
	if out == nil {
		return blocks, false
	}
	return out, true
}

// pointerBlock reports whether b is a pointer-held block.
func pointerBlock(b Block) bool {
	switch b.(type) {
	case *TextBlock, *ThinkingBlock, *ToolCallBlock, *ToolResultBlock, *ImageBlock:
		return true
	default:
		return false
	}
}

// derefMessages makes every block list value-typed: message content and the
// content nested in each tool result. Clones only where a pointer was found.
func derefMessages(msgs []Message) []Message {
	var out []Message
	for i, m := range msgs {
		content, changed := derefBlocks(m.Content)
		for j, b := range content {
			tr, ok := b.(ToolResultBlock)
			if !ok {
				continue
			}
			inner, ptr := derefBlocks(tr.Content)
			if !ptr {
				continue
			}
			if !changed {
				content = slices.Clone(content)
				changed = true
			}
			tr.Content = inner
			content[j] = tr
		}
		if !changed {
			if out != nil {
				out = append(out, m) // untouched message shares the input's array
			}
			continue
		}
		if out == nil {
			out = slices.Clone(msgs[:i])
		}
		out = append(out, withContent(m, content))
	}
	if out == nil {
		return msgs
	}
	return out
}

// StampOrigin returns msgs with every assistant Origin set from m, for history
// one model produced whole; never writes through its input. Call once per
// rebuild from persistence, before the messages reach Prepare.
func StampOrigin(msgs []Message, m Model) []Message {
	target := Origin{Provider: m.Provider, Dialect: m.Caps.Dialect, Model: m.ID}
	var out []Message // cloned once a stamp lands; nil while none do
	for i, msg := range msgs {
		if msg.Role != RoleAssistant || (msg.Origin != nil && *msg.Origin == target) {
			continue
		}
		if out == nil {
			out = slices.Clone(msgs)
		}
		msg.Origin = &target
		out[i] = msg
	}
	if out == nil {
		return msgs
	}
	return out
}

// liftSystem moves the leading run of RoleSystem blocks into System on a
// dialect carrying the prompt as a field, after the blocks already there.
// System grows by clone; a second pass finds nothing to lift.
func liftSystem(req Request, caps Capabilities, rec *Report) Request {
	if caps.SystemAsRole || len(req.Messages) == 0 || req.Messages[0].Role != RoleSystem {
		return req
	}
	var lifted BlockList
	var n int
	for n < len(req.Messages) && req.Messages[n].Role == RoleSystem {
		lifted = append(lifted, req.Messages[n].Content...)
		n++
		reportAdd(rec, Change{Kind: ChangeSystemLifted})
	}
	req.System = slices.Concat(req.System, lifted)
	req.Messages = req.Messages[n:]
	return req
}

// foldSystem merges every system message past the head into the leading prompt
// on a model without supportsMidConvoSystemMessages: the last leading system
// message when one leads, else System itself. A second pass finds nothing.
func foldSystem(req Request, caps Capabilities, rec *Report) Request {
	if caps.SupportsMidConvoSystemMessages || len(req.Messages) == 0 {
		return req
	}
	var head int
	for head < len(req.Messages) && req.Messages[head].Role == RoleSystem {
		head++
	}
	msgs := req.Messages
	var folded BlockList
	var out []Message // rebuilt once the first fold lands
	for i := head; i < len(msgs); i++ {
		if msgs[i].Role != RoleSystem {
			if out != nil {
				out = append(out, msgs[i])
			}
			continue
		}
		if out == nil {
			out = slices.Clone(msgs[:i])
		}
		folded = append(folded, msgs[i].Content...)
		reportAdd(rec, Change{Kind: ChangeSystemFolded})
	}
	if out == nil {
		return req
	}
	if head == 0 {
		req.System = slices.Concat(req.System, folded)
	} else {
		out[head-1] = withContent(out[head-1], slices.Concat(out[head-1].Content, folded))
	}
	req.Messages = out
	return req
}

// takeBlocks returns the list a rewrite of src at slot j appends into, cloning
// everything before j so later writes never land in shared memory.
func takeBlocks(content, src BlockList, j int) BlockList {
	if content != nil {
		return content
	}
	out := make(BlockList, 0, len(src))
	return append(out, src[:j]...)
}

// keepBlock appends b once a rebuild is underway. Before that the input slice
// already holds it verbatim, so an unchanged message keeps sharing its array.
func keepBlock(content BlockList, b Block) BlockList {
	if content == nil {
		return nil
	}
	return append(content, b)
}

// splitInlineThinking moves tag-leaked reasoning from assistant text back into
// thinking blocks, since one stray tag makes template servers re-emit the
// message every turn. The transcript stays verbatim.
func splitInlineThinking(msgs []Message, caps Capabilities, rec *Report) []Message {
	if caps.Dialect != DialectOpenAICompletions || !caps.Reasoning {
		return msgs
	}
	open, close := thinkTagsFor(caps)
	var out []Message
	for i, m := range msgs {
		if m.Role != RoleAssistant || !hasThinkMarker(m.Content, open, close) {
			continue
		}
		if out == nil {
			out = slices.Clone(msgs)
		}
		// the channel this turn's reasoning arrived on is the channel the recovered
		// tail belongs to: a surviving sibling block carries its delta field, and the
		// configured field is the fallback when the whole turn leaked
		field := caps.ReasoningField
		for _, b := range m.Content {
			if tb, ok := b.(ThinkingBlock); ok && tb.Field != "" {
				field = tb.Field
			}
		}
		content := make(BlockList, 0, len(m.Content)+2)
		for _, b := range m.Content {
			if tb, ok := b.(TextBlock); ok {
				content = append(content, splitThinkText(tb.Text, open, close, field)...)
				continue
			}
			content = append(content, b)
		}
		m = withContent(m, content)
		out[i] = m
		reportAdd(rec, Change{Kind: ChangeInlineThinkingSplit})
	}
	if out == nil {
		return msgs
	}
	return out
}

// thinkTagsFor resolves the inline reasoning markers for a model, falling back
// to the conventional think tags when the capability carries none.
func thinkTagsFor(caps Capabilities) (open, close string) {
	if caps.ThinkOpen != "" && caps.ThinkClose != "" {
		return caps.ThinkOpen, caps.ThinkClose
	}
	return ThinkOpenTag, ThinkCloseTag
}

// hasThinkMarker reports whether any text block carries an inline marker.
func hasThinkMarker(content BlockList, open, close string) bool {
	return slices.ContainsFunc(content, func(b Block) bool {
		tb, ok := b.(TextBlock)
		return ok && (strings.Contains(tb.Text, open) || strings.Contains(tb.Text, close))
	})
}

// splitThinkText splits one text at its reasoning markers into thinking and
// text blocks in order; a close tag with no open starts the region at the
// previous boundary. field rides the recovered thinking block.
func splitThinkText(text, open, close, field string) BlockList {
	type region struct {
		thinking bool
		text     string
	}
	var regions []region
	var inside bool
	for text != "" {
		// whichever marker occurs first; neither present reports the open tag at -1
		tag, at := open, strings.Index(text, open)
		if j := strings.Index(text, close); j >= 0 && (at < 0 || j < at) {
			tag, at = close, j
		}
		if at < 0 {
			regions = append(regions, region{inside, text})
			break
		}
		if head := text[:at]; head != "" {
			// a close with no open opens the region implicitly
			regions = append(regions, region{inside || tag == close, head})
		}
		inside = tag == open
		text = text[at+len(tag):]
	}

	out := make(BlockList, 0, len(regions))
	for _, r := range regions {
		if r.thinking {
			out = append(out, ThinkingBlock{Text: r.text, Field: field})
		} else {
			out = append(out, TextBlock{Text: r.text})
		}
	}
	return out
}

// downgradeImages replaces image blocks with a placeholder when the model does
// not accept them, collapsing runs; every role gets the same placeholder.
func downgradeImages(msgs []Message, caps Capabilities, rec *Report) []Message {
	if caps.Images || !hasImageBlock(msgs) {
		return msgs
	}
	var out []Message // nil while every message passes through untouched
	// fork copies the messages already passed through on the first change, so a
	// clean pass returns the caller's slice and a dirty one owns its output
	fork := func(i int) {
		if out == nil {
			out = slices.Clone(msgs[:i])
		}
	}
	for i, m := range msgs {
		var content BlockList // rebuilt blocks once a change lands in this message
		for j, b := range m.Content {
			switch v := b.(type) {
			case ImageBlock:
				content = takeBlocks(content, m.Content, j)
				content = appendPlaceholder(content, imageOmitted)
				reportAdd(rec, Change{Kind: ChangeImageDowngraded, Text: imageOmitted})
			case ToolResultBlock:
				if HasImage(v.Content) {
					content = takeBlocks(content, m.Content, j)
					v.Content = downgradeBlocks(v.Content, toolImageOmitted, rec)
					content = append(content, v)
				} else {
					content = keepBlock(content, v)
				}
			default:
				content = keepBlock(content, b)
			}
		}
		if content == nil {
			if out != nil {
				out = append(out, m) // untouched message shares the input's array
			}
			continue
		}
		fork(i)
		out = append(out, withContent(m, content))
	}
	// every image found above rebuilds its message, so out is never nil here
	return out
}

func hasImageBlock(msgs []Message) bool {
	return slices.ContainsFunc(msgs, func(m Message) bool { return slices.ContainsFunc(m.Content, blockHasImage) })
}

// blockHasImage reports whether a block is an image or carries one in its content.
func blockHasImage(b Block) bool {
	switch v := b.(type) {
	case ImageBlock:
		return true
	case ToolResultBlock:
		return HasImage(v.Content)
	default:
		return false
	}
}

// downgradeBlocks maps each image to a placeholder text block, collapsing runs.
func downgradeBlocks(blocks BlockList, placeholder string, rec *Report) BlockList {
	out := make(BlockList, 0, len(blocks))
	for _, b := range blocks {
		if _, ok := b.(ImageBlock); ok {
			out = appendPlaceholder(out, placeholder)
			reportAdd(rec, Change{Kind: ChangeImageDowngraded, Text: placeholder})
			continue
		}
		out = append(out, b)
	}
	return out
}

// appendPlaceholder adds p unless the previously emitted block was already it.
func appendPlaceholder(blocks BlockList, p string) BlockList {
	if n := len(blocks); n > 0 {
		if t, ok := blocks[n-1].(TextBlock); ok && t.Text == p {
			return blocks
		}
	}
	return append(blocks, TextBlock{Text: p})
}

// splitToolResultImages moves images out of compat tool results into a following
// user message, since the tool role cannot carry them. Runs after the placeholder
// ladder so each result keeps its "(see attached image)" text; idempotent.
func splitToolResultImages(msgs []Message, caps Capabilities, rec *Report) []Message {
	if !UsesCompatBody(caps) || !caps.Images || !hasImageBlock(msgs) {
		return msgs // no image anywhere: the common path skips the per-message clones
	}
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		content := slices.Clone(m.Content)
		var images BlockList // image blocks pulled from tool results this message
		for i, b := range content {
			tr, ok := b.(ToolResultBlock)
			if !ok || !HasImage(tr.Content) {
				continue
			}
			// HasImage above guarantees at least one image, so the split allocates
			// rather than handing back views into tr.Content
			imgs, kept := bulk.SliceSplit(func(blk Block) bool {
				_, isImg := blk.(ImageBlock)
				return isImg
			}, tr.Content)
			images = append(images, imgs...)
			tr.Content = kept
			content[i] = tr
		}
		m = withContent(m, content)
		out = append(out, m)
		if len(images) > 0 {
			attach := make([]Block, 1, len(images)+1)
			attach[0] = TextBlock{Text: toolImageLead}
			// a required assistant bridge orders ahead of this message (repairTurns)
			out = append(out, Message{Role: RoleUser, Content: BlockList(append(attach, images...))})
			reportAdd(rec, Change{Kind: ChangeToolImagesInjected, Text: toolImageLead})
		}
	}
	return out
}

// thinkingAsText renders a kept thinking block as content in the model's inline
// spelling: inside its think tags when declared, bare otherwise.
func thinkingAsText(b ThinkingBlock, caps Capabilities) TextBlock {
	if caps.ThinkOpen != "" && caps.ThinkClose != "" {
		return TextBlock{Text: caps.ThinkOpen + b.Text + caps.ThinkClose}
	}
	return TextBlock{Text: b.Text}
}

// normalizeContent applies retention and cross-model degradation: thinking kept,
// text-degraded or dropped per policy against target origin, foreign signatures
// stripped, tool-call ids normalized with their results in step. Emptied
// assistant messages drop; a clean list passes through untouched.
func normalizeContent(msgs []Message, policy RetainPolicy, caps Capabilities, target Origin, rec *Report) []Message {
	policy = resolveRetention(policy, caps)
	keepFrom, lastAssistant := retentionBounds(msgs)

	var out []Message // nil while every message passes through untouched
	// fork copies the messages already passed through on the first change, so a
	// clean pass returns the caller's slice and a dirty one owns its output
	fork := func(i int) {
		if out == nil {
			out = slices.Clone(msgs[:i])
		}
	}
	rename := map[string]string{} // original foreign call id -> normalized

	for i, m := range msgs {
		if m.Role != RoleAssistant || !hasThinking(m.Content) {
			nm, changed := degradeForeignBlocks(m, caps, target, rename, rec)
			if changed {
				fork(i)
			}
			if out != nil {
				out = append(out, nm)
			}
			continue
		}

		keep := keepThinking(policy, i, keepFrom, lastAssistant)
		foreign := originForeign(m.Origin, target) // full mismatch: any model switch
		kind := callKindFor(m.Origin, target)      // endpoint vs same-endpoint for ids

		var content BlockList // rebuilt blocks once a change lands in this message
		for j, b := range m.Content {
			switch v := b.(type) {
			case ThinkingBlock:
				if !keep || foreign && (v.Redacted != "" || strings.TrimSpace(v.Text) == "") {
					content = takeBlocks(content, m.Content, j)
					// dropped by policy, or an un-replayable foreign token
					reason := reasonRetention
					if keep {
						reason = reasonForeignOrigin
					}
					reportAdd(rec, Change{Kind: ChangeThinkingDropped, Reason: reason})
					continue
				}
				if foreign {
					// a foreign reasoning block degrades to visible text so the turn survives;
					// a tag-parsing model needs its own tags or it reads the reasoning as answer
					content = takeBlocks(content, m.Content, j)
					if caps.RequiresThinkingAsText {
						content = append(content, thinkingAsText(v, caps))
					} else {
						content = append(content, TextBlock{Text: v.Text})
					}
					reportAdd(rec, Change{Kind: ChangeThinkingDegraded, Reason: reasonForeignOrigin})
					continue
				}
				switch {
				case caps.RequiresThinkingAsText:
					if strings.TrimSpace(v.Text) != "" {
						content = takeBlocks(content, m.Content, j)
						content = append(content, thinkingAsText(v, caps))
						reportAdd(rec, Change{Kind: ChangeThinkingAsText})
					} else if replayable(v, caps) && (v.Signature != "" || v.Redacted != "") {
						content = keepBlock(content, v)
					} else {
						content = takeBlocks(content, m.Content, j) // nothing to send back
						reportAdd(rec, Change{Kind: ChangeThinkingDropped, Reason: reasonEmpty})
					}
				case !replayable(v, caps):
					content = takeBlocks(content, m.Content, j) // dropped: no token this provider accepts
					reportAdd(rec, Change{Kind: ChangeThinkingDropped, Reason: reasonNoReplayToken})
				default:
					if strings.TrimSpace(v.Text) == "" && v.Signature == "" && v.Redacted == "" &&
						v.ItemID == "" && len(v.Item) == 0 && len(v.ReasoningDetails) == 0 {
						content = takeBlocks(content, m.Content, j)
						reportAdd(rec, Change{Kind: ChangeThinkingDropped, Reason: reasonEmpty})
						continue // nothing to replay at all
					}
					content = keepBlock(content, v)
				}
			case TextBlock:
				if foreign && v.Signature != "" {
					v.Signature = ""
					content = takeBlocks(content, m.Content, j)
					content = append(content, v)
					reportAdd(rec, Change{Kind: ChangeSignatureStripped})
					continue
				}
				content = keepBlock(content, v)
			case ToolCallBlock:
				if kind != callSameEndpoint {
					nid := normalizeCallID(v.ID, caps, target.Provider, kind)
					if nid != v.ID {
						rename[v.ID] = nid
						v.ID = nid
						content = takeBlocks(content, m.Content, j)
						content = append(content, v)
						reportAdd(rec, Change{Kind: ChangeCallIDNormalized, CallID: nid, Reason: reasonDialect})
						continue
					}
				}
				content = keepBlock(content, v)
			case ToolResultBlock:
				nv, ch := ladderResult(v, rename, rec)
				if !ch {
					content = keepBlock(content, v)
					continue
				}
				content = takeBlocks(content, m.Content, j)
				content = append(content, nv)
			default:
				content = keepBlock(content, b)
			}
		}

		if content == nil {
			if out != nil {
				out = append(out, m) // untouched message shares the input's array
			}
			continue
		}
		fork(i)
		if len(content) > 0 {
			out = append(out, withContent(m, content))
		} else {
			reportAdd(rec, Change{Kind: ChangeMessageDropped, Reason: reasonEmptiedByStrip})
		}
	}

	if out == nil {
		return msgs
	}
	return out
}

// degradeForeignBlocks strips text signatures and normalizes tool-call ids on a
// foreign message, recording rewrites in rename so its results follow; a
// same-origin message keeps its blocks. changed reports whether anything was
// rewritten.
func degradeForeignBlocks(m Message, caps Capabilities, target Origin, rename map[string]string, rec *Report) (Message, bool) {
	if !originForeign(m.Origin, target) {
		return applyLadderToResults(m, rename, rec)
	}
	kind := callKindFor(m.Origin, target)

	var content BlockList // rebuilt blocks once a change lands
	for i, b := range m.Content {
		switch v := b.(type) {
		case TextBlock:
			if v.Signature == "" {
				content = keepBlock(content, b)
				continue
			}
			v.Signature = ""
			content = takeBlocks(content, m.Content, i)
			content = append(content, v)
			reportAdd(rec, Change{Kind: ChangeSignatureStripped})
		case ToolCallBlock:
			nid := normalizeCallID(v.ID, caps, target.Provider, kind)
			if nid == v.ID {
				content = keepBlock(content, b)
				continue
			}
			rename[v.ID] = nid
			v.ID = nid
			content = takeBlocks(content, m.Content, i)
			content = append(content, v)
			reportAdd(rec, Change{Kind: ChangeCallIDNormalized, CallID: nid, Reason: reasonDialect})
		default:
			content = keepBlock(content, b)
		}
	}

	if content != nil {
		m = withContent(m, content)
	}
	laddered, ladderChanged := applyLadderToResults(m, rename, rec)
	return laddered, content != nil || ladderChanged
}

// ladderResult rewrites one tool result: its call id through rename, plus the
// placeholder ladder when no text survives. changed reports whether either applied.
func ladderResult(tr ToolResultBlock, rename map[string]string, rec *Report) (ToolResultBlock, bool) {
	nid := rename[tr.CallID]
	if nid == "" && trHasText(tr.Content) { // the ladder only pads when no text survives
		return tr, false
	}
	if nid != "" {
		tr.CallID = nid
		reportAdd(rec, Change{Kind: ChangeCallIDNormalized, CallID: nid, Reason: reasonDialect})
	}
	out, ph := applyPlaceholderLadder(tr)
	if ph != "" { // the ladder padded an empty or image-only result
		reportAdd(rec, Change{Kind: ChangeResultPlaceholderInjected, CallID: tr.CallID, Text: ph})
	}
	return out, true
}

// applyLadderToResults maps each result call id through rename and runs the
// placeholder ladder over every tool result. changed reports whether anything was rewritten.
func applyLadderToResults(m Message, rename map[string]string, rec *Report) (Message, bool) {
	var content BlockList // rebuilt blocks once a change lands
	for i, b := range m.Content {
		tr, ok := b.(ToolResultBlock)
		if !ok {
			content = keepBlock(content, b)
			continue
		}
		nv, ch := ladderResult(tr, rename, rec)
		if !ch {
			content = keepBlock(content, b)
			continue
		}
		content = takeBlocks(content, m.Content, i)
		content = append(content, nv)
	}
	if content == nil {
		return m, false
	}
	return withContent(m, content), true
}

// callKind classifies how an id crossed into the request: same endpoint, a model
// switch on this endpoint, or a foreign provider/dialect.
type callKind uint8

const (
	callSameEndpoint    callKind = iota // produced by the target itself
	callForeignModel                    // another model on the same endpoint
	callForeignEndpoint                 // different provider or dialect
)

// originForeign reports whether a message's provenance differs from target. Nil
// (unknown) counts as foreign.
func originForeign(o *Origin, target Origin) bool {
	return o == nil || *o != target
}

// callKindFor classifies how a message's origin crossed into the request. Nil
// (unknown) provenance names a foreign endpoint; a same-endpoint model switch is not.
func callKindFor(o *Origin, target Origin) callKind {
	switch {
	case o == nil || o.Provider != target.Provider || o.Dialect != target.Dialect:
		return callForeignEndpoint
	case o.Model != target.Model:
		return callForeignModel
	default:
		return callSameEndpoint
	}
}

// applyPlaceholderLadder prepends "(see attached image)" or "(no tool output)"
// when a tool result has no text. The second return names it, empty when none.
func applyPlaceholderLadder(tr ToolResultBlock) (ToolResultBlock, string) {
	if trHasText(tr.Content) {
		return tr, ""
	}
	p := "(no tool output)"
	if HasImage(tr.Content) {
		p = "(see attached image)"
	}
	out := make([]Block, 1, len(tr.Content)+1)
	out[0] = TextBlock{Text: p}
	tr.Content = append(out, tr.Content...)
	return tr, p
}

func trHasText(content BlockList) bool {
	return slices.ContainsFunc(content, func(b Block) bool {
		t, ok := b.(TextBlock)
		return ok && strings.TrimSpace(t.Text) != ""
	})
}

// repairUserOpener leads an assistant-first history with one synthetic user turn
// when the target requires it, landing after any leading system run so the head
// stays legal where the prompt rides as a role. Only the first non-system
// message matters: the lift and fold have settled every other system message.
func repairUserOpener(msgs []Message, caps Capabilities, rec *Report) []Message {
	if !caps.RequiresUserOpener || len(msgs) == 0 {
		return msgs
	}
	head := 0
	for head < len(msgs) && msgs[head].Role == RoleSystem {
		head++
	}
	if head >= len(msgs) || msgs[head].Role == RoleUser {
		return msgs
	}
	reportAdd(rec, Change{Kind: ChangeUserOpenerInjected, Text: userOpener})
	if head == 0 {
		return bulk.SlicePrepend(Text(RoleUser, userOpener), msgs)
	}
	out := make([]Message, 0, len(msgs)+1)
	out = append(out, msgs[:head]...)
	out = append(out, Text(RoleUser, userOpener))
	return append(out, msgs[head:]...)
}

// repairUserTail closes a tool-results-only tail with one synthetic user turn,
// running last; a bridge-requiring target takes the assistant reply first.
func repairUserTail(msgs []Message, caps Capabilities, rec *Report) []Message {
	if !caps.RequiresUserTail || len(msgs) == 0 {
		return msgs
	}
	if !OnlyToolResults(msgs[len(msgs)-1].Content) {
		return msgs
	}
	out := make([]Message, 0, len(msgs)+2)
	out = append(out, msgs...)
	if caps.RequiresAssistantAfterToolResult {
		out = append(out, Text(RoleAssistant, processedTools))
		reportAdd(rec, Change{Kind: ChangeAssistantBridgeInjected, Text: processedTools})
	}
	out = append(out, Text(RoleUser, userOpener))
	reportAdd(rec, Change{Kind: ChangeUserTailInjected, Text: userOpener})
	return out
}

// flushesPending reports whether m opens a new exchange, where unanswered calls
// take their synthetic results: a live assistant turn (an errored one drops with
// its calls), or a user turn carrying more than tool results.
func flushesPending(m Message) bool {
	return (m.Role == RoleAssistant && m.Stop != StopError) ||
		(m.Role == RoleUser && !OnlyToolResults(m.Content))
}

// pullLateResults moves a turn-separated result to a results turn right after
// its call, the latest call with that id owning the results after it.
func pullLateResults(msgs []Message, rec *Report) []Message {
	boundary := make([]bool, len(msgs)) // where repairTurns flushes pending calls
	for i, m := range msgs {
		boundary[i] = flushesPending(m)
	}

	type callSite struct{ msg, block int }
	latest := map[string]callSite{} // call id -> where its latest live emission sits
	answered := map[string]struct{}{}
	pulled := map[int]BlockList{}     // call-message index -> blocks moving after it
	removed := map[int]map[int]bool{} // message index -> block indexes pulled out
	for j, m := range msgs {
		for k, b := range m.Content {
			switch v := b.(type) {
			case ToolCallBlock:
				if v.ID == "" || m.Role != RoleAssistant || !boundary[j] {
					continue
				}
				latest[v.ID] = callSite{msg: j, block: k}
				delete(answered, v.ID) // a new exchange reopens the id
			case ToolResultBlock:
				if v.CallID == "" {
					continue
				}
				if _, dup := answered[v.CallID]; dup {
					continue // an echo: repairTurns drops it where it lies
				}
				site, ok := latest[v.CallID]
				if !ok {
					continue // orphan or an errored turn's call: repairTurns drops it
				}
				answered[v.CallID] = struct{}{}
				if !crossesBoundary(boundary, site.msg, j) {
					continue // adjacent answer already pairs on the wire
				}
				if pulled[site.msg] == nil {
					pulled[site.msg] = BlockList{}
				}
				pulled[site.msg] = append(pulled[site.msg], v)
				if removed[j] == nil {
					removed[j] = map[int]bool{}
				}
				removed[j][k] = true
				reportAdd(rec, Change{Kind: ChangeToolResultMoved, CallID: v.CallID})
			}
		}
	}
	if len(pulled) == 0 {
		return msgs
	}
	// ride in call order, matching the results turns the loop itself emits
	for _, blocks := range pulled {
		slices.SortStableFunc(blocks, func(a, b Block) int {
			return latest[a.(ToolResultBlock).CallID].block - latest[b.(ToolResultBlock).CallID].block
		})
	}

	out := make([]Message, 0, len(msgs)+len(pulled))
	for i, m := range msgs {
		if rm := removed[i]; len(rm) > 0 {
			content := make(BlockList, 0, len(m.Content)-len(rm))
			for k, b := range m.Content {
				if !rm[k] {
					content = append(content, b)
				}
			}
			if len(content) > 0 {
				out = append(out, withContent(m, content))
			} else {
				reportAdd(rec, Change{Kind: ChangeMessageDropped, Reason: reasonEmptiedByRepair})
			}
		} else {
			out = append(out, m)
		}
		if blocks, ok := pulled[i]; ok {
			out = append(out, Message{Role: RoleUser, Content: blocks})
		}
	}
	return out
}

// crossesBoundary reports a boundary between call i and result j, j included.
func crossesBoundary(boundary []bool, i, j int) bool {
	return slices.Contains(boundary[i+1:j+1], true)
}

// repairTurns enforces request well-formedness: errored assistant turns drop
// with their results, unanswered calls get a synthetic error result, empty ids
// and same-batch duplicate ids drop, a result naming no earlier call drops, and
// an id a later exchange reuses is renamed so both ship. A clean list passes
// through untouched.
func repairTurns(msgs []Message, caps Capabilities, rec *Report) []Message {
	var out []Message // nil while every message passes through untouched
	// fork copies the messages already passed through on the first change, so a
	// clean pass returns the caller's slice and a dirty one owns its output
	fork := func(i int) {
		if out == nil {
			out = slices.Clone(msgs[:i])
		}
	}

	skippedCalls := map[string]struct{}{}
	pending := map[string]ToolCallBlock{}
	seenCalls := map[string]struct{}{} // every call id already emitted, answered or not
	answered := map[string]struct{}{}  // every call id a result already answered
	renamed := map[string]string{}     // reused id -> the id its latest exchange ships under
	var order []string
	var lastWasResults bool // whether the last emitted message was tool-results-only

	flushPending := func(i int) {
		if len(order) == 0 {
			return
		}
		content := make(BlockList, 0, len(order))
		for _, id := range order {
			c, ok := pending[id]
			if !ok {
				continue // already answered by a real result in this batch
			}
			delete(pending, id)
			answered[id] = struct{}{} // the synthetic answer owns the id: a later result is an echo
			content = append(content, ToolResultBlock{
				CallID: c.ID, ToolName: c.Name, IsError: true,
				Content: BlockList{TextBlock{Text: noResult}},
			})
			reportAdd(rec, Change{Kind: ChangeToolReplyInjected, CallID: c.ID, Text: noResult})
		}
		order = nil
		if len(content) > 0 {
			fork(i)
			out = append(out, Message{Role: RoleUser, Content: content})
			lastWasResults = true // the synthesized results turn still needs a bridge
		}
	}

	for i, m := range msgs {
		if m.Role == RoleAssistant && m.Stop == StopError {
			for _, b := range m.Content {
				if tc, ok := b.(ToolCallBlock); ok && tc.ID != "" {
					skippedCalls[tc.ID] = struct{}{}
				}
			}
			fork(i) // the errored turn is dropped wholesale
			reportAdd(rec, Change{Kind: ChangeMessageDropped, Reason: reasonStopError})
			continue
		}

		// a new exchange flushes any still-unanswered prior calls first
		if flushesPending(m) {
			flushPending(i)
		}

		// some providers need an assistant reply between tool results and the next
		// real user turn; a results-only turn joins the batch's tool messages
		// instead, since a call-less assistant between two tool messages is rejected
		if caps.RequiresAssistantAfterToolResult && lastWasResults &&
			m.Role == RoleUser && !OnlyToolResults(m.Content) {
			fork(i)
			out = append(out, Text(RoleAssistant, processedTools))
			reportAdd(rec, Change{Kind: ChangeAssistantBridgeInjected, Text: processedTools})
		}

		var content BlockList // rebuilt blocks once a change lands in this message
		for j, b := range m.Content {
			if tr, ok := b.(ToolResultBlock); ok {
				if tr.CallID == "" {
					content = takeBlocks(content, m.Content, j)
					reportAdd(rec, Change{Kind: ChangeToolResultDropped, Reason: reasonEmptyID})
					continue // unpairable, dropped rather than sent dangling
				}
				if _, skip := skippedCalls[tr.CallID]; skip {
					content = takeBlocks(content, m.Content, j)
					reportAdd(rec, Change{Kind: ChangeToolResultDropped, CallID: tr.CallID,
						Reason: reasonCallErrored})
					continue // result of a skipped (errored) call
				}
				if nid := renamed[tr.CallID]; nid != "" {
					tr.CallID = nid // a reused exchange reads under its renamed id
					content = takeBlocks(content, m.Content, j)
					reportAdd(rec, Change{Kind: ChangeCallIDNormalized, CallID: nid, Reason: reasonReused})
				}
				if _, seen := seenCalls[tr.CallID]; !seen {
					content = takeBlocks(content, m.Content, j)
					reportAdd(rec, Change{Kind: ChangeToolResultDropped, CallID: tr.CallID,
						Reason: reasonNoCall})
					continue // no call in this request answers it, dropped rather than sent dangling
				}
				if _, dup := answered[tr.CallID]; dup {
					content = takeBlocks(content, m.Content, j)
					reportAdd(rec, Change{Kind: ChangeToolResultDropped, CallID: tr.CallID,
						Reason: reasonAlreadyAnswered})
					continue // echo of an already-answered duplicate call
				}
				if c, inTurn := pending[tr.CallID]; inTurn {
					delete(pending, tr.CallID)
					answered[tr.CallID] = struct{}{}
					if tr.ToolName == "" && c.Name != "" {
						tr.ToolName = c.Name
						content = takeBlocks(content, m.Content, j)
						reportAdd(rec, Change{Kind: ChangeToolNameBackfilled, CallID: tr.CallID})
					}
				}
				content = keepBlock(content, tr)
				continue
			}
			if tc, ok := b.(ToolCallBlock); ok {
				if tc.ID == "" {
					content = takeBlocks(content, m.Content, j)
					reportAdd(rec, Change{Kind: ChangeToolCallDropped, Reason: reasonEmptyID})
					continue // unanswerable, dropped rather than sent dangling
				}
				// a live call re-owning the id frees an earlier errored turn's skip
				delete(skippedCalls, tc.ID)
				if _, dup := seenCalls[tc.ID]; dup {
					if _, open := pending[tc.ID]; open {
						content = takeBlocks(content, m.Content, j)
						reportAdd(rec, Change{Kind: ChangeToolCallDropped, CallID: tc.ID,
							Reason: reasonDuplicateBatch})
						continue // same batch: two calls cannot pair under one id, first stands
					}
					// a later exchange reusing an id an earlier one spent: rename so
					// both round trips ship, the first keeps the original
					nid := uniqueCallID(tc.ID, seenCalls)
					renamed[tc.ID] = nid
					tc.ID = nid
					content = takeBlocks(content, m.Content, j)
					reportAdd(rec, Change{Kind: ChangeCallIDNormalized, CallID: nid, Reason: reasonReused})
				}
				seenCalls[tc.ID] = struct{}{}
				pending[tc.ID] = tc
				order = append(order, tc.ID)
				content = keepBlock(content, tc)
				continue
			}
			content = keepBlock(content, b)
		}

		if content == nil && len(m.Content) == 0 {
			fork(i)
			reportAdd(rec, Change{Kind: ChangeMessageDropped, Reason: reasonNoContent})
			continue // a message with nothing to send drops, as today
		}
		if content == nil {
			if out != nil {
				out = append(out, m) // untouched message shares the input's array
			}
			lastWasResults = m.Role == RoleUser && OnlyToolResults(m.Content)
			continue
		}
		fork(i)
		if len(content) == 0 {
			reportAdd(rec, Change{Kind: ChangeMessageDropped, Reason: reasonEmptiedByRepair})
			continue // a message emptied by skipped results is dropped
		}
		lastWasResults = m.Role == RoleUser && OnlyToolResults(content)
		// the rebuilt turn carries every field, Origin included: it must read
		// exactly like the message it replaces, so the next pass classifies its
		// call ids the same way
		out = append(out, withContent(m, content))
	}

	flushPending(len(msgs))
	if out == nil {
		return msgs
	}
	return out
}

// RepairToolInputs returns m with every empty or invalid tool-call input replaced
// by {}, so the message marshals for storage and the wire alike.
func RepairToolInputs(m Message) Message {
	repaired, _ := repairCallInputs(m, nil)
	return repaired
}

// repairToolInputs runs the input repair over a list, cloning lazily so the
// clean path shares the caller's backing arrays.
func repairToolInputs(msgs []Message, rec *Report) []Message {
	var out []Message
	for i, m := range msgs {
		r, changed := repairCallInputs(m, rec)
		if !changed {
			continue
		}
		if out == nil {
			out = slices.Clone(msgs)
		}
		out[i] = r
	}
	if out == nil {
		return msgs
	}
	return out
}

// repairCallInputs substitutes {} for each invalid input, reporting whether any
// block changed. Content clones lazily, only when a change lands.
func repairCallInputs(m Message, rec *Report) (Message, bool) {
	var content BlockList
	for i, b := range m.Content {
		tc, ok := b.(ToolCallBlock)
		if !ok || json.Valid(tc.Input) { // invalid covers nil and empty too
			continue
		}
		if content == nil {
			content = slices.Clone(m.Content)
		}
		tc.Input = json.RawMessage("{}")
		content[i] = tc
		reportAdd(rec, Change{Kind: ChangeArgsRepaired, CallID: tc.ID, Reason: reasonInvalidJSON})
	}
	if content == nil {
		return m, false
	}
	return withContent(m, content), true
}

// synthCallIDPrefix leads every id synthesized for an absent tool-call id, so
// repairs stay recognizable in transcripts and request logs.
const synthCallIDPrefix = "synth_"

// RepairToolCallIDs returns m with every tool-call id that is empty, repeated in
// m, or already used by history rewritten to a unique one, and reports whether
// any changed. History is every message the session holds, so a rewritten id
// cannot collide with the transcript either.
func RepairToolCallIDs(m Message, history []Message) (Message, bool) {
	// ids history already spent, joined by each first occurrence in m
	taken := usedCallIDs(history)
	var content BlockList
	for i, b := range m.Content {
		tc, ok := b.(ToolCallBlock)
		if !ok {
			continue
		}
		if tc.ID != "" {
			if _, used := taken[tc.ID]; !used {
				taken[tc.ID] = struct{}{} // first occurrence stands
				continue
			}
		}
		if content == nil {
			content = slices.Clone(m.Content)
		}
		if tc.ID == "" {
			tc.ID = synthCallID(tc, i, taken) // absent id: nothing to keep, hash-name it
		} else {
			// repeated in m or reused from history: keep the id recognizable
			tc.ID = uniqueCallID(tc.ID, taken)
		}
		taken[tc.ID] = struct{}{}
		content[i] = tc
	}
	if content == nil {
		return m, false
	}
	m.Content = content
	return m, true
}

// usedCallIDs returns every tool-call id and result call id msgs holds.
func usedCallIDs(msgs []Message) map[string]struct{} {
	set := make(map[string]struct{})
	for _, m := range msgs {
		for _, b := range m.Content {
			switch v := b.(type) {
			case ToolCallBlock:
				if v.ID != "" {
					set[v.ID] = struct{}{}
				}
			case ToolResultBlock:
				if v.CallID != "" {
					set[v.CallID] = struct{}{}
				}
			}
		}
	}
	return set
}

// synthCallID returns an id for the call at index i that no entry of taken holds;
// invalid input hashes as {}, matching the persisted form.
func synthCallID(tc ToolCallBlock, i int, taken map[string]struct{}) string {
	input := tc.Input
	if !json.Valid(input) {
		input = json.RawMessage("{}")
	}
	base := synthCallIDPrefix + shortHash(tc.Name+"\x00"+string(input)+"\x00"+strconv.Itoa(i))
	return uniqueCallID(base, taken)
}

// uniqueCallID returns base, or base with the first free _N suffix, so a
// rewritten id never collides with one taken already holds.
func uniqueCallID(base string, taken map[string]struct{}) string {
	id := base
	for n := 2; ; n++ {
		if _, ok := taken[id]; !ok {
			return id
		}
		id = base + "_" + strconv.Itoa(n)
	}
}

// normalizeCallID returns id in the form target dialect accepts. kind marks how far the source
// crossed: a same-endpoint model switch drops an fc_ item, while a foreign endpoint hashes it.
func normalizeCallID(id string, caps Capabilities, provider string, kind callKind) string {
	switch caps.Dialect {
	case DialectAnthropic:
		return CutUTF8(sanitizeID(id), 64)
	case DialectOpenAIResponses:
		return responsesCallID(id, kind)
	case DialectMistralConversations:
		return MistralCallID(id)
	default: // chat-completions
		if callID, itemID, ok := strings.Cut(id, "|"); ok {
			nid := sanitizeID(callID + "_" + itemID)
			if len(nid) <= 40 {
				return nid
			}
			return CutUTF8(sanitizeID(callID), 31) + "_" + shortHash(id)[:8]
		}
		// openai caps a bare tool_call_id, while other providers accept longer ids verbatim
		if provider == providerOpenAI && len(id) > maxCompatCallID {
			return CutUTF8(sanitizeID(id), maxCompatCallID)
		}
		return id
	}
}

// responsesCallID normalizes a piped Responses call id for the dialect.
func responsesCallID(id string, kind callKind) string {
	callID, itemID, ok := strings.Cut(id, "|")
	if !ok {
		return normalizeIDPart(id)
	}
	switch kind {
	case callForeignEndpoint:
		// the raw unsanitized item id is what gets hashed
		return normalizeIDPart(callID) + "|fc_" + shortHash(itemID)
	default: // same endpoint, a non-fc or cross-model id is prefixed then dropped at
		// emit time, so dropping here makes the wire result identical to that shape
		if !strings.HasPrefix(itemID, "fc_") || kind == callForeignModel {
			return normalizeIDPart(callID)
		}
		item := normalizeIDPart(itemID)
		return normalizeIDPart(callID) + "|" + item
	}
}

// normalizeIDPart sanitizes an id to [a-zA-Z0-9_-], caps it at 64 and trims a
// trailing underscore.
func normalizeIDPart(id string) string {
	return strings.TrimRight(CutUTF8(sanitizeID(id), 64), "_")
}

// MistralCallID returns id in the nine-character alphanumeric form Mistral
// validates: its own alphanumerics when they fit, else a digest. Deterministic,
// so every replay rewrites alike; the mistral builder resolves collisions.
func MistralCallID(id string) string {
	alnum := mistralIDRunes(id)
	if len(alnum) == mistralCallIDLen {
		return alnum
	}
	seed := alnum
	if seed == "" {
		seed = id
	}
	digest := shortHash(seed)
	if len(digest) < mistralCallIDLen {
		digest = strings.Repeat("0", mistralCallIDLen-len(digest)) + digest
	}
	return digest[:mistralCallIDLen]
}

// mistralCallIDLen is the exact length Mistral requires of a tool call id.
const mistralCallIDLen = 9

// mistralIDRunes keeps only the ASCII letters and digits of id.
func mistralIDRunes(id string) string {
	var b strings.Builder
	b.Grow(len(id))
	for i := 0; i < len(id); i++ {
		if c := id[i]; c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// sanitizeID maps non [a-zA-Z0-9_-] runes to an underscore.
func sanitizeID(id string) string {
	if strings.IndexFunc(id, func(r rune) bool { return !isAllowedIDRune(r) }) < 0 {
		return id // already wire-safe: the common case
	}
	var b strings.Builder
	b.Grow(len(id))
	for _, r := range id {
		if isAllowedIDRune(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func isAllowedIDRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' ||
		r >= '0' && r <= '9' || r == '-' || r == '_'
}

// shortHash returns an FNV-64a base36 digest of s, for ids that must be bounded and stable within
// ajent. Only determinism matters here, and the exact hash function is free to change.
func shortHash(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return strconv.FormatUint(h.Sum64(), 36)
}
