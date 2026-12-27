package tools

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/pkg/agent"
)

// preambleArgs is the params shape the decode/resolve helpers test against.
type preambleArgs struct {
	Path string `json:"path"`
}

// reqArgs is the params shape the required-string checks test against.
type reqArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Opt     string `json:"opt,omitempty"`
	Count   int    `json:"count"`
}

func TestRequireStrings(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		args string
		want string // empty means accepted
	}{
		// count (required, non-string) is absent too, so acceptance covers the skip
		{"present_strings_pass", `{"path":"a","content":"b"}`, ""},
		{"all_empty_strings_pass", `{"path":"","content":"","opt":""}`, ""},
		{"absent_content_named", `{"path":"a"}`, `required argument "content" is missing or null`},
		{"null_content_named", `{"path":"a","content":null}`, `required argument "content" is missing or null`},
		{"absent_path_named_first", `{"content":"b"}`, `required argument "path" is missing or null`},
		{"null_root_names_path", `null`, `required argument "path" is missing or null`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := requireStrings[reqArgs](json.RawMessage(tc.args))
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tc.want)
		})
	}
}

func TestDecodeRequired(t *testing.T) {
	t.Parallel()

	t.Run("decodes_valid_args", func(t *testing.T) {
		p, err := decodeRequired[reqArgs](json.RawMessage(`{"path":"a","content":"b"}`))
		require.NoError(t, err)
		assert.Equal(t, reqArgs{Path: "a", Content: "b"}, p)
	})

	t.Run("decode_error_wins", func(t *testing.T) {
		_, err := decodeRequired[reqArgs](json.RawMessage(`{"path":1}`))
		assert.ErrorContains(t, err, "path must be a string")
	})

	t.Run("missing_string_rejected", func(t *testing.T) {
		_, err := decodeRequired[reqArgs](json.RawMessage(`{"content":"b"}`))
		assert.EqualError(t, err, `required argument "path" is missing or null`)
	})
}

func TestDecodeCall(t *testing.T) {
	t.Parallel()

	t.Run("decodes_arguments", func(t *testing.T) {
		p, res, ok := decodeCall[preambleArgs](callWith(json.RawMessage(`{"path":"a.txt"}`)))
		require.True(t, ok)
		assert.Equal(t, agent.ToolResult{}, res)
		assert.Equal(t, "a.txt", p.Path)
	})

	t.Run("malformed_args_is_error_result", func(t *testing.T) {
		p, res, ok := decodeCall[preambleArgs](callWith(json.RawMessage(`not json`)))
		assert.False(t, ok)
		assert.Zero(t, p)
		assert.True(t, res.IsError)
		assert.Equal(t, "bad args: arguments are not valid JSON", textOf(res))
	})
}

func TestResolveArg(t *testing.T) {
	t.Parallel()

	cwd := t.TempDir()
	policy := PathPolicy{Cwd: cwd}

	t.Run("resolves_against_policy_cwd", func(t *testing.T) {
		full, res, ok := resolveArg(policy, "a.txt")
		require.True(t, ok)
		assert.Equal(t, agent.ToolResult{}, res)
		assert.Equal(t, filepath.Join(cwd, "a.txt"), full)
	})

	t.Run("empty_defaults_to_session_cwd", func(t *testing.T) {
		full, _, ok := resolveArg(policy, "")
		require.True(t, ok)
		assert.Equal(t, cwd, full)
	})

	t.Run("absolute_passes_through", func(t *testing.T) {
		dir := filepath.Join(cwd, "sub")
		full, _, ok := resolveArg(policy, dir)
		require.True(t, ok)
		assert.Equal(t, dir, full)
	})
}
