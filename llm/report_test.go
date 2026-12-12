package llm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reportAnthropic is a reasoning anthropic model, for lift and retention cases.
var reportAnthropic = Model{Provider: "p", ID: "m1",
	Caps: Capabilities{Dialect: DialectAnthropic, Reasoning: true}}

// reportCompat is a chat-completions reasoning model whose thinking replays via
// its reasoning field.
var reportCompat = Model{Provider: "p", ID: "m1",
	Caps: Capabilities{Dialect: DialectOpenAICompletions, Reasoning: true,
		ReasoningField: FieldReasoningContent}}

// stamped returns msgs with every assistant message stamped as same-model, so
// a test exercises exactly one pass behavior.
func stamped(m Model, msgs []Message) []Message {
	return StampOrigin(msgs, m)
}

// wantChange is the expectation for one recorded change. reasonSub asserts at
// most a substring: Reason strings are display-only and may change.
type wantChange struct {
	kind      ChangeKind
	callID    string
	text      string
	reasonSub string
}

func assertChanges(t *testing.T, got []Change, want []wantChange) {
	t.Helper()

	require.Len(t, got, len(want))
	for i, w := range want {
		assert.Equal(t, w.kind, got[i].Kind)
		assert.Equal(t, w.callID, got[i].CallID)
		assert.Equal(t, w.text, got[i].Text)
		if w.reasonSub != "" {
			assert.Contains(t, got[i].Reason, w.reasonSub)
		}
	}
}

func TestPrepareWithReportKinds(t *testing.T) {
	t.Parallel()

	img := ImageBlock{MediaType: "image/png", Data: []byte{1}}
	longID := strings.Repeat("a", 50)

	tests := []struct {
		name  string
		model Model
		msgs  []Message
		want  []wantChange
	}{
		{"system_lifted", reportAnthropic,
			[]Message{{Role: RoleSystem, Content: BlockList{TextBlock{Text: "sys"}}},
				Text(RoleUser, "hi")},
			[]wantChange{{kind: ChangeSystemLifted}}},
		{"image_downgraded", Model{Provider: "p", ID: "m1"},
			[]Message{{Role: RoleUser, Content: BlockList{TextBlock{Text: "look"}, img}}},
			[]wantChange{{kind: ChangeImageDowngraded, text: imageOmitted}}},
		{"inline_thinking_split", reportCompat,
			stamped(reportCompat, []Message{{Role: RoleAssistant,
				Content: BlockList{TextBlock{Text: ThinkOpenTag + "ponder" + ThinkCloseTag + "answer"}}}}),
			[]wantChange{{kind: ChangeInlineThinkingSplit}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{Model: tc.model, Messages: tc.msgs,
				Reasoning: ReasoningConfig{Retain: RetainWholeTurn}}
			_, report := PrepareWithReport(req)
			assertChanges(t, report.Changes, tc.want)
		})
	}

	t.Run("thinking_dropped_retention", func(t *testing.T) {
		msgs := stamped(reportCompat, []Message{{Role: RoleAssistant,
			Content: BlockList{ThinkingBlock{Text: "hmm"}, TextBlock{Text: "answer"}}}})
		_, report := PrepareWithReport(Request{Model: reportCompat, Messages: msgs,
			Reasoning: ReasoningConfig{Retain: RetainNone}})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeThinkingDropped, reasonSub: "policy"}})
	})

	t.Run("thinking_dropped_foreign", func(t *testing.T) {
		msgs := []Message{{Role: RoleAssistant,
			Content: BlockList{ThinkingBlock{Text: "hmm", Redacted: "r"}, TextBlock{Text: "answer"}}}}
		_, report := PrepareWithReport(Request{Model: reportAnthropic, Messages: msgs,
			Reasoning: ReasoningConfig{Retain: RetainAll}})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeThinkingDropped, reasonSub: "foreign"}})
	})

	t.Run("thinking_degraded_foreign", func(t *testing.T) {
		msgs := []Message{{Role: RoleAssistant,
			Content: BlockList{ThinkingBlock{Text: "hmm"}, TextBlock{Text: "answer"}}}}
		_, report := PrepareWithReport(Request{Model: reportAnthropic, Messages: msgs,
			Reasoning: ReasoningConfig{Retain: RetainAll}})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeThinkingDegraded, reasonSub: "foreign"}})
	})

	t.Run("signature_stripped", func(t *testing.T) {
		m := Model{Provider: "p", ID: "m1",
			Caps: Capabilities{Dialect: DialectOpenAIResponses, Reasoning: true}}
		msgs := []Message{{Role: RoleUser,
			Content: BlockList{TextBlock{Text: "hi", Signature: "sig"}}}}
		_, report := PrepareWithReport(Request{Model: m, Messages: msgs})
		assertChanges(t, report.Changes, []wantChange{{kind: ChangeSignatureStripped}})
	})

	t.Run("call_id_normalized", func(t *testing.T) {
		// an over-long id on an openai provider cuts to the compat cap, and its
		// result follows through the rename map
		m := Model{Provider: "openai", ID: "m1",
			Caps: Capabilities{Dialect: DialectOpenAICompletions}}
		msgs := []Message{
			{Role: RoleAssistant, Content: BlockList{ToolCallBlock{ID: longID, Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: longID,
				Content: BlockList{TextBlock{Text: "ok"}}}}},
		}
		want := strings.Repeat("a", maxCompatCallID)
		_, report := PrepareWithReport(Request{Model: m, Messages: msgs})
		assertChanges(t, report.Changes, []wantChange{
			{kind: ChangeCallIDNormalized, callID: want},
			{kind: ChangeCallIDNormalized, callID: want},
			{kind: ChangeToolNameBackfilled, callID: want},
		})
	})

	t.Run("args_repaired", func(t *testing.T) {
		msgs := []Message{
			{Role: RoleAssistant, Content: BlockList{
				TextBlock{Text: "calling"},
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{"pa`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1",
				Content: BlockList{TextBlock{Text: "ok"}}}}},
		}
		_, report := PrepareWithReport(Request{Model: reportAnthropic, Messages: msgs})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeArgsRepaired, callID: "c1", reasonSub: "JSON"},
				{kind: ChangeToolNameBackfilled, callID: "c1"}})
	})

	t.Run("tool_call_dropped", func(t *testing.T) {
		msgs := []Message{{Role: RoleAssistant, Content: BlockList{
			TextBlock{Text: "hi"},
			ToolCallBlock{ID: "", Name: "read", Input: json.RawMessage(`{}`)}}}}
		_, report := PrepareWithReport(Request{Model: reportAnthropic, Messages: msgs})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeToolCallDropped, reasonSub: "empty id"}})
	})

	t.Run("tool_result_dropped", func(t *testing.T) {
		msgs := []Message{{Role: RoleUser, Content: BlockList{
			TextBlock{Text: "note"},
			ToolResultBlock{CallID: "cX", Content: BlockList{TextBlock{Text: "late"}}}}}}
		_, report := PrepareWithReport(Request{Model: reportAnthropic, Messages: msgs})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeToolResultDropped, callID: "cX", reasonSub: "no call"}})
	})

	t.Run("message_dropped_stop_error", func(t *testing.T) {
		msgs := []Message{{Role: RoleAssistant, Stop: StopError,
			Content: BlockList{TextBlock{Text: "died"}}}}
		_, report := PrepareWithReport(Request{Model: reportAnthropic, Messages: msgs})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeMessageDropped, reasonSub: "stop reason error"}})
	})

	t.Run("errored_turn_drops_its_results", func(t *testing.T) {
		msgs := []Message{
			{Role: RoleAssistant, Stop: StopError,
				Content: BlockList{ToolCallBlock{ID: "c1", Name: "read",
					Input: json.RawMessage(`{}`)}}},
			{Role: RoleUser, Content: BlockList{TextBlock{Text: "note"},
				ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "late"}}}}},
		}
		_, report := PrepareWithReport(Request{Model: reportAnthropic, Messages: msgs})
		assertChanges(t, report.Changes, []wantChange{
			{kind: ChangeMessageDropped, reasonSub: "stop reason error"},
			{kind: ChangeToolResultDropped, callID: "c1", reasonSub: "call errored"},
		})
	})

	t.Run("result_placeholder_injected", func(t *testing.T) {
		msgs := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1"}}},
		}
		_, report := PrepareWithReport(Request{Model: reportAnthropic, Messages: msgs})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeResultPlaceholderInjected, callID: "c1",
				text: "(no tool output)"}, {kind: ChangeToolNameBackfilled, callID: "c1"}})
	})

	t.Run("user_opener_injected", func(t *testing.T) {
		m := Model{Provider: "p", ID: "m1",
			Caps: Capabilities{RequiresUserOpener: true}}
		msgs := []Message{{Role: RoleAssistant, Content: BlockList{TextBlock{Text: "first"}}}}
		_, report := PrepareWithReport(Request{Model: m, Messages: msgs})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeUserOpenerInjected, text: userOpener}})
	})

	t.Run("assistant_bridge_injected", func(t *testing.T) {
		m := Model{Provider: "p", ID: "m1",
			Caps: Capabilities{RequiresAssistantAfterToolResult: true}}
		msgs := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1",
				Content: BlockList{TextBlock{Text: "ok"}}}}},
			Text(RoleUser, "next"),
		}
		_, report := PrepareWithReport(Request{Model: m, Messages: msgs})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeToolNameBackfilled, callID: "c1"},
				{kind: ChangeAssistantBridgeInjected, text: processedTools}})
	})

	t.Run("tool_reply_injected", func(t *testing.T) {
		msgs := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
			Text(RoleUser, "hello"),
		}
		_, report := PrepareWithReport(Request{Model: reportAnthropic, Messages: msgs})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeToolReplyInjected, callID: "c1", text: noResult}})
	})

	t.Run("thinking_as_text", func(t *testing.T) {
		// a kept thinking block renders as inline text on a model that requires it;
		// bare when the caps declare no tags, so the next pass finds nothing to split
		m := Model{Provider: "p", ID: "m1", Caps: Capabilities{
			Dialect: DialectOpenAICompletions, Reasoning: true,
			RequiresThinkingAsText: true}}
		msgs := stamped(m, []Message{{Role: RoleAssistant,
			Content: BlockList{ThinkingBlock{Text: "hmm"}, TextBlock{Text: "answer"}}}})
		_, report := PrepareWithReport(Request{Model: m, Messages: msgs})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeThinkingAsText}})
	})

	t.Run("tool_name_backfilled", func(t *testing.T) {
		// a result missing its name pairs with its call and takes the call's name
		msgs := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1",
				Content: BlockList{TextBlock{Text: "ok"}}}}},
		}
		_, report := PrepareWithReport(Request{Model: reportAnthropic, Messages: msgs})
		assertChanges(t, report.Changes,
			[]wantChange{{kind: ChangeToolNameBackfilled, callID: "c1"}})
	})

	t.Run("tool_images_injected", func(t *testing.T) {
		m := Model{Provider: "p", ID: "m1",
			Caps: Capabilities{Dialect: DialectOpenAICompletions, Images: true}}
		msgs := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1",
				Content: BlockList{img}}}},
		}
		_, report := PrepareWithReport(Request{Model: m, Messages: msgs})
		assertChanges(t, report.Changes, []wantChange{
			{kind: ChangeResultPlaceholderInjected, callID: "c1", text: "(see attached image)"},
			{kind: ChangeToolImagesInjected, text: toolImageLead},
			{kind: ChangeToolNameBackfilled, callID: "c1"},
		})
	})
	t.Run("inline_tags_round_trip", func(t *testing.T) {
		// a model that requires thinking as text renders kept reasoning back into
		// its tags, so prepared output re-splits on every pass: the bytes are
		// idempotent while the report deterministically never settles. This is the
		// one carve-out from second-pass Empty.
		m := Model{Provider: "p", ID: "m1", Caps: Capabilities{
			Dialect: DialectOpenAICompletions, Reasoning: true,
			RequiresThinkingAsText: true, ThinkOpen: ThinkOpenTag, ThinkClose: ThinkCloseTag}}
		msgs := stamped(m, []Message{{Role: RoleAssistant,
			Content: BlockList{TextBlock{Text: ThinkOpenTag + "ponder" + ThinkCloseTag + "answer"}}}})
		req := Request{Model: m, Messages: msgs}
		prepared, first := PrepareWithReport(req)
		assertChanges(t, first.Changes, []wantChange{
			{kind: ChangeInlineThinkingSplit},
			{kind: ChangeThinkingAsText},
		})
		again, second := PrepareWithReport(prepared)
		assert.Equal(t, prepared.Messages, again.Messages) // the bytes do not move
		assert.Equal(t, first.Changes, second.Changes)     // and the report never settles
	})
}

func TestPrepareWithReportClean(t *testing.T) {
	t.Parallel()

	m := reportAnthropic

	t.Run("empty_and_output_equals_input", func(t *testing.T) {
		// a fully settled request: same-model origin on every message, the tool
		// name carried by its result, valid call inputs and nothing to repair
		origin := Origin{Provider: "p", Dialect: DialectAnthropic, Model: "m1"}
		msgs := []Message{
			{Role: RoleUser, Origin: &origin, Content: BlockList{TextBlock{Text: "hello"}}},
			{Role: RoleAssistant, Origin: &origin,
				Content: BlockList{ToolCallBlock{ID: "c1", Name: "read",
					Input: json.RawMessage(`{}`)}}},
			{Role: RoleUser, Origin: &origin,
				Content: BlockList{ToolResultBlock{CallID: "c1", ToolName: "read",
					Content: BlockList{TextBlock{Text: "ok"}}}}},
		}
		out, report := PrepareWithReport(Request{Model: m, Messages: msgs})
		require.True(t, report.Empty())
		assert.Equal(t, msgs, out.Messages)
	})

	t.Run("second_pass_reports_empty", func(t *testing.T) {
		// one dirty fixture per pass, so a change that re-fires on settled
		// output fails here instead of silently double-reporting
		dirty := map[string][]Message{
			"orphaned_call": {
				{Role: RoleAssistant, Content: BlockList{
					ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
				Text(RoleUser, "hello"),
			},
			"system_and_images": {
				{Role: RoleSystem, Content: BlockList{TextBlock{Text: "sys"}}},
				{Role: RoleUser, Content: BlockList{TextBlock{Text: "look"}, ImageBlock{
					MediaType: "image/png", Data: []byte{1}}}},
			},
			"thinking_only_assistant": stamped(m, []Message{{Role: RoleAssistant,
				Content: BlockList{ThinkingBlock{Text: "hmm"}}}}),
			"errored_turn_with_results": {
				{Role: RoleAssistant, Stop: StopError,
					Content: BlockList{
						ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
				{Role: RoleUser, Content: BlockList{
					TextBlock{Text: "note"},
					ToolResultBlock{CallID: "c1", Content: BlockList{TextBlock{Text: "late"}}}}},
			},
			"empty_tool_result": stamped(m, []Message{
				{Role: RoleAssistant, Content: BlockList{
					ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
				{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1"}}},
			}),
		}
		for name, msgs := range dirty {
			prepared := Prepare(Request{Model: m, Messages: msgs})
			_, report := PrepareWithReport(prepared)
			require.True(t, report.Empty(), name)
		}
	})

	t.Run("output_matches_prepare", func(t *testing.T) {
		dirty := []Message{
			Text(RoleSystem, "sys"),
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
			{Role: RoleUser, Content: BlockList{ToolResultBlock{CallID: "c1",
				Content: BlockList{TextBlock{Text: "ok"}}}}},
			Text(RoleUser, "hello"),
		}
		req := Request{Model: m, Messages: dirty}
		withReport, _ := PrepareWithReport(req)
		assert.Equal(t, Prepare(req), withReport)
	})

	t.Run("deterministic", func(t *testing.T) {
		dirty := []Message{
			{Role: RoleAssistant, Content: BlockList{
				ToolCallBlock{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}},
			Text(RoleUser, "hello"),
		}
		req := Request{Model: m, Messages: dirty}
		_, first := PrepareWithReport(req)
		_, second := PrepareWithReport(req)
		assert.Equal(t, first, second)
	})
}

func TestChangeKindString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kind ChangeKind
		want string
	}{
		{ChangeSystemLifted, "system_lifted"},
		{ChangeImageDowngraded, "image_downgraded"},
		{ChangeInlineThinkingSplit, "inline_thinking_split"},
		{ChangeThinkingDropped, "thinking_dropped"},
		{ChangeThinkingDegraded, "thinking_degraded"},
		{ChangeSignatureStripped, "signature_stripped"},
		{ChangeCallIDNormalized, "call_id_normalized"},
		{ChangeArgsRepaired, "args_repaired"},
		{ChangeToolCallDropped, "tool_call_dropped"},
		{ChangeToolResultDropped, "tool_result_dropped"},
		{ChangeMessageDropped, "message_dropped"},
		{ChangeResultPlaceholderInjected, "result_placeholder_injected"},
		{ChangeUserOpenerInjected, "user_opener_injected"},
		{ChangeAssistantBridgeInjected, "assistant_bridge_injected"},
		{ChangeToolReplyInjected, "tool_reply_injected"},
		{ChangeToolImagesInjected, "tool_images_injected"},
		{ChangeThinkingAsText, "thinking_as_text"},
		{ChangeToolNameBackfilled, "tool_name_backfilled"},
		{ChangeKind(0), "unknown"},
		{ChangeKind(99), "unknown"},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, tc.kind.String())
	}
}

func TestReportString(t *testing.T) {
	t.Parallel()

	t.Run("empty_fields_omitted", func(t *testing.T) {
		r := Report{Changes: []Change{
			{Kind: ChangeSystemLifted},
			{Kind: ChangeCallIDNormalized, CallID: "c1", Reason: "dialect"},
			{Kind: ChangeToolReplyInjected, CallID: "c2", Text: noResult},
		}}
		want := strings.Join([]string{
			"system_lifted",
			"call_id_normalized call=c1 reason=dialect",
			"tool_reply_injected call=c2 text=" + noResult,
		}, "\n")
		assert.Equal(t, want, r.String())
	})

	t.Run("empty_report_renders_empty", func(t *testing.T) {
		var r Report
		assert.Empty(t, r.String())
	})
}

func TestReportHasAndEmpty(t *testing.T) {
	t.Parallel()

	r := Report{Changes: []Change{{Kind: ChangeArgsRepaired, CallID: "c1"}}}
	assert.False(t, r.Empty())
	assert.True(t, r.Has(ChangeArgsRepaired))
	assert.False(t, r.Has(ChangeSystemLifted))

	var zero Report
	assert.True(t, zero.Empty())
	assert.False(t, zero.Has(ChangeArgsRepaired))
}

// A nil recorder is Prepare's fast path: reportAdd must no-op on it.
func TestReportNilAdd(t *testing.T) {
	t.Parallel()

	var rec *Report
	reportAdd(rec, Change{Kind: ChangeSystemLifted}) // must not panic
	assert.Nil(t, rec)
}
