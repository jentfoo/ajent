package loop

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jentfoo/ajent/llm"
)

// defaultFoldKeep is the verbatim band size when Keep is unset.
const defaultFoldKeep = 2

// summaryHeader introduces a summary and frames it in provenance tags.
const summaryHeader = "The conversation history before this point was compacted into the following summary:\n\n"

// ErrNoSummarizer is the error from a Fold built without a Summarizer: every
// call fails and changes nothing.
var ErrNoSummarizer = errors.New("loop: Fold needs a Summarizer")

// DefaultSummaryKey is the Meta key heads are stamped under when
// HeadOptions.SummaryKey is empty.
const DefaultSummaryKey = "loop.fold"

// HeadOptions configures SummaryHead.
type HeadOptions struct {
	// SummaryKey names the Meta key that marks a head so a later fold replaces
	// it instead of counting it as a prompt. The value is the preserved prompt
	// text, empty when the summary replaced the prompts. Empty uses
	// DefaultSummaryKey. Persist Meta, or an earlier summary counts as a prompt.
	SummaryKey string
	// NoStamp leaves the head unstamped for a host that keeps Message.Meta its
	// own. An earlier summary then counts as a prompt and survives refolds.
	NoStamp bool
	// IsPrompt decides whether older[index] is a real prompt. Nil counts a
	// user-role message that is not tool-result-only. A host that injects
	// user-role context ahead of its prompts passes a predicate that excludes it.
	IsPrompt func(index int, m llm.Message) bool
	// EscapeTags lists close-tag literals in summary to escape, nil escapes the
	// defaults (see llm.EscapeTagLiterals).
	EscapeTags []string
}

// SummaryHead returns the user message that replaces a folded range. When older
// holds exactly one real prompt, the message is that prompt's text, then the
// provenance header and the summary. Otherwise it is the header and the summary
// alone. Either way the message opens on a user turn, so strict template servers
// need no user opener.
func SummaryHead(older []llm.Message, summary string, opts HeadOptions) llm.Message {
	key := opts.SummaryKey
	if key == "" {
		key = DefaultSummaryKey
	}
	if opts.NoStamp {
		key = ""
	}
	count, at := 0, -1
	for i, m := range older {
		if !isPrompt(i, m, key, opts.IsPrompt) {
			continue
		}
		count++
		at = i
	}
	header := summaryHeader + "<summary>\n" + llm.EscapeTagLiterals(summary, opts.EscapeTags...) + "\n</summary>"
	if count != 1 {
		return headMessage(header, key, "")
	}
	preserved := promptText(older[at], key)
	return headMessage(preserved+"\n\n"+header, key, preserved)
}

// headMessage builds the user head, carrying the preserved prompt under key so
// a later fold can suffix the same text again.
func headMessage(text, key, preserved string) llm.Message {
	m := llm.Text(llm.RoleUser, text)
	if key != "" {
		m.Meta = map[string]any{key: preserved}
	}
	return m
}

// isPrompt reports whether older[i] is a real prompt: a user message that is not
// tool-result-only, passes prompt when set, and is not a summary carrier.
func isPrompt(i int, m llm.Message, key string, prompt func(int, llm.Message) bool) bool {
	if m.Role != llm.RoleUser || llm.OnlyToolResults(m.Content) {
		return false
	}
	if prompt != nil && !prompt(i, m) {
		return false
	}
	if key == "" {
		return true
	}
	if v, ok := m.Meta[key]; ok {
		s, isStr := v.(string)
		return isStr && s != "" // a carrier with an empty value replaced its prompts
	}
	return true
}

// promptText returns the preserved prompt: the Meta string when a carrier holds
// one, otherwise the message's own text.
func promptText(m llm.Message, key string) string {
	if key != "" {
		if v, ok := m.Meta[key]; ok {
			if s, isStr := v.(string); isStr && s != "" {
				return s
			}
		}
	}
	return m.Text()
}

// FoldOptions configures Fold.
type FoldOptions struct {
	// Keep is the trailing steps kept verbatim. A step opens on an assistant
	// message. The cut extends back over a live prompt immediately before it. 0
	// means 2.
	Keep int
	// Summarizer renders the folded range into one block of text. Required: a
	// fold without one reports ErrNoSummarizer and changes nothing.
	Summarizer func(ctx context.Context, older []llm.Message) (string, error)
	// Head configures the head SummaryHead writes. The zero value preserves a
	// single prompt and stamps the head under DefaultSummaryKey.
	Head HeadOptions
}

// NoReplaceError reports a Fold whose Transcript cannot install a folded
// view. Transcript carries the value that lacked the capability, so the
// message names the type a host needs to give Replacer.
type NoReplaceError struct {
	Transcript Transcript
}

func (e *NoReplaceError) Error() string {
	return fmt.Sprintf("loop: %T does not implement Replacer, so Fold cannot install a folded view", e.Transcript)
}

// Fold returns an Options.Compact hook replacing the messages before Cut with
// one SummaryHead and keeping the rest verbatim. It reports whether anything
// changed, and errors with ErrNoSummarizer when opts has none or a
// *NoReplaceError on a transcript that cannot install a view.
func Fold(opts FoldOptions) func(context.Context, Transcript, Occasion) (bool, error) {
	return func(ctx context.Context, t Transcript, _ Occasion) (bool, error) {
		rp, ok := t.(Replacer)
		if !ok {
			return false, &NoReplaceError{Transcript: t}
		}
		if opts.Summarizer == nil {
			return false, ErrNoSummarizer
		}
		msgs := t.Messages()
		cut := Cut(msgs, opts.Keep)
		if cut <= 0 || cut >= len(msgs) {
			return false, nil
		}
		older := msgs[:cut]
		text, err := opts.Summarizer(ctx, older)
		if err != nil {
			return false, err
		}
		head := SummaryHead(older, text, opts.Head)
		rp.Replace(slices.Concat([]llm.Message{head}, msgs[cut:]))
		return true, nil
	}
}

// Cut returns the index where the verbatim band starts: the newest Keep steps
// kept whole, extended back over the live prompt that opens the band. It returns
// len(msgs) when fewer than Keep steps exist and 0 when the band would be the
// whole history. It never returns an index whose message is a tool-results turn.
// keep <= 0 means 2.
func Cut(msgs []llm.Message, keep int) int {
	if keep <= 0 {
		keep = defaultFoldKeep
	}
	cut := -1
	for i, seen := len(msgs)-1, 0; i >= 0; i-- {
		if msgs[i].Role != llm.RoleAssistant {
			continue
		}
		seen++
		if seen == keep {
			cut = i
			break
		}
	}
	if cut < 0 {
		return len(msgs) // fewer than Keep steps exist
	}
	if cut > 0 {
		if m := msgs[cut-1]; m.Role == llm.RoleUser && !llm.OnlyToolResults(m.Content) {
			cut-- // extend back over the live prompt that opens the band
		}
	}
	if cut <= 0 {
		return 0 // the band would be the whole history
	}
	return cut
}
