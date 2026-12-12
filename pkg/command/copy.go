package command

import (
	"context"
	"strconv"
	"unicode/utf8"

	"github.com/jentfoo/ajent/pkg/llmtext"
)

// copyCommand puts the last agent response on the clipboard: text plus every
// tool call and its result as verbatim JSON, through the shared clipboard
// writer. A streaming turn copies the last settled response, never a partial.
// No agent messages yet is a notice, not an error.
func copyCommand(ctx context.Context, _ string, c Console) error {
	text := llmtext.CopyTurn(c.SettledMessages())
	if text == "" {
		c.Notify("No agent messages to copy", levelWarn)
		return nil
	}
	if err := c.CopyClipboard(ctx, text); err != nil {
		c.Notify(err.Error(), levelError)
		return nil
	}
	c.Notify("copied "+strconv.Itoa(utf8.RuneCountInString(text))+" chars to the clipboard", levelInfo)
	return nil
}
