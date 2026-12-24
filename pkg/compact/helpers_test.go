package compact

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/session"
)

func msg(id string, m llm.Message) session.Entry {
	b, _ := json.Marshal(session.MessageData{Message: m})
	return session.Entry{ID: id, Type: session.TypeMessage, Data: b}
}

func userText(id, text string) session.Entry { return msg(id, llm.Text(llm.RoleUser, text)) }

func assistText(id, text string) session.Entry { return msg(id, llm.Text(llm.RoleAssistant, text)) }

func callMsg(id, callID, name, path string) session.Entry {
	input := json.RawMessage(`{}`)
	if path != "" {
		input = json.RawMessage(`{"path":"` + path + `"}`)
	}
	m := llm.Message{Role: llm.RoleAssistant, Content: llm.BlockList{
		llm.ToolCallBlock{ID: callID, Name: name, Input: input},
	}}
	return msg(id, m)
}

func resultMsg(id, callID, text string, isError bool) session.Entry {
	m := llm.Message{Role: llm.RoleUser, Content: llm.BlockList{
		llm.ToolResultBlock{CallID: callID, IsError: isError,
			Content: llm.BlockList{llm.TextBlock{Text: text}}},
	}}
	return msg(id, m)
}

func compactEntry(id, summary, firstKept string) session.Entry {
	b, _ := json.Marshal(session.CompactionData{Summary: summary, FirstKeptEntryID: firstKept})
	return session.Entry{ID: id, Type: session.TypeCompaction, Data: b}
}

// textOf returns the first text block of a message.
func textOf(m llm.Message) string {
	for _, b := range m.Content {
		if tb, ok := b.(llm.TextBlock); ok {
			return tb.Text
		}
	}
	return ""
}

// loadFixtureBranch reads a committed transcript from the session package's
// corpus. The path reaches across because both loaders are test-only, so the
// fixtures cannot be shared through an exported helper.
func loadFixtureBranch(t *testing.T, name string) []session.Entry {
	t.Helper()

	entries, warns, err := session.Read(filepath.Join("..", "session", "testdata", "branches", name))
	require.NoError(t, err)
	require.Empty(t, warns)
	return session.Branch(entries, session.Head(entries))
}

// injectedText is a system-injected user message: context the agent added, not a
// prompt the user typed.
func injectedText(id, text string) session.Entry {
	b, _ := json.Marshal(session.MessageData{Message: llm.Text(llm.RoleUser, text), Injected: true})
	return session.Entry{ID: id, Type: session.TypeMessage, Data: b}
}

// sectionedGoal embeds a goal line into a complete six-section summariser reply,
// so scripted runs satisfy the validation every recorded checkpoint must pass.
func sectionedGoal(goal string) string {
	return `## Goal
` + goal + `

## Constraints & Preferences
- (none)

## Progress
### Done
- [x] chose the cut

### In Progress
- [ ] merging checkpoints

### Blocked
- (none)

## Key Decisions
- **band first**: newest steps stay verbatim

## Next Steps
1. resume

## Critical Context
- /w/main.go holds the change`
}

// fullSummary is a complete six-section reply with nothing distinguishing.
var fullSummary = sectionedGoal("fold history into one checkpoint")

// fixtureCompactModel is small enough that the tool-heavy fixture is worth
// compacting without the test having to fabricate an enormous branch.
func fixtureCompactModel() llm.Model {
	return llm.Model{Provider: "anthropic", ID: "claude-opus-4-5",
		ContextWindow: 8192, MaxOutput: 1024, Caps: llm.Capabilities{Reasoning: true}}
}

// fixtureResolver resolves the model key recorded on the committed corpus to
// the same Model the fixtures measure against, so assistant messages are stamped
// with their producing origin like the real rebuild path does.
func fixtureResolver() func(string) (llm.Model, error) {
	return func(key string) (llm.Model, error) {
		if key == "anthropic/claude-opus-4-5" {
			return fixtureCompactModel(), nil
		}
		return llm.Model{}, errors.New("unknown model key")
	}
}
