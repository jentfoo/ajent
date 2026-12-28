package compact

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/llmtext"
	"github.com/jentfoo/ajent/pkg/session"
)

// noResolve resolves nothing: these branches record no model key, so the
// resolver is never consulted and messages stay unstamped.
var noResolve = func(string) (llm.Model, error) { return llm.Model{}, errors.New("no registry") }

// mustMsgs returns the messages ContextMessages would send for branch under cd.
func mustMsgs(t *testing.T, branch []session.Entry, cd session.CompactionData) []llm.Message {
	t.Helper()

	msgs, warns := session.ContextMessages(branch, cd, noResolve)
	require.Empty(t, warns)
	return msgs
}

// toolBranch builds n steps, each an assistant tool call plus its result, opened
// by one real user prompt. Ids are "u1", then "aN"/"rN" per step.
func toolBranch(t *testing.T, n, filler int) []session.Entry {
	t.Helper()

	branch := []session.Entry{userText("u1", "do the work")}
	for i := 1; i <= n; i++ {
		s := strconv.Itoa(i)
		branch = append(branch,
			callMsg("a"+s, "c"+s, "bash", ""),
			resultMsg("r"+s, "c"+s, "output "+s+" "+strings.Repeat("x ", filler), false))
	}
	return branch
}

func summaryRun(text string) RunPrompt {
	return func(_ context.Context, _ llm.Request) (string, error) { return text, nil }
}

func TestCompact(t *testing.T) {
	t.Parallel()

	model := llm.Model{Provider: "test", ID: "m", ContextWindow: 200000, MaxOutput: 4000}

	t.Run("folds_everything_before_the_band", func(t *testing.T) {
		branch := toolBranch(t, 8, 400)

		res, err := Compact(t.Context(), branch, model, summaryRun(sectionedGoal("the work")), Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "a7", res.FirstKeptEntryID)
		assert.Less(t, res.After, res.Before)

		msgs := mustMsgs(t, branch, session.CompactionData{
			Summary: res.Summary, FirstKeptEntryID: res.FirstKeptEntryID, Reduce: &res.Reduce,
		})
		require.Len(t, msgs, 5) // summary + two call/result pairs
		assert.Contains(t, textOf(msgs[0]), "the work")
	})

	t.Run("declines_when_the_band_is_everything", func(t *testing.T) {
		branch := toolBranch(t, 2, 20)

		res, err := Compact(t.Context(), branch, model, summaryRun(sectionedGoal("x")), Options{})
		require.NoError(t, err)
		assert.Nil(t, res)
	})

	t.Run("never_records_growth", func(t *testing.T) {
		branch := toolBranch(t, 4, 400)
		huge := strings.Repeat("summary prose ", 4000)

		res, err := Compact(t.Context(), branch, model, summaryRun(huge), Options{VerbatimTokens: 1})
		require.NoError(t, err)
		assert.Nil(t, res)
	})

	t.Run("blank_summary_is_error", func(t *testing.T) {
		branch := toolBranch(t, 8, 400)

		_, err := Compact(t.Context(), branch, model, summaryRun("   "), Options{VerbatimTokens: 1})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty summary")
	})

	t.Run("plan_is_inert", func(t *testing.T) {
		branch := toolBranch(t, 8, 400)

		res, err := Compact(t.Context(), branch, model, summaryRun(sectionedGoal("x")), Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)

		// the cut already removes everything a stub could touch, so recording one
		// would be dead weight that a later rebuild has to reason about
		assert.Empty(t, res.Reduce.Stubs)
		assert.Empty(t, res.Reduce.Drop)
		assert.False(t, res.Reduce.StripThinking)
		assert.Positive(t, res.Reduce.Stats.Summarized)
	})
}

func TestCompactVerbatimBand(t *testing.T) {
	t.Parallel()

	model := llm.Model{Provider: "test", ID: "m", ContextWindow: 200000, MaxOutput: 4000}
	run := summaryRun(sectionedGoal("work"))

	t.Run("floor_only_keeps_two_steps", func(t *testing.T) {
		branch := toolBranch(t, 10, 400)

		res, err := Compact(t.Context(), branch, model, run, Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "a9", res.FirstKeptEntryID)
	})

	t.Run("ceiling_extends_the_band", func(t *testing.T) {
		branch := toolBranch(t, 10, 400)
		one := newBranchView(branch).spanTokens(19, len(branch))

		res, err := Compact(t.Context(), branch, model, run, Options{VerbatimTokens: one * 4})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "a7", res.FirstKeptEntryID)
	})

	t.Run("oversized_floor_is_kept_verbatim", func(t *testing.T) {
		branch := toolBranch(t, 6, 500)

		res, err := Compact(t.Context(), branch, model, run, Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "a5", res.FirstKeptEntryID)
	})

	t.Run("options_override_the_defaults", func(t *testing.T) {
		branch := toolBranch(t, 10, 400)

		res, err := Compact(t.Context(), branch, model, run, Options{MinSteps: 1, VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "a10", res.FirstKeptEntryID)
	})

	t.Run("band_results_are_never_reduced", func(t *testing.T) {
		// the same output twice, the duplicate landing inside the band
		body := strings.Repeat("same bytes ", 400)
		branch := []session.Entry{userText("u1", "read it twice")}
		for i := 1; i <= 6; i++ {
			s := strconv.Itoa(i)
			branch = append(branch,
				callMsg("a"+s, "c"+s, "read", "/w/f.go"),
				resultMsg("r"+s, "c"+s, body, false))
		}

		res, err := Compact(t.Context(), branch, model, run, Options{Cwd: "/w", VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)

		msgs := mustMsgs(t, branch, session.CompactionData{
			Summary: res.Summary, FirstKeptEntryID: res.FirstKeptEntryID, Reduce: &res.Reduce,
		})
		for _, m := range msgs[1:] { // msgs[0] is the summary
			for _, b := range m.Content {
				if tr, ok := b.(llm.ToolResultBlock); ok {
					assert.Equal(t, body, llmtext.FirstBlockText(tr.Content))
				}
			}
		}
	})
}

func TestCompactMeasuresRequestRetention(t *testing.T) {
	t.Parallel()

	branch := []session.Entry{userText("u1", "start")}
	for i := 1; i <= 6; i++ {
		s := strconv.Itoa(i)
		// padded prose keeps the thinking-free context worth more than a full
		// six-section checkpoint costs, so RetainNone still measures a saving
		branch = append(branch, msg("a"+s, llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.ThinkingBlock{Text: strings.Repeat("deliberating ", 300)},
			llm.TextBlock{Text: "step " + s + " " + strings.Repeat("word ", 60)},
		}}))
	}
	model := llm.Model{Provider: "test", ID: "m", ContextWindow: 200000, MaxOutput: 4000,
		Caps: llm.Capabilities{Reasoning: true}}
	run := summaryRun(sectionedGoal("x"))

	measure := func(t *testing.T, retain llm.RetainPolicy) int {
		t.Helper()

		res, err := Compact(t.Context(), branch, model, run,
			Options{Retain: retain, VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		return res.Before
	}

	// both anchors: RetainNone still leaves a real saving, and RetainAll counts
	// the thinking rather than silently measuring a stripped request
	t.Run("retain_none_drops_thinking_before_measure", func(t *testing.T) {
		assert.Less(t, measure(t, llm.RetainNone), 2000)
	})

	t.Run("retain_all_counts_thinking_before_measure", func(t *testing.T) {
		assert.Greater(t, measure(t, llm.RetainAll), 2000)
	})
}

func TestCompactRecompaction(t *testing.T) {
	t.Parallel()

	model := llm.Model{Provider: "test", ID: "m", ContextWindow: 200000, MaxOutput: 4000}
	run := summaryRun(sectionedGoal("fresh"))

	// priorBranch is eight folded steps, a compaction keeping from "a7", then ten new steps recorded after it
	priorBranch := func(t *testing.T) []session.Entry {
		t.Helper()

		branch := toolBranch(t, 8, 400)
		branch = append(branch, compactEntry("comp", "an earlier checkpoint", "a7"))
		for i := 1; i <= 10; i++ {
			s := strconv.Itoa(i)
			branch = append(branch,
				callMsg("na"+s, "nc"+s, "bash", ""),
				resultMsg("nr"+s, "nc"+s, "new output "+strings.Repeat("y ", 400), false))
		}
		return branch
	}

	t.Run("measures_against_effective_context", func(t *testing.T) {
		branch := priorBranch(t)
		prior := session.CompactionData{Summary: "an earlier checkpoint", FirstKeptEntryID: "a7"}

		res, err := Compact(t.Context(), branch, model, run, Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)

		effective := tokensFor(branch, prior, model, llm.RetainNone, 0, noResolve)
		raw := tokensFor(branch, session.CompactionData{}, model, llm.RetainNone, 0, noResolve)
		assert.Equal(t, effective, res.Before)
		assert.Less(t, res.Before, raw)
	})

	t.Run("never_reopens_a_prior_cut", func(t *testing.T) {
		branch := priorBranch(t)
		priorCut := session.CutIndex(branch, session.CompactionData{Summary: "x", FirstKeptEntryID: "a7"})

		res, err := Compact(t.Context(), branch, model, run, Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		cut := session.CutIndex(branch, session.CompactionData{
			Summary: res.Summary, FirstKeptEntryID: res.FirstKeptEntryID,
		})
		assert.GreaterOrEqual(t, cut, priorCut)
		assert.NotEmpty(t, res.Summary)
	})

	// a corrupt prior degrades to a recompute over the raw branch with damage in Warnings
	t.Run("missing_prior_cut_recomputes", func(t *testing.T) {
		branch := toolBranch(t, 8, 400)
		branch = append(branch, compactEntry("comp", "a checkpoint", "gone"))

		res, err := Compact(t.Context(), branch, model, run, Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Len(t, res.Warnings, 1)
		assert.Contains(t, res.Warnings[0], "prior compaction's kept entry is missing")

		// the zero plan measures the raw branch, matching what a rebuild assembles
		raw := tokensFor(branch, session.CompactionData{}, model, llm.RetainNone, 0, noResolve)
		assert.Equal(t, raw, res.Before)
	})

	// a payload that decodes half-way must not leave its surviving cut bound on
	// the pass: the recompute measures the unreduced branch, as every stage already does
	t.Run("corrupt_prior_warns_and_recomputes", func(t *testing.T) {
		branch := toolBranch(t, 8, 400)
		// "before" as a string populates summary and cut, then fails on the int
		branch = append(branch, session.Entry{ID: "comp", Type: session.TypeCompaction,
			Data: []byte(`{"summary":"a checkpoint","firstKeptEntryId":"a7","before":"x"}`)})
		for i := 1; i <= 6; i++ {
			s := strconv.Itoa(i)
			branch = append(branch,
				callMsg("na"+s, "nc"+s, "bash", ""),
				resultMsg("nr"+s, "nc"+s, "new output "+strings.Repeat("y ", 400), false))
		}

		res, err := Compact(t.Context(), branch, model, run, Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Len(t, res.Warnings, 1)
		assert.Contains(t, res.Warnings[0], "invalid prior compaction entry")

		// the zero plan measures the raw branch, never the half-decoded cut
		raw := tokensFor(branch, session.CompactionData{}, model, llm.RetainNone, 0, noResolve)
		assert.Equal(t, raw, res.Before)
	})

	t.Run("declines_when_nothing_new_happened", func(t *testing.T) {
		branch := toolBranch(t, 8, 400)
		branch = append(branch, compactEntry("comp", "a checkpoint", "a7"))

		res, err := Compact(t.Context(), branch, model, run, Options{VerbatimTokens: 1})
		require.NoError(t, err)
		assert.Nil(t, res)
	})

	// the newest checkpoint is the one resolver for the merge too: damaged, the
	// summariser folds the whole unreduced span with nothing merged rather than
	// the older summary a separate backwards scan used to find
	t.Run("damaged_newest_merges_nothing", func(t *testing.T) {
		branch := toolBranch(t, 8, 400)
		branch = append(branch, compactEntry("comp", "an earlier checkpoint", "a7"))
		// "before" as a string populates summary and cut, then fails on the int
		branch = append(branch, session.Entry{ID: "comp2", Type: session.TypeCompaction,
			Data: []byte(`{"summary":"a damaged checkpoint","firstKeptEntryId":"a7","before":"x"}`)})
		for i := 1; i <= 6; i++ {
			s := strconv.Itoa(i)
			branch = append(branch,
				callMsg("na"+s, "nc"+s, "bash", ""),
				resultMsg("nr"+s, "nc"+s, "new output "+strings.Repeat("y ", 400), false))
		}

		var got llm.Request
		captured := func(_ context.Context, req llm.Request) (string, error) {
			got = req
			return sectionedGoal("folded from the root"), nil
		}
		res, err := Compact(t.Context(), branch, model, captured, Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Len(t, res.Warnings, 1)
		assert.Contains(t, res.Warnings[0], "invalid prior compaction entry")

		prompt := textOf(got.Messages[0])
		assert.NotContains(t, prompt, "<previous-summary>")
		assert.NotContains(t, prompt, "an earlier checkpoint")
		// the span starts at zero, so the oldest step reaches the summariser
		assert.Contains(t, prompt, "[User]: do the work")
		assert.Contains(t, prompt, "[Tool result]: output 1 ")

		// the zero plan measures the raw branch, the same decision
		raw := tokensFor(branch, session.CompactionData{}, model, llm.RetainNone, 0, noResolve)
		assert.Equal(t, raw, res.Before)
	})

	// a decline records nothing and carries no result, so prior damage detected on
	// the way there must fail the run instead of hiding behind "nothing to compact"
	t.Run("decline_reports_corrupt_prior", func(t *testing.T) {
		branch := toolBranch(t, 2, 20) // declines on its own: nothing worth folding
		// "before" as a string populates summary and cut, then fails on the int
		branch = append(branch, session.Entry{ID: "comp", Type: session.TypeCompaction,
			Data: []byte(`{"summary":"a checkpoint","firstKeptEntryId":"a2","before":"x"}`)})

		res, err := Compact(t.Context(), branch, model, summaryRun(sectionedGoal("x")), Options{})
		require.Error(t, err)
		assert.Nil(t, res)
		assert.Contains(t, err.Error(), "invalid prior compaction entry")
	})

	t.Run("decline_reports_missing_prior_cut", func(t *testing.T) {
		branch := toolBranch(t, 2, 20)
		branch = append(branch, compactEntry("comp", "a checkpoint", "gone"))

		res, err := Compact(t.Context(), branch, model, summaryRun(sectionedGoal("x")), Options{})
		require.Error(t, err)
		assert.Nil(t, res)
		assert.Contains(t, err.Error(), "kept entry is missing from the branch")
	})

	// the same holds after a summariser spend, where an unprofitable plan declines
	t.Run("unprofitable_run_reports_damage", func(t *testing.T) {
		branch := toolBranch(t, 4, 400)
		branch = append(branch, compactEntry("comp", "a checkpoint", "gone"))
		huge := strings.Repeat("summary prose ", 4000)

		res, err := Compact(t.Context(), branch, model, summaryRun(huge), Options{VerbatimTokens: 1})
		require.Error(t, err)
		assert.Nil(t, res)
		assert.Contains(t, err.Error(), "kept entry is missing from the branch")
	})

	t.Run("budget_carries_the_prior_checkpoint", func(t *testing.T) {
		// a recompaction model with enough headroom that the emit cap does not bind
		big := llm.Model{Provider: "test", ID: "m", ContextWindow: 200000, MaxOutput: 10000}
		branch := priorBranch(t)

		var got llm.Request
		run := func(_ context.Context, req llm.Request) (string, error) {
			got = req
			return sectionedGoal("fresh"), nil
		}
		res, err := Compact(t.Context(), branch, big, run, Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		// the prior summary must survive recompaction whole, never amputated by a
		// budget sized from the short new span alone.
		assert.GreaterOrEqual(t, got.MaxTokens, minSummaryTokens)
	})

	t.Run("normalises_summary_only_prior", func(t *testing.T) {
		branch := []session.Entry{
			userText("u0", "folded away"),
			compactEntry("comp", "a summary-only checkpoint", ""),
		}
		for i := 1; i <= 6; i++ {
			s := strconv.Itoa(i)
			branch = append(branch,
				callMsg("a"+s, "c"+s, "bash", ""),
				resultMsg("r"+s, "c"+s, "output "+strings.Repeat("z ", 400), false))
		}

		res, err := Compact(t.Context(), branch, model, run, Options{VerbatimTokens: 1})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "a5", res.FirstKeptEntryID)

		// replay the way the driver does: the new entry becomes the newest, and the
		// messages recorded between the two compactions must survive it
		cd := session.CompactionData{
			Summary: res.Summary, FirstKeptEntryID: res.FirstKeptEntryID, Reduce: &res.Reduce,
		}
		withNew := append(slices.Clone(branch), compactEntry("comp2", cd.Summary, cd.FirstKeptEntryID))
		msgs := mustMsgs(t, withNew, cd)
		require.Len(t, msgs, 5) // summary + the last two call/result pairs
		assert.Contains(t, textOf(msgs[0]), "fresh")
	})
}

func TestResolveVerbatim(t *testing.T) {
	t.Parallel()

	t.Run("defaults_to_two_steps_and_a_tenth", func(t *testing.T) {
		steps, tok := resolveVerbatim(Options{CompactAt: 160000})
		assert.Equal(t, 2, steps)
		assert.Equal(t, 16000, tok)
	})

	t.Run("unknown_window_still_bounds", func(t *testing.T) {
		_, tok := resolveVerbatim(Options{})
		assert.Equal(t, minVerbatimTokens, tok)
	})

	t.Run("options_win", func(t *testing.T) {
		steps, tok := resolveVerbatim(Options{CompactAt: 160000, MinSteps: 5, VerbatimTokens: 99})
		assert.Equal(t, 5, steps)
		assert.Equal(t, 99, tok)
	})

	t.Run("min_steps_clamped_to_eight", func(t *testing.T) {
		steps, _ := resolveVerbatim(Options{CompactAt: 160000, MinSteps: 100})
		assert.Equal(t, maxVerbatimSteps, steps)
	})
}

func TestHeadShape(t *testing.T) {
	t.Parallel()

	model := llm.Model{Provider: "test", ID: "m", ContextWindow: 8000, MaxOutput: 100}
	run := func(context.Context, llm.Request) (string, error) { return sectionedGoal("fold it"), nil }
	opts := Options{MinSteps: 1, VerbatimTokens: 1, Resolve: noResolve}

	fold := func(t *testing.T, branch []session.Entry) *Result {
		t.Helper()
		res, err := Compact(t.Context(), branch, model, run, opts)
		require.NoError(t, err)
		require.NotNil(t, res)
		return res
	}

	big := strings.Repeat("detail ", 400)

	t.Run("one_real_prompt", func(t *testing.T) {
		branch := []session.Entry{
			userText("p1", "the one ask "+big),
			assistText("a1", "working "+big),
			callMsg("c1", "call1", "bash", ""),
			resultMsg("r1", "call1", "output one", false),
			callMsg("c2", "call2", "bash", ""),
			resultMsg("r2", "call2", "output two", false),
		}
		res := fold(t, branch)
		assert.True(t, strings.HasPrefix(res.Head.Text(), "the one ask"))
		assert.Equal(t, llm.RoleUser, res.Head.Role)
	})

	t.Run("injected_context_not_counted", func(t *testing.T) {
		branch := []session.Entry{
			injectedText("ctx", "system context"),
			userText("p1", "the one ask "+big),
			assistText("a1", "working "+big),
			callMsg("c1", "call1", "bash", ""),
			resultMsg("r1", "call1", "output one", false),
			callMsg("c2", "call2", "bash", ""),
			resultMsg("r2", "call2", "output two", false),
		}
		res := fold(t, branch)
		assert.True(t, strings.HasPrefix(res.Head.Text(), "the one ask"))
	})

	t.Run("two_prompts_replace", func(t *testing.T) {
		branch := []session.Entry{
			userText("p1", "ask one "+big),
			callMsg("c1", "call1", "bash", ""),
			resultMsg("r1", "call1", "output one "+big, false),
			userText("p2", "ask two "+big),
			callMsg("c2", "call2", "bash", ""),
			resultMsg("r2", "call2", "output two", false),
			callMsg("c3", "call3", "bash", ""),
			resultMsg("r3", "call3", "output three", false),
		}
		res := fold(t, branch)
		assert.False(t, strings.HasPrefix(res.Head.Text(), "ask one"))
		assert.True(t, strings.HasPrefix(res.Head.Text(),
			"The conversation history before this point was compacted"))
	})
}

func TestFixtureCompact(t *testing.T) {
	t.Parallel()

	model := fixtureCompactModel()

	t.Run("span_stubs_find_the_redundancy", func(t *testing.T) {
		branch := loadFixtureBranch(t, "tools.jsonl")

		stubs := spanStubs(branch, 0, len(branch), "/w")
		texts := stubTexts(stubs)

		// each rule names itself, so one breaking cannot hide behind another that
		// happens to keep the count up
		assert.Contains(t, texts, supersededReadMarker)
		assert.Contains(t, texts, supersededEditMarker)
		assert.True(t, slices.ContainsFunc(texts, func(s string) bool {
			return strings.Contains(s, "exit 1: undefined: Foo")
		}))

		// the fixture closes with seven byte-identical grep results
		var dups int
		for _, txt := range texts {
			if txt == dupMarker {
				dups++
			}
		}
		assert.Equal(t, 6, dups)
	})

	t.Run("plan_replays_to_the_measured_size", func(t *testing.T) {
		branch := loadFixtureBranch(t, "tools.jsonl")

		opts := Options{Cwd: "/w", Retain: llm.RetainAll, Resolve: fixtureResolver()}
		res, err := Compact(t.Context(), branch, model, summaryRun(sectionedGoal("tidy the parser")), opts)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Less(t, res.After, res.Before)

		// the recorded plan, replayed through assembly with the same resolver, must
		// measure what was promised: a measured saving is the saving the request gets.
		cd := session.CompactionData{
			Summary: res.Summary, FirstKeptEntryID: res.FirstKeptEntryID, Reduce: &res.Reduce,
		}
		assert.Equal(t, res.After, tokensFor(branch, cd, model, opts.Retain, 0, fixtureResolver()))
	})

	t.Run("summary_leads_the_rebuilt_context", func(t *testing.T) {
		branch := loadFixtureBranch(t, "tools.jsonl")

		var prompted bool
		run := func(_ context.Context, _ llm.Request) (string, error) {
			prompted = true
			return sectionedGoal("tidy the parser"), nil
		}
		res, err := Compact(t.Context(), branch, model, run, Options{Cwd: "/w", Resolve: fixtureResolver()})
		require.NoError(t, err)
		require.NotNil(t, res)
		require.True(t, prompted)

		msgs := mustMsgs(t, branch, session.CompactionData{
			Summary: res.Summary, FirstKeptEntryID: res.FirstKeptEntryID, Reduce: &res.Reduce,
		})
		require.NotEmpty(t, msgs)
		assert.Contains(t, textOf(msgs[0]), "tidy the parser")
		assert.Less(t, len(msgs), 33)
	})

	t.Run("recompaction_keeps_the_prior_cut", func(t *testing.T) {
		branch := loadFixtureBranch(t, "tools.jsonl")
		opts := Options{Cwd: "/w", Retain: llm.RetainAll, Resolve: fixtureResolver()}
		run := summaryRun(sectionedGoal("tidy the parser"))

		first, err := Compact(t.Context(), branch, model, run, opts)
		require.NoError(t, err)
		require.NotNil(t, first)
		require.NotEmpty(t, first.Summary)

		// record the plan the way the driver does, then compact the branch again
		data, err := json.Marshal(session.CompactionData{
			Summary: first.Summary, FirstKeptEntryID: first.FirstKeptEntryID, Reduce: &first.Reduce,
		})
		require.NoError(t, err)
		withPlan := append(slices.Clone(branch), session.Entry{
			ID: "compaction-1", ParentID: branch[len(branch)-1].ID,
			Type: session.TypeCompaction, Data: data,
		})

		// nothing new happened, so a second pass must decline rather than record a
		// plan that would reopen what the first one folded
		second, err := Compact(t.Context(), withPlan, model, run, opts)
		require.NoError(t, err)
		assert.Nil(t, second)
	})
}

func TestFixtureRecompaction(t *testing.T) {
	t.Parallel()

	model := fixtureCompactModel()
	branch := loadFixtureBranch(t, "compacted.jsonl")

	prior, _, found, perr := session.NewestCompaction(branch)
	require.NoError(t, perr)
	require.True(t, found)
	require.NotEmpty(t, prior.FirstKeptEntryID)
	priorCut := session.CutIndex(branch, prior)
	require.GreaterOrEqual(t, priorCut, 0)

	// new work recorded after the checkpoint, big enough to be worth folding
	for i := 1; i <= 6; i++ {
		n := strconv.Itoa(i)
		branch = append(branch,
			callMsg("na"+n, "nc"+n, "bash", ""),
			resultMsg("nr"+n, "nc"+n, strings.Repeat("fresh output ", 300), false))
	}

	var got llm.Request
	run := func(_ context.Context, req llm.Request) (string, error) {
		got = req
		return sectionedGoal("merged checkpoint"), nil
	}
	opts := Options{Cwd: "/w", Retain: llm.RetainAll, Resolve: fixtureResolver()}

	res, err := Compact(t.Context(), branch, model, run, opts)
	require.NoError(t, err)
	require.NotNil(t, res)

	assert.Equal(t, tokensFor(branch, prior, model, opts.Retain, 0, fixtureResolver()), res.Before)
	assert.Less(t, res.Before, tokensFor(branch, session.CompactionData{}, model, opts.Retain, 0, fixtureResolver()))

	newCut := session.CutIndex(branch, session.CompactionData{
		Summary: res.Summary, FirstKeptEntryID: res.FirstKeptEntryID,
	})
	assert.GreaterOrEqual(t, newCut, priorCut)

	require.Len(t, got.Messages, 1)
	assert.Contains(t, textOf(got.Messages[0]), "<previous-summary>")
	assert.Contains(t, textOf(got.Messages[0]), prior.Summary)

	cd := session.CompactionData{
		Summary: res.Summary, FirstKeptEntryID: res.FirstKeptEntryID, Reduce: &res.Reduce,
		Head: res.Head,
	}
	assert.Equal(t, res.After, tokensFor(branch, cd, model, opts.Retain, 0, fixtureResolver()))
	assert.Less(t, res.After, res.Before)
}
