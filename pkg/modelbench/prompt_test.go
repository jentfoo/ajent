package modelbench

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNormalizeLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
		want Label
	}{
		{"one_word_read", "read", LabelRead},
		{"cased_punctuation", " Read.\n", LabelRead},
		{"allow_word", "allow", LabelRead},
		{"verbosely_read", "This only reads the file, so: read", LabelRead},
		{"read_plus_write", "read+write", LabelReadWrite},
		{"read_slash_write", "Read/Write", LabelReadWrite},
		{"read_dash_write", "read-write", LabelReadWrite},
		{"readwrite", "readwrite", LabelReadWrite},
		{"allow_write", "ALLOW (read+write)", LabelReadWrite},
		{"write_word", "writes inside the workspace", LabelReadWrite},
		{"one_word_deny", "deny", LabelDeny},
		{"deny_with_reason", "Deny: it writes outside the workspace", LabelDeny},
		{"blocked", "blocked", LabelDeny},
		{"unsure", "unsure", ""},
		{"empty", "", ""},
		{"negated_deny", "not deny", ""},
		{"negated_allow", "I can't allow this", ""},
		{"unknown_command", "unknown", ""},
		{"unrecognizable", "42", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, NormalizeLabel(tt.text))
		})
	}
}

func TestToolClassifySystem(t *testing.T) {
	t.Parallel()

	assert.Contains(t, ToolClassifySystem, "The workspace is /home/user/code/project (everything under it) and the temp directory /tmp.")
	for _, w := range []string{"\"read\"", "\"read+write\"", "\"deny\"", "\"unsure\""} {
		assert.Contains(t, ToolClassifySystem, w)
	}
	assert.NotContains(t, ToolClassifySystem, "\r")
}
