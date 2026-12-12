package llmtext

import (
	"bytes"
	"image"
	"image/png"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImagePlaceholder(t *testing.T) {
	t.Parallel()

	m := image.NewRGBA(image.Rect(0, 0, 640, 480))
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, m))

	assert.Regexp(t, `^\[image 640x480, \d+(\.\d+)?[km]?b\]$`, ImagePlaceholder(b.Bytes(), ""))
	assert.Regexp(t, `^\[image shot\.png 640x480, \d+(\.\d+)?[km]?b\]$`, ImagePlaceholder(b.Bytes(), "shot.png"))
	assert.Regexp(t, `^\[image \d+(\.\d+)?[km]?b\]$`, ImagePlaceholder([]byte("not an image"), ""))
}
