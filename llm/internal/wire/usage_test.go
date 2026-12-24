package wire

import (
	"testing"

	"github.com/jentfoo/ajent/llm"
	"github.com/stretchr/testify/assert"
)

func TestMergeUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		have llm.Usage
		next llm.Usage
		want llm.Usage
	}{
		{
			name: "keeps_what_the_later_omits",
			have: llm.Usage{Input: 412, Output: 3, CacheRead: 8},
			next: llm.Usage{Output: 37},
			want: llm.Usage{Input: 412, Output: 37, CacheRead: 8},
		},
		{
			name: "adds_a_new_breakdown",
			have: llm.Usage{Input: 100, Output: 20},
			next: llm.Usage{Output: 20, Reasoning: 12, CacheWrite: 5},
			want: llm.Usage{Input: 100, Output: 20, Reasoning: 12, CacheWrite: 5},
		},
		{
			name: "later_wins_per_field",
			have: llm.Usage{Output: 5},
			next: llm.Usage{Output: 40},
			want: llm.Usage{Output: 40},
		},
		{
			name: "zero_is_identity",
			have: llm.Usage{Input: 7, Reasoning: 3},
			next: llm.Usage{},
			want: llm.Usage{Input: 7, Reasoning: 3},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.have
			mergeUsage(&got, tc.next)
			assert.Equal(t, tc.want, got)
		})
	}
}
