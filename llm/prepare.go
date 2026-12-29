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

// Prepare returns req with its messages normalized for the target model: a
// leading system prompt lifted into System where the dialect carries it as a
// field, later system messages folded into the leading prompt unless the model
// keeps them in place, images downgraded, leaked inline reasoning split back into
// thinking blocks, foreign reasoning degraded to text or dropped, retention applied,
// tool-call ids made legal and reused ones disambiguated, unanswered calls
// answered and results no call answers dropped, malformed tool-call inputs
// replaced with {}, assistant-first histories led by a user opener when the
// target requires one, and histories ending on tool results closed by one when
// it requires a tail. Pointer-held blocks are normalised to values, so
// everything past the pass type-switches on values alone. Every request path
// passes through it so the estimator and the wire never disagree about what is
// sent. It is idempotent, so calling it twice yields an identical request.
//
// PrepareWithReport runs the same pass beside a Report of every change made.
//
// The pass never writes through req.Messages or req.System: clean stages share
// the input's backing arrays untouched, the lift clones System rather than
// appending into it, and the origin stamp clones on first write.
//
// An assistant message with a nil Origin is unknown provenance and gets foreign
// handling: kept thinking degrades per policy, tool-call ids are normalized and
// replay signatures are dropped where the endpoint requires. A harness that
// rebuilds messages from its own persistence calls StampOrigin once per rebuild
// to keep same-model reasoning replay, since Origin never reaches the wire.
func Prepare(req Request) Request { return prepare(req, nil) }

// PrepareWithReport returns Prepare(req) beside a report of every change the
// pass made. The report is deterministic: the same input yields the same
// changes in the same order, and a settled pass reports Empty.
//
// One carve-out: on a chat-completions model that requires thinking as text and
// declares think tags, kept reasoning renders back into inline text, so
// prepared output re-splits on every pass. The bytes are idempotent; such a
// request reports ChangeInlineThinkingSplit and ChangeThinkingAsText
// deterministically each time.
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
	msgs = repairTurns(msgs, caps, rec)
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

// withContent returns m with content replaced, carrying every other field.
// The one constructor every content-rewriting pass rebuilds through, so a
// field added to Message later rides along without each pass being edited.
// Passes that build a message from nothing keep constructing literals, since
// those have no provenance to carry.
func withContent(m Message, content BlockList) Message {
	m.Content = content
	return m
}

// derefBlock returns b as a value block: a pointer-held block dereferences,
// anything else passes through. The set is sealed on value receivers, so a
// pointer satisfies Block yet vanishes from every value type-switch downstream.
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

// derefMessages normalises every block list a request carries: message
// content and the content nested in each tool result arrive value-typed.
// Messages clone only where a pointer block was found.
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

// StampOrigin returns msgs with every assistant message's Origin set from m, for
// history one model produced whole. Never writes through its input. Call once
// per rebuild from persistence, before the messages reach Prepare.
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

// liftSystem moves the leading run of RoleSystem messages' blocks into System
// on a dialect that carries the system prompt as a top level field rather than
// a role, in list order after the blocks already there. System grows by
// clone, never by appending into the caller's array. A second pass finds
// nothing to lift.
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

// foldSystem merges every system message past the head into the leading system
// prompt on a model without supportsMidConvoSystemMessages: into the last leading
// system message when one leads, since every builder emits System before the
// messages, otherwise into System itself. A second pass finds nothing to fold.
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

// takeBlocks returns the list a rewrite of src at slot j appends into: an
// existing rebuild passes through, otherwise everything before j is cloned so
// later writes never land in shared memory.
func takeBlocks(content, src BlockList, j int) BlockList {
	if content != nil {
		return content
	}
	out := make(BlockList, 0, len(src))
	return append(out, src[:j]...)
}

// keepBlock appends b once a rebuild is underway; before that the input slice
// already holds it verbatim, so an unchanged message keeps sharing its array.
func keepBlock(content BlockList, b Block) BlockList {
	if content == nil {
		return nil
	}
	return append(content, b)
}

// splitInlineThinking moves reasoning that leaked into an assistant text block
// back out into thinking blocks for chat-completions models emitting tags on
// the content channel. One stray tag makes template-rendering servers re-emit
// the message every later turn, multiplying the prompt past what the estimator
// counted. The transcript stays verbatim, only the request copy is restructured.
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

// splitThinkText splits one text at its reasoning markers, returning the
// regions as thinking and text blocks in order. A close tag with no opening tag
// opens the region at the previous boundary, which is how a reasoning tail that
// leaked into the text channel reads: the opening tag sits further back, before
// reasoning already recorded as its own block. field rides the recovered block
// so providers that replay thinking send it back on the right channel.
func splitThinkText(text, open, close, field string) BlockList {
	type region struct {
		thinking bool
		text     string
	}
	var regions []region
	var inside bool
	for text != "" {
		tag, at := nextThinkTag(text, open, close)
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

// nextThinkTag finds whichever marker occurs first, returning it and its offset.
// Neither present reports the open tag at -1.
func nextThinkTag(text, open, close string) (string, int) {
	tag, at := open, strings.Index(text, open)
	if j := strings.Index(text, close); j >= 0 && (at < 0 || j < at) {
		tag, at = close, j
	}
	return tag, at
}

// downgradeImages replaces image blocks with a placeholder when the model does
// not accept them, collapsing consecutive placeholders to one. Every role gets
// the same placeholder, so a resumed assistant image never fails the request.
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
// user message, since chat-completions cannot carry them inside the tool role. It
// gates on usesCompatBody so a responses model riding the compat fallback splits
// too. It runs after the placeholder ladder so each result keeps its "(see attached
// image)" text, and is idempotent: the second pass finds no images left in any result.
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

// thinkingAsText renders a kept thinking block as content in the target
// model's inline spelling: inside its think tags when it declares them, bare
// otherwise. splitInlineThinking already cut the block apart on those same
// tags, so this is the round trip back to what the model emitted.
func thinkingAsText(b ThinkingBlock, caps Capabilities) TextBlock {
	if caps.ThinkOpen != "" && caps.ThinkClose != "" {
		return TextBlock{Text: caps.ThinkOpen + b.Text + caps.ThinkClose}
	}
	return TextBlock{Text: b.Text}
}

// normalizeContent merges retention with cross-model degradation: thinking kept,
// degraded to text or dropped per the resolved policy against target origin,
// foreign text signatures stripped, tool-call ids normalized for the target.
//
// Call ids rewrite consistently across one request, keeping every result
// attached to its call. Assistant messages emptied by the pass are dropped. A
// list needing none of that passes through untouched.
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
// foreign message, recording rewrites in rename so its results follow. A
// same-origin message keeps its blocks. Both paths route every result through
// applyLadderToResults, which owns call id mapping and the placeholder ladder.
// Content clones only when a change lands; changed reports whether anything was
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

// ladderResult rewrites one tool result for the target: its call id through
// rename and the placeholder ladder when no text survives. changed reports
// whether either applied; each edit records independently.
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

// applyLadderToResults maps each result call id through the rename map and runs
// the placeholder ladder over every tool result. Content clones only when a
// change lands; changed reports whether anything was rewritten.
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

// endpointForeign reports whether the producing endpoint itself differs: provider
// or dialect mismatch. A model switch on the same endpoint is not foreign here.
func endpointForeign(o *Origin, target Origin) bool {
	if o == nil {
		return true
	}
	return o.Provider != target.Provider || o.Dialect != target.Dialect
}

// callKindFor classifies how a message's origin crossed into the request.
func callKindFor(o *Origin, target Origin) callKind {
	switch {
	case endpointForeign(o, target):
		return callForeignEndpoint
	case o.Model != target.Model:
		return callForeignModel
	default:
		return callSameEndpoint
	}
}

// applyPlaceholderLadder prepends a placeholder when a tool result has no text:
// "(see attached image)" when an image survives, else "(no tool output)". The
// second return names the placeholder used, empty when none was.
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

// repairUserOpener leads an assistant-first history with one synthetic user
// turn when the target requires it, since qwen-class chat templates scan for a
// user query and raise when none precedes the first assistant message. Only the
// head matters: transcripts never hold system messages, the compat builders
// emit theirs as the first wire message themselves, liftSystem has already
// moved a leading one into System on the dialects that carry it as a field, and
// foldSystem has merged every later one into the leading prompt.
func repairUserOpener(msgs []Message, caps Capabilities, rec *Report) []Message {
	if !caps.RequiresUserOpener || len(msgs) == 0 || msgs[0].Role == RoleUser {
		return msgs
	}
	reportAdd(rec, Change{Kind: ChangeUserOpenerInjected, Text: userOpener})
	return bulk.SlicePrepend(Text(RoleUser, userOpener), msgs)
}

// repairUserTail closes a history that ends on tool results with one synthetic
// user turn when the target requires it, since template-rendering servers
// reject such a tail with "No user query found in messages". It runs last,
// after every pass that can move the tail: orphan repair synthesizes result
// turns and the image split creates a trailing user message carrying images,
// whose text lead is a tail that must not be nudged. Idempotent, because the
// appended turn is text.
func repairUserTail(msgs []Message, caps Capabilities, rec *Report) []Message {
	if !caps.RequiresUserTail || len(msgs) == 0 {
		return msgs
	}
	if !OnlyToolResults(msgs[len(msgs)-1].Content) {
		return msgs
	}
	out := make([]Message, 0, len(msgs)+1)
	out = append(out, msgs...)
	out = append(out, Text(RoleUser, userOpener))
	reportAdd(rec, Change{Kind: ChangeUserTailInjected, Text: userOpener})
	return out
}

// repairTurns enforces request well-formedness: errored assistant turns are
// skipped along with their tool results (their results would be an unmatched
// tool_result Anthropic rejects), aborted ones stay because the abort path fills
// every pending call, and unanswered calls receive a synthetic error result.
// Empty ids drop and two calls sharing one id inside a batch keep only the
// first, the only shapes that still cannot pair. A result whose id names no
// call emitted earlier in the request drops too: every dialect rejects it, so
// history surgery that dropped a turn but kept its results must not reach the
// wire. An id a later exchange reuses is renamed instead: distinct round trips
// are distinct history, and both ship. A list needing none of those repairs
// passes through untouched. The id maps stay eager: building them is the scan
// that detects a needed repair.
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

		// a new turn boundary flushes any still-unanswered prior calls first
		if m.Role == RoleAssistant || (m.Role == RoleUser && !OnlyToolResults(m.Content)) {
			flushPending(i)
		}

		// some chat-completions providers need an assistant reply between a tool-result
		// turn and the next user message. Every message recomputes whether it is one
		if caps.RequiresAssistantAfterToolResult && lastWasResults && m.Role == RoleUser {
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

// RepairToolInputs returns m with every empty or invalid tool-call input
// replaced by {}, so any message carrying one marshals for both storage and
// the wire. Malformed arguments already failed their call at the stream
// boundary, and survive only in its paired error result.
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

// RepairToolCallIDs returns m with every tool-call id that is empty, repeated
// in m, or already used by history rewritten to a unique one, and reports
// whether any id changed. History is every message the session already holds,
// so a rewritten id cannot collide with the transcript either. Only a unique
// id pairs a call with its own result on the wire.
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

// synthCallID returns an id for the tool call at index i that no entry of taken holds.
// Invalid input hashes as {}, matching the form the transcript persists, so the id
// stays derivable from stored state.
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
		return cutID(sanitizeID(id), 64)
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
			return cutID(sanitizeID(callID), 31) + "_" + shortHash(id)[:8]
		}
		// openai caps a bare tool_call_id, while other providers accept longer ids verbatim
		if provider == providerOpenAI && len(id) > maxCompatCallID {
			return cutID(sanitizeID(id), maxCompatCallID)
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
	return strings.TrimRight(cutID(sanitizeID(id), 64), "_")
}

// MistralCallID returns id in the nine-character alphanumeric form Mistral
// validates tool call ids against: the id's own alphanumerics when they already
// fit, else a digest of the whole id. Deterministic, so every replay of a turn
// rewrites its ids the same way. Two sources may land on one form, which the
// mistral builder resolves per request as it pairs calls with results.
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

// cutID cuts s to at most n bytes, dropping a partial trailing rune.
func cutID(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// utf8RuneStart reports whether the byte is a UTF-8 rune start.
func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// shortHash returns an FNV-64a base36 digest of s, for ids that must be bounded and stable within
// ajent. Only determinism matters here, and the exact hash function is free to change.
func shortHash(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return strconv.FormatUint(h.Sum64(), 36)
}
