package loop

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jentfoo/ajent/llm"
)

func TestResultBlock(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		call Call
		res  Result
		want llm.ToolResultBlock
	}{
		{"nil_content_becomes_empty", Call{ID: "c1", Name: "read"}, Result{},
			llm.ToolResultBlock{CallID: "c1", ToolName: "read", Content: llm.BlockList{}}},
		{"fields_carry_through", Call{ID: "c2", Name: "write"}, Result{
			Content:        llm.BlockList{llm.TextBlock{Text: "out"}},
			Display:        "shown",
			IsError:        true,
			AddedToolNames: []string{"read"},
		}, llm.ToolResultBlock{
			CallID: "c2", ToolName: "write",
			Content:        llm.BlockList{llm.TextBlock{Text: "out"}},
			Display:        "shown",
			IsError:        true,
			AddedToolNames: []string{"read"},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resultBlock(tc.call, tc.res))
		})
	}
}

func TestTextResult(t *testing.T) {
	t.Parallel()

	assert.Equal(t, Result{Content: llm.BlockList{llm.TextBlock{Text: "out"}}}, TextResult("out"))
}
