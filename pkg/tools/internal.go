package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
	"github.com/jentfoo/ajent/pkg/strutil"
)

// decode unmarshals raw tool arguments into v, with model-facing errors from strutil.DecodeArgs.
func decode(raw json.RawMessage, v any) error {
	return strutil.DecodeArgs(raw, v)
}

// decodeRequired unmarshals raw into T and refuses a required string field the
// raw omits or sets to null, since both decode to "".
func decodeRequired[T any](raw json.RawMessage) (T, error) {
	var p T
	if err := decode(raw, &p); err != nil {
		return p, err
	}
	return p, requireStrings[T](raw)
}

// requireStrings refuses raw when a required string field of T is absent or
// null, naming the first offender. Both arrive as "" after a decode, which a
// tool may give a destructive meaning, so they are refused where an explicit
// empty string stays valid. Required follows the same json tags SchemaOf marks
// required, so enforcement cannot drift from the declared schema. Callers
// decode raw first, so only an object or null root reaches here.
func requireStrings[T any](raw json.RawMessage) error {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields) // shape errors surfaced in decode already
	t := reflect.TypeOf((*T)(nil)).Elem()
	for i := 0; i < t.NumField(); i++ {
		name, required, _ := fieldMeta(t.Field(i))
		if !required || t.Field(i).Type.Kind() != reflect.String {
			continue
		}
		if v, ok := fields[name]; !ok || string(bytes.TrimSpace(v)) == "null" {
			return fmt.Errorf("required argument %q is missing or null", name)
		}
	}
	return nil
}

// badArgs prefixes err with the shared "bad args" tool-error text.
func badArgs(err error) agent.ToolResult {
	return agent.ErrorToolResult("bad args: " + err.Error())
}

// decodeCall unmarshals call arguments into T. ok is false when decoding fails,
// with res carrying the model-facing error result.
func decodeCall[T any](call agent.ToolCall) (T, agent.ToolResult, bool) {
	var p T
	if err := decode(call.Input, &p); err != nil {
		return p, badArgs(err), false
	}
	return p, agent.ToolResult{}, true
}

// resolveArg resolves a call's path argument through policy, an empty one
// defaulting to the session cwd. ok is false when resolution fails, with res
// carrying the model-facing error result.
func resolveArg(policy PathPolicy, path string) (string, agent.ToolResult, bool) {
	if path == "" {
		path = "."
	}
	full, err := policy.Resolve(path)
	if err != nil {
		return "", agent.ErrorToolResult(err.Error()), false
	}
	return full, agent.ToolResult{}, true
}

// llmBlock wraps text as a single model-visible block.
func llmBlock(text string) llm.BlockList {
	return llm.BlockList{llm.TextBlock{Text: text}}
}

// fileInfo returns stat info for path, or nil when it cannot be read so Observe
// still records content without crashing on a disappearing file.
func fileInfo(path string) os.FileInfo {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	return info
}
