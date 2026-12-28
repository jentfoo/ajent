package tools

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/agent"
)

// readParams is the model-facing parameter block for read.
type readParams struct {
	Path   string `json:"path"`
	Offset int    `json:"offset,omitempty" desc:"1-based starting line; default 1"`
	Limit  int    `json:"limit,omitempty" desc:"max lines to return; defaults to the tool limit"`
}

// readTool reads a file with line numbers so edit and the model agree on positions.
// An image file reads as an image block on a vision model, while a text-only model is
// refused with today's note so it does not waste a read.
type readTool struct {
	policy  PathPolicy
	tracker *Tracker
	// vision reports the active model's image capability live, so a /model or
	// resume that changes it never leaves this gate stale. nil means no.
	vision func() bool
}

// visionOn reports whether image reads may return image blocks.
func (t *readTool) visionOn() bool { return t.vision != nil && t.vision() }

var _ agent.Tool = (*readTool)(nil)

func (t *readTool) Name() string { return ToolRead }

func (t *readTool) Label(agent.ToolCall) string { return ToolRead }

func (t *readTool) Description() string {
	return "Read the contents of a file. Returns line-numbered text; use offset/limit to page large files. Image files return the picture itself; binary files are refused."
}

// Schema returns the JSON schema for read's parameters.
func (t *readTool) Schema() llm.ToolSchema { return llm.ToolSchema{Parameters: SchemaOf[readParams]()} }

func (t *readTool) Mode() agent.ExecutionMode { return agent.ModeParallel }
func (t *readTool) Close()                    {}

// selfBounding: read bounds its own window and pages with offset, no spill.
func (*readTool) selfBounding() {}

// ReadTruncatedDetail is the Details key a read result sets when the tool's own
// bound cut the window short of the file's end: a caller treating the result as
// a whole file must refuse rather than assume completeness.
const ReadTruncatedDetail = "truncated"

// Execute reads path, observing it in the tracker and returning line-numbered
// content bounded by ReadFile; only the requested window is ever held.
// Oversized output never spills: the footer pages with offset instead. A range
// wider than the limit is an error result.
func (t *readTool) Execute(ctx context.Context, call agent.ToolCall, _ agent.Output) (agent.ToolResult, error) {
	p, res, ok := decodeCall[readParams](call)
	if !ok {
		return res, nil
	}
	full, res, ok := resolveArg(t.policy, p.Path)
	if !ok {
		return res, nil
	}

	f, info, kind, err := openProbed(full)
	if err != nil {
		return agent.ErrorToolResult("read: " + err.Error()), nil
	}
	defer func() { _ = f.Close() }()
	switch kind {
	case fileBinary:
		return agent.ErrorToolResult("refusing to read a binary file; use bash if you need its bytes"), nil
	case fileImage:
		if !t.visionOn() {
			return agent.ErrorToolResult("model does not support images; this file can only be read by a vision model"), nil
		}
		return t.readImage(full, f, info)
	}

	lim := ReadFileLimit()
	start := p.Offset
	if start < 1 {
		start = 1
	}
	n := p.Limit
	explicitLimit := n > 0
	if n <= 0 {
		n = lim.Lines
	}
	if n > lim.Lines {
		return agent.ErrorToolResult(fmt.Sprintf(
			"read: limit %d exceeds the maximum of %d lines; narrow the range and page with offset", n, lim.Lines)), nil
	}

	w, err := numberLines(f, start, n, lim.Bytes, explicitLimit)
	if err != nil {
		return agent.ErrorToolResult("read: " + err.Error()), nil
	}

	// complete covers every line from the first to EOF; not truncatedAt==0, which
	// an explicit limit short of EOF also reports while hiding the tail
	t.tracker.observe(full, w.hash, info, start == 1 && w.lastEmitted == w.total, false)

	var b strings.Builder
	b.WriteString(w.out)
	if w.truncatedAt > 0 {
		_, _ = fmt.Fprintf(&b, "\n... truncated at line %d of %d (%d more); read again with offset=%d\n",
			w.truncatedAt, w.total, w.total-w.truncatedAt, w.truncatedAt+1)
	}
	content := b.String()

	// Display shows which section was read. Content stays the bare block so the
	// model reads no path it already supplied.
	display := content
	if w.lastEmitted > 0 {
		display = fmt.Sprintf("%s:%d-%d\n", relTo(t.policy.Cwd, full), start, w.lastEmitted) + content
	}

	result := agent.ToolResult{
		Content: llmBlock(content),
		Display: display,
	}
	if w.truncatedAt > 0 { // a tool-bound cut never poses as the whole file
		result.Details = map[string]string{ReadTruncatedDetail: "true"}
	}
	return result, nil
}

// readImage reads one image file whole, fits it and returns it as model content.
// A rejected image becomes an error result naming why, while a fitted one carries
// the sizing note so answers stay honest against the source pixels. Every read
// observes (images are not paged): a gate-blocked one lands the note and observes
// note-only, so repeats dedupe while images stay disabled.
func (t *readTool) readImage(full string, r io.Reader, info os.FileInfo) (agent.ToolResult, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return agent.ErrorToolResult("read: " + err.Error()), nil
	}
	blocks, err := FitImage(data)
	if err != nil {
		return agent.ErrorToolResult(FitImageError(err)), nil
	}
	t.tracker.ObserveImage(full, data, info)
	var notes strings.Builder
	notes.WriteString(relTo(t.policy.Cwd, full))
	for _, b := range blocks {
		if tb, ok := b.(llm.TextBlock); ok {
			notes.WriteString("\n")
			notes.WriteString(tb.Text)
		}
	}
	return agent.ToolResult{Content: blocks, Display: notes.String()}, nil
}
