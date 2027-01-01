package llm

import (
	"slices"
	"strings"
)

// Report describes what one Prepare pass changed. Changes are in pass order,
// and in message order within a pass. Empty means the pass found nothing to do.
type Report struct {
	Changes []Change
}

// Change is one edit Prepare made to a request. Which fields are set depends
// on Kind: CallID for a call-scoped change, Text for an injected message or
// placeholder, Reason for a short display reason.
type Change struct {
	Kind   ChangeKind
	CallID string // the call id when the change concerns one, else ""
	Text   string // synthetic text for an injected message or placeholder, else ""
	Reason string // short display reason, for logs only
}

// ChangeKind classifies one edit Prepare made.
type ChangeKind uint8

const (
	ChangeSystemLifted              ChangeKind = iota + 1
	ChangeImageDowngraded                      // an image block replaced by a text placeholder
	ChangeInlineThinkingSplit                  // inline reasoning tags split back into thinking blocks
	ChangeThinkingDropped                      // a thinking block removed
	ChangeThinkingDegraded                     // a foreign thinking block flattened to text
	ChangeSignatureStripped                    // a provider signature removed from a text block
	ChangeCallIDNormalized                     // a tool-call id rewritten for the target
	ChangeArgsRepaired                         // an invalid tool-call input replaced with {}
	ChangeToolCallDropped                      // a tool-call block removed
	ChangeToolResultDropped                    // a tool-result block removed
	ChangeMessageDropped                       // a whole message removed
	ChangeResultPlaceholderInjected            // a placeholder prepended to an empty or image-only result
	ChangeUserOpenerInjected                   // a synthetic user turn led the history
	ChangeAssistantBridgeInjected              // a synthetic assistant turn bridged results to the next user turn
	ChangeToolReplyInjected                    // a synthetic error result answered an unanswered call
	ChangeToolImagesInjected                   // tool-result images moved into a following user message
	ChangeThinkingAsText                       // kept thinking rendered back as inline text for a model requiring it
	ChangeToolNameBackfilled                   // a result missing its tool name took the call's
	ChangeUserTailInjected                     // a synthetic user turn closed a tool-results-only tail
	ChangeSystemFolded                         // a mid-conversation system message folded into the leading system prompt
	ChangeToolResultMoved                      // a tool result relocated to directly follow its call
)

var changeKindNames = enumNames[ChangeKind]{
	ChangeSystemLifted:              "system_lifted",
	ChangeImageDowngraded:           "image_downgraded",
	ChangeInlineThinkingSplit:       "inline_thinking_split",
	ChangeThinkingDropped:           "thinking_dropped",
	ChangeThinkingDegraded:          "thinking_degraded",
	ChangeSignatureStripped:         "signature_stripped",
	ChangeCallIDNormalized:          "call_id_normalized",
	ChangeArgsRepaired:              "args_repaired",
	ChangeToolCallDropped:           "tool_call_dropped",
	ChangeToolResultDropped:         "tool_result_dropped",
	ChangeMessageDropped:            "message_dropped",
	ChangeResultPlaceholderInjected: "result_placeholder_injected",
	ChangeUserOpenerInjected:        "user_opener_injected",
	ChangeAssistantBridgeInjected:   "assistant_bridge_injected",
	ChangeToolReplyInjected:         "tool_reply_injected",
	ChangeToolImagesInjected:        "tool_images_injected",
	ChangeThinkingAsText:            "thinking_as_text",
	ChangeToolNameBackfilled:        "tool_name_backfilled",
	ChangeUserTailInjected:          "user_tail_injected",
	ChangeSystemFolded:              "system_folded",
	ChangeToolResultMoved:           "tool_result_moved",
}

// Display reasons recorded on changes. For logs only, so the wording may change.
const (
	reasonRetention       = "retention policy"
	reasonForeignOrigin   = "foreign origin"
	reasonNoReplayToken   = "no replay token"
	reasonEmpty           = "empty"
	reasonDialect         = "dialect"
	reasonReused          = "reused"
	reasonInvalidJSON     = "invalid JSON"
	reasonStopError       = "stop reason error"
	reasonCallErrored     = "call errored"
	reasonEmptiedByStrip  = "emptied by stripping"
	reasonEmptiedByRepair = "emptied by repairs"
	reasonNoContent       = "no content"
	reasonEmptyID         = "empty id"
	reasonDuplicateBatch  = "duplicate in batch"
	reasonNoCall          = "no call in request"
	reasonAlreadyAnswered = "already answered"
)

// String returns the snake_case name of the kind, for logs.
func (k ChangeKind) String() string { return changeKindNames.name(k) }

// Empty reports whether the pass changed nothing.
func (r Report) Empty() bool { return len(r.Changes) == 0 }

// Has reports whether the pass made at least one change of kind.
func (r Report) Has(kind ChangeKind) bool {
	return slices.ContainsFunc(r.Changes, func(c Change) bool { return c.Kind == kind })
}

// String renders one line per change with call=, text= and reason= fields,
// for logs only.
func (r Report) String() string {
	var b strings.Builder
	for i, c := range r.Changes {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(c.Kind.String())
		if c.CallID != "" {
			b.WriteString(" call=")
			b.WriteString(c.CallID)
		}
		if c.Text != "" {
			b.WriteString(" text=")
			b.WriteString(c.Text)
		}
		if c.Reason != "" {
			b.WriteString(" reason=")
			b.WriteString(c.Reason)
		}
	}
	return b.String()
}

// reportAdd records one change when rec is set, so a nil recorder keeps
// Prepare's fast path.
func reportAdd(rec *Report, c Change) {
	if rec == nil {
		return
	}
	rec.Changes = append(rec.Changes, c)
}
