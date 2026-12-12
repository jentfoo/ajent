package app

import (
	"context"
	"testing"

	"github.com/jentfoo/ajent/llm"
	llmconfig "github.com/jentfoo/ajent/llm/config"
	"github.com/jentfoo/ajent/llm/registry"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/command"
	"github.com/jentfoo/ajent/pkg/llmtext"
	"github.com/jentfoo/ajent/pkg/tokens"
	"github.com/jentfoo/ajent/pkg/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegisterCommands(t *testing.T) {
	t.Parallel()

	reg, _ := registry.NewRegistry(llmconfig.File{}, nil, registry.RegistryOptions{})
	console := &uiConsole{reg: reg, st: &agent.State{Tokens: tokens.New(llm.Model{}, 0)}, tools: tools.New()}
	baseline := command.NewRegistry()
	command.RegisterBuiltins(baseline, console)
	require.NotEmpty(t, cmdNames(baseline))

	t.Run("builtins_only", func(t *testing.T) {
		cmds := command.NewRegistry()
		command.RegisterBuiltins(cmds, console)
		assert.Equal(t, cmdNames(baseline), cmdNames(cmds))
	})

	t.Run("builtins_survive_extras", func(t *testing.T) {
		cmds := command.NewRegistry()
		command.RegisterBuiltins(cmds, console)
		for _, c := range []command.Command{
			{Name: "plan", Handler: noopHandler},
			{Name: "plan-stop", Handler: noopHandler},
			{Name: "plan-status", Handler: noopHandler},
		} {
			cmds.Register(c)
		}
		names := cmdNames(cmds)
		assert.Subset(t, names, cmdNames(baseline))
		assert.Subset(t, names, []string{"plan", "plan-stop", "plan-status"})
	})
}

func noopHandler(context.Context, string, command.Console) error { return nil }

// cmdNames returns a registry's names in order, derived from List.
func cmdNames(r *command.Registry) []string {
	cmds := r.List()
	names := make([]string, len(cmds))
	for i, c := range cmds {
		names[i] = c.Name
	}
	return names
}

func TestTurnRecorderLast(t *testing.T) {
	t.Parallel()

	var rec turnRecorder
	assert.Equal(t, agent.TurnResult{}, rec.last()) // nothing ended yet

	rec.TurnEnd(agent.TurnResult{Stop: llm.StopAborted, Steps: 2})
	assert.Equal(t, llm.StopAborted, rec.last().Stop)
	assert.Equal(t, 2, rec.last().Steps)

	rec.TurnEnd(agent.TurnResult{Stop: llm.StopEndTurn})
	assert.Equal(t, llm.StopEndTurn, rec.last().Stop) // latest wins
}

func TestLastAssistantText(t *testing.T) {
	t.Parallel()

	assistant := func(text string) llm.Message {
		return llm.Message{Role: llm.RoleAssistant,
			Content: llm.BlockList{llm.TextBlock{Text: text}}}
	}

	t.Run("newest_assistant_wins", func(t *testing.T) {
		msgs := []llm.Message{
			llm.Text(llm.RoleUser, "kickoff"),
			assistant("first"),
			llm.Text(llm.RoleUser, "more"),
			assistant("second"),
		}
		assert.Equal(t, "second", llmtext.LastAssistantText(msgs))
	})

	t.Run("skips_empty_replies", func(t *testing.T) {
		msgs := []llm.Message{assistant("real answer"), assistant("   ")}
		assert.Equal(t, "real answer", llmtext.LastAssistantText(msgs))
	})

	t.Run("joins_text_blocks", func(t *testing.T) {
		msgs := []llm.Message{{Role: llm.RoleAssistant, Content: llm.BlockList{
			llm.TextBlock{Text: "one "}, llm.TextBlock{Text: "two"}}}}
		assert.Equal(t, "one two", llmtext.LastAssistantText(msgs))
	})

	t.Run("no_assistant_is_empty", func(t *testing.T) {
		assert.Empty(t, llmtext.LastAssistantText([]llm.Message{llm.Text(llm.RoleUser, "hi")}))
		assert.Empty(t, llmtext.LastAssistantText(nil))
	})
}
