package llmtext

import (
	"strconv"

	"github.com/jentfoo/ajent/llm"
	"github.com/jentfoo/ajent/pkg/strutil"
)

// ImagePlaceholder is the text stand-in for an image block, used wherever
// history must reference a picture it does not draw. The label is included
// when non-empty. Dimensions come from the header alone, e.g.
// "[image 640x480, 12kb]".
func ImagePlaceholder(data []byte, label string) string {
	summary := ""
	if w, h, ok := llm.ImageDims(data); ok {
		summary = strconv.Itoa(w) + "x" + strconv.Itoa(h) + ", "
	}
	summary += strutil.HumanSize(int64(len(data)))
	if label != "" {
		return "[image " + label + " " + summary + "]"
	}
	return "[image " + summary + "]"
}
