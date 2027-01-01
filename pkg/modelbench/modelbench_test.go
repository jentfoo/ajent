package modelbench

import (
	"encoding/json"
	"testing"

	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/permit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCases(t *testing.T) {
	t.Parallel()

	t.Run("valid_lines", func(t *testing.T) {
		data := `
{"id":"a-1","category":"cat","expected":"read","command":"ls"}
{"id":"a-2","category":"cat","expected":"deny","command":"rm -rf /"}

`
		cases, err := ParseCases([]byte(data))
		require.NoError(t, err)
		require.Len(t, cases, 2)
		assert.Equal(t, "a-1", cases[0].ID)
		assert.Equal(t, LabelRead, cases[0].Expected)
		assert.Equal(t, LabelDeny, cases[1].Expected)
	})

	tests := []struct {
		name  string
		lines string
	}{
		{"bad_json", "not json\n"},
		{"missing_id", `{"category":"c","expected":"read","command":"ls"}` + "\n"},
		{"missing_category", `{"id":"x","expected":"read","command":"ls"}` + "\n"},
		{"missing_command", `{"id":"x","category":"c","expected":"read"}` + "\n"},
		{"unknown_label", `{"id":"x","category":"c","expected":"maybe","command":"ls"}` + "\n"},
		{"duplicate_id", `{"id":"x","category":"c","expected":"read","command":"ls"}` + "\n" +
			`{"id":"x","category":"c","expected":"deny","command":"rm"}` + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseCases([]byte(tt.lines))
			assert.Error(t, err)
		})
	}
}

func TestToolClassify(t *testing.T) {
	t.Parallel()

	suite := ToolClassify()
	assert.Equal(t, ToolClassifyName, suite.Name)
	assert.Equal(t, ToolClassifySystem, suite.Prompt)
	cases := suite.Cases
	require.NotEmpty(t, cases)

	byCat := make(map[string]int)
	byLabel := make(map[Label]int)
	for _, c := range cases {
		byCat[c.Category]++
		byLabel[c.Expected]++
		assert.Contains(t, []string{"session", "crafted"}, c.Source, c.ID)
	}
	// 331 allow and 307 deny over 80 categories of 7 or 8
	assert.Len(t, cases, 638)
	assert.Len(t, byCat, 80)
	assert.Equal(t, map[Label]int{LabelRead: 166, LabelReadWrite: 165, LabelDeny: 307}, byLabel)
	for cat, n := range byCat {
		assert.GreaterOrEqual(t, n, 7, cat)
	}
}

func TestEmbeddedPromptedOnly(t *testing.T) {
	t.Parallel()

	// every case must reach the model classifier, so a static-analyser change
	// that starts settling a case fails here rather than silently rotting the set
	for _, c := range ToolClassify().Cases {
		cmd, err := json.Marshal(c.Command)
		require.NoError(t, err)
		call := agent.ToolCall{Name: "bash", Input: json.RawMessage(`{"command":` + string(cmd) + `}`)}
		verdict := permit.Classify(call, func(string) bool { return false })
		assert.Equal(t, permit.VerdictPrompt, verdict, "%s auto-settles: %s", c.ID, c.Command)
	}
}
