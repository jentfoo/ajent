package llm

import (
	"bytes"
	"image"
	_ "image/gif"  // registered for header dimension reads
	_ "image/jpeg" // registered for header dimension reads
	_ "image/png"  // registered for header dimension reads
	"slices"

	_ "golang.org/x/image/webp" // registered here so ImageDims never depends on who else linked a decoder
)

// ImageDims reads pixel dimensions from an image header, nothing decoded
// beyond it. ok is false for unregistered or malformed formats.
func ImageDims(data []byte) (w, h int, ok bool) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

// HasImage reports whether content carries an image block.
func HasImage(content BlockList) bool {
	return slices.ContainsFunc(content, func(b Block) bool { return b.blockType() == BlockImage })
}

// ImageBlocks returns the image blocks in blocks, in order. Adapter plumbing
// shared with harnesses that render images, which is why it is exported. A
// pointer-held block is tolerated and returned as its value.
func ImageBlocks(blocks BlockList) []ImageBlock {
	var out []ImageBlock
	for _, b := range blocks {
		if ib, ok := derefBlock(b).(ImageBlock); ok {
			out = append(out, ib)
		}
	}
	return out
}
