package img

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// solid returns a w x h RGBA image filled with one color.
func solid(w, h int) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	// fill Pix directly: per-pixel Set is pure cost on multi-megapixel sources
	c := []byte{200, 30, 40, 255}
	copy(m.Pix, c)
	for n := len(c); n < len(m.Pix); n *= 2 {
		copy(m.Pix[n:], m.Pix[:n])
	}
	return m
}

// pngBytes encodes m as png.
func pngBytes(t *testing.T, m image.Image) []byte {
	t.Helper()

	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, m))
	return b.Bytes()
}

// jpegBytes encodes m as jpeg.
func jpegBytes(t *testing.T, m image.Image, q int) []byte {
	t.Helper()

	var b bytes.Buffer
	require.NoError(t, jpeg.Encode(&b, m, &jpeg.Options{Quality: q}))
	return b.Bytes()
}

// exifJpeg wraps a jpeg with an APP1 EXIF block carrying the given orientation
// tag, little-endian byte order and IFD0 at TIFF offset 8.
func exifJpeg(t *testing.T, src []byte, orient uint16) []byte {
	t.Helper()

	require.LessOrEqual(t, len(src), 1<<14, "jpeg must fit one APP1 segment")
	return app1Jpeg(src, exifPayload(binary.LittleEndian, orient))
}

// exifPayload builds an "Exif\0\0" APP1 payload: a TIFF header with a single
// orientation tag in IFD0, written in the given byte order.
func exifPayload(bo binary.ByteOrder, orient uint16) []byte {
	var tiff bytes.Buffer
	if bo == binary.LittleEndian {
		tiff.Write([]byte{'I', 'I'})
	} else {
		tiff.Write([]byte{'M', 'M'})
	}
	putU16(&tiff, bo, 42)     // magic value
	putU32(&tiff, bo, 8)      // IFD offset pointer -> byte 8
	putU16(&tiff, bo, 1)      // one tag follows
	putU16(&tiff, bo, 0x0112) // orientation tag id
	putU16(&tiff, bo, 3)      // SHORT type
	putU32(&tiff, bo, 1)      // count of one
	putU16(&tiff, bo, orient)
	tiff.Write([]byte{0x00, 0x00}) // pad the entry to twelve bytes
	return append([]byte("Exif\x00\x00"), tiff.Bytes()...)
}

// app1Jpeg splices APP1 segments carrying the payloads after a jpeg's SOI.
func app1Jpeg(src []byte, payloads ...[]byte) []byte {
	var out bytes.Buffer
	out.Write(src[:2]) // SOI marker
	for _, payload := range payloads {
		out.Write([]byte{0xff, 0xe1}) // APP1 marker
		// segment length includes its own two-byte field
		putU16(&out, binary.BigEndian, uint16(len(payload)+2))
		out.Write(payload)
	}
	out.Write(src[2:])
	return out.Bytes()
}

// inflatedCount returns a valid exif payload with the IFD count field raised
// past the entries the block actually holds.
func inflatedCount(bo binary.ByteOrder, orient uint16) []byte {
	p := exifPayload(bo, orient)
	bo.PutUint16(p[14:16], 0xffff) // the count sits at TIFF offset 8
	return p
}

// overrunPayload builds an "Exif\0\0" APP1 payload claiming 0xffff IFD
// entries while only tail bytes follow the first, non-orientation entry: a
// parser that trusts the count must slice past the end of the block.
func overrunPayload(tail int) []byte {
	p := []byte("Exif\x00\x00")
	p = append(p, 'M', 'M', 0x00, 0x2a, 0x00, 0x00, 0x00, 0x08)
	p = append(p, 0xff, 0xff)
	p = append(p, 0x01, 0x0e, 0x00, 0x03) // ImageDescription, not the orientation tag
	p = append(p, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00)
	return append(p, make([]byte, tail)...)
}

func putU16(buf *bytes.Buffer, bo binary.ByteOrder, v uint16) {
	var b [2]byte
	bo.PutUint16(b[:], v)
	buf.Write(b[:])
}

func putU32(buf *bytes.Buffer, bo binary.ByteOrder, v uint32) {
	var b [4]byte
	bo.PutUint32(b[:], v)
	buf.Write(b[:])
}

// pngChunk builds one png chunk with its CRC: length, type, data, crc.
func pngChunk(typ string, data []byte) []byte {
	out := make([]byte, 12+len(data))
	binary.BigEndian.PutUint32(out, uint32(len(data)))
	copy(out[4:], typ)
	copy(out[8:], data)
	crc := crc32.ChecksumIEEE(out[4 : 8+len(data)])
	binary.BigEndian.PutUint32(out[8+len(data):], crc)
	return out
}

// ihdrPng returns a png whose IHDR claims w by h pixels, spliced in place of
// the header of an otherwise valid one-by-one image.
func ihdrPng(t *testing.T, w, h uint32) []byte {
	t.Helper()

	src := pngBytes(t, solid(1, 1))
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr, w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA, matching the source pixel
	var b bytes.Buffer
	b.Write(src[:8])
	b.Write(pngChunk("IHDR", ihdr))
	b.Write(src[33:]) // everything after the original IHDR
	return b.Bytes()
}

// withGCT splices a two-entry global color table into a gif, the way an
// encoder that shares one palette across frames would write it.
func withGCT(data []byte) []byte {
	out := make([]byte, 0, len(data)+6)
	out = append(out, data[:13]...)
	out[10] |= 0x80                     // global color table follows the logical screen descriptor
	out = append(out, 0, 0, 0, 0, 0, 0) // two black entries
	return append(out, data[13:]...)
}

// gifFrames encodes n solid frames of w by h as a gif, the way an animation
// export would: one image descriptor per frame.
func gifFrames(t *testing.T, w, h, n int) []byte {
	t.Helper()

	var g gif.GIF
	for range n {
		m := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black})
		g.Image = append(g.Image, m)
		g.Delay = append(g.Delay, 10)
	}
	var b bytes.Buffer
	require.NoError(t, gif.EncodeAll(&b, &g))
	return b.Bytes()
}

// gifFramesAt encodes a gif whose logical screen is w by h carrying one solid
// opaque frame per given rect: a canvas the frames do not fill, the shape that
// crops wrongly when decode keeps only the first frame's descriptor bounds.
func gifFramesAt(t *testing.T, w, h int, rects ...image.Rectangle) []byte {
	t.Helper()

	var g gif.GIF
	g.Config = image.Config{Width: w, Height: h}
	pal := color.Palette{color.RGBA{R: 250, G: 30, B: 40, A: 255}}
	for _, r := range rects {
		g.Image = append(g.Image, image.NewPaletted(r, pal))
		g.Delay = append(g.Delay, 0)
	}
	var b bytes.Buffer
	require.NoError(t, gif.EncodeAll(&b, &g))
	return b.Bytes()
}

func TestSniff(t *testing.T) {
	t.Parallel()

	// all three routable formats, not just the png special case
	t.Run("known_formats", func(t *testing.T) {
		gifBytes := &bytes.Buffer{}
		require.NoError(t, gif.Encode(gifBytes, solid(4, 4), nil))
		for _, c := range []struct {
			name string
			data []byte
			want string
		}{
			{"png", pngBytes(t, solid(4, 4)), typePNG},
			{"jpeg", jpegBytes(t, solid(4, 4), 80), typeJPEG},
			{"gif", gifBytes.Bytes(), typeGIF},
		} {
			mt, ok := Sniff(c.data)
			assert.True(t, ok, c.name)
			assert.Equal(t, c.want, mt, c.name)
		}
	})

	t.Run("rejects_text", func(t *testing.T) {
		_, ok := Sniff([]byte("just some text, not an image"))
		assert.False(t, ok)
	})
}

func TestPrepare(t *testing.T) {
	t.Parallel()

	t.Run("passthrough", func(t *testing.T) {
		src := pngBytes(t, solid(120, 80))
		res, err := Prepare(src)
		require.NoError(t, err)
		assert.Equal(t, typePNG, res.MediaType)
		assert.Equal(t, src, res.Data)
		assert.Equal(t, 120, res.Width)
		assert.Equal(t, 80, res.Height)
		assert.False(t, res.Resized())
		assert.False(t, res.Converted)
		assert.Empty(t, res.Note())
	})

	t.Run("downscales_under_ceiling", func(t *testing.T) {
		// a solid source busts only the pixel ceiling: the first rung fits
		res, err := Prepare(pngBytes(t, solid(2600, 390)))
		require.NoError(t, err)
		assert.LessOrEqual(t, res.Width, MaxPixels)
		assert.LessOrEqual(t, res.Height, MaxPixels)
		enc := base64.StdEncoding.EncodedLen(len(res.Data))
		assert.LessOrEqual(t, enc, MaxBase64Bytes)
		assert.Equal(t, 2600, res.SrcWidth)
		assert.Equal(t, 390, res.SrcHeight)
		assert.True(t, res.Resized())
		assert.NotEmpty(t, res.Note())
		assert.Contains(t, res.Note(), "original 2600x390")
		assert.Contains(t, res.Note(), "displayed at")
		// both axes scale together, so the note's single factor is honest
		ratio := float64(res.Width) / float64(res.Height)
		assert.InDelta(t, 2600.0/390.0, ratio, 0.01)
	})

	t.Run("keeps_aspect", func(t *testing.T) {
		for _, c := range []struct {
			name         string
			w, h         int
			wantW, wantH int
		}{
			{"wide_past_the_cap", 2048, 64, 2000, 63},
			{"tall_past_the_cap", 64, 2048, 63, 2000},
		} {
			t.Run(c.name, func(t *testing.T) {
				res, err := Prepare(pngBytes(t, solid(c.w, c.h)))
				require.NoError(t, err)
				assert.Equal(t, c.wantW, res.Width)
				assert.Equal(t, c.wantH, res.Height)
				assert.Equal(t, c.w, res.SrcWidth)
				assert.Equal(t, c.h, res.SrcHeight)
			})
		}
	})

	t.Run("converts_unsupported_format", func(t *testing.T) {
		// bmp has no stdlib encoder, hand-build a minimal 24-bit one
		res, err := Prepare(bmpBytes(t, 4, 3))
		require.NoError(t, err)
		assert.Equal(t, typePNG, res.MediaType)
		assert.Equal(t, 4, res.Width)
		assert.Equal(t, 3, res.Height)
		assert.False(t, res.Resized())
		assert.True(t, res.Converted)
		assert.Contains(t, res.Note(), "format converted")
	})

	t.Run("flattens_animated_png", func(t *testing.T) {
		// a fitting animated png still flattens to its first frame
		src := apngBytes(t, solid(40, 30), 1)
		res, err := Prepare(src)
		require.NoError(t, err)
		assert.Equal(t, typePNG, res.MediaType)
		assert.Equal(t, 40, res.Width)
		assert.Equal(t, 30, res.Height)
		assert.True(t, res.Flattened)
		assert.Equal(t, 1, res.Frames)
		assert.Contains(t, res.Note(), "animated image flattened to its first frame")
		_, ok := apngFrames(res.Data)
		assert.False(t, ok)
		_, ok = apngFrames(pngBytes(t, solid(4, 4))) // plain png untouched
		assert.False(t, ok)
	})

	t.Run("flattens_oversize_gif", func(t *testing.T) {
		// an oversize animated gif flattens and the note names that loss
		res, err := Prepare(gifFrames(t, 2200, 100, 3))
		require.NoError(t, err)
		assert.Equal(t, typePNG, res.MediaType)
		assert.LessOrEqual(t, res.Width, MaxPixels)
		assert.True(t, res.Flattened)
		assert.Equal(t, 3, res.Frames)
		assert.Contains(t, res.Note(), "flattened a 3-frame animation to its first frame")
	})

	t.Run("flattens_fitting_gif", func(t *testing.T) {
		// providers take stills only: a fitting animated gif flattens too
		res, err := Prepare(gifFrames(t, 40, 30, 3))
		require.NoError(t, err)
		assert.Equal(t, typePNG, res.MediaType)
		assert.True(t, res.Flattened)
		assert.Equal(t, 3, res.Frames)
		assert.Contains(t, res.Note(), "flattened a 3-frame animation to its first frame")
	})

	t.Run("static_gif_passthrough", func(t *testing.T) {
		// a fitting single-frame gif rides through verbatim with no note
		src := gifFrames(t, 40, 30, 1)
		res, err := Prepare(src)
		require.NoError(t, err)
		assert.Equal(t, typeGIF, res.MediaType)
		assert.Equal(t, src, res.Data)
		assert.False(t, res.Flattened)
		assert.Empty(t, res.Note())
	})

	t.Run("static_gif_not_flattened", func(t *testing.T) {
		// a re-encoded single-frame gif has no animation to lose and must not claim one
		res, err := Prepare(gifFrames(t, 2200, 100, 1))
		require.NoError(t, err)
		assert.Equal(t, typePNG, res.MediaType)
		assert.False(t, res.Flattened)
		assert.Contains(t, res.Note(), "format converted")
	})

	t.Run("gif_small_frame_keeps_canvas", func(t *testing.T) {
		// the logical screen is the source size: one small frame must not crop it
		src := gifFramesAt(t, 2600, 100, image.Rect(100, 20, 140, 50))
		res, err := Prepare(src)
		require.NoError(t, err)
		assert.Equal(t, typePNG, res.MediaType)
		assert.Equal(t, 2600, res.SrcWidth)
		assert.Equal(t, 100, res.SrcHeight)
		assert.LessOrEqual(t, res.Width, MaxPixels)
		assert.LessOrEqual(t, res.Height, MaxPixels)
		assert.Contains(t, res.Note(), "original 2600x100")

		dec, err := png.Decode(bytes.NewReader(res.Data))
		require.NoError(t, err)
		assert.Equal(t, res.Width, dec.Bounds().Dx())
		assert.Equal(t, res.Height, dec.Bounds().Dy())
		// the frame's interior lands where the canvas scale puts it
		red := color.NRGBA{R: 250, G: 30, B: 40, A: 255}
		assert.Equal(t, red, dec.At(120*res.Width/2600, 35*res.Height/100))
		// the canvas the frame never covered stays transparent
		assert.Equal(t, color.NRGBA{}, dec.At(0, 0))
	})

	t.Run("gif_small_frame_flattens", func(t *testing.T) {
		// frame two covers the screen, frame one never does: the flattened still
		// keeps frame one on the full canvas, not its descriptor bounds
		src := gifFramesAt(t, 600, 400,
			image.Rect(300, 200, 340, 230), image.Rect(0, 0, 600, 400))
		res, err := Prepare(src)
		require.NoError(t, err)
		assert.Equal(t, typePNG, res.MediaType)
		assert.Equal(t, 600, res.SrcWidth)
		assert.Equal(t, 400, res.SrcHeight)
		assert.Equal(t, 600, res.Width)
		assert.Equal(t, 400, res.Height)
		assert.True(t, res.Flattened)
		assert.Equal(t, 2, res.Frames)

		dec, err := png.Decode(bytes.NewReader(res.Data))
		require.NoError(t, err)
		assert.Equal(t, color.NRGBA{R: 250, G: 30, B: 40, A: 255}, dec.At(320, 215))
		assert.Equal(t, color.NRGBA{}, dec.At(100, 100))
	})

	t.Run("rejects_vast_dimensions", func(t *testing.T) {
		// vast claimed dimensions are refused before any decode
		for _, c := range []struct {
			name string
			w, h uint32
		}{
			{"vast_square", 30000, 30000},
			{"int32_max_claims", math.MaxInt32, 536870911}, // DecodeConfig accepts these
		} {
			t.Run(c.name, func(t *testing.T) {
				_, err := Prepare(ihdrPng(t, c.w, c.h))
				require.ErrorIs(t, err, ErrTooLarge)
			})
		}

		// uint32-saturated dims are malformed on top of vast, either sentinel acceptable
		t.Run("uint32_saturated", func(t *testing.T) {
			_, err := Prepare(ihdrPng(t, math.MaxUint32, math.MaxUint32))
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrTooLarge) || errors.Is(err, ErrUnsupported))
		})
	})

	t.Run("rejects_garbage", func(t *testing.T) {
		_, err := Prepare([]byte("definitely not an image"))
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrUnsupported)
	})

	t.Run("jpeg_fallback", func(t *testing.T) {
		// a png over only the size ceiling falls to the jpeg arm of the ladder
		res, err := Prepare(pngBytes(t, noise(940, 940)))
		require.NoError(t, err)
		assert.Equal(t, typeJPEG, res.MediaType)
		assert.False(t, res.Resized())
		assert.LessOrEqual(t, base64.StdEncoding.EncodedLen(len(res.Data)), MaxBase64Bytes)
	})

	t.Run("alpha_flattens_to_white", func(t *testing.T) {
		// random half-alpha rgb busts the size ceiling: compositing over white must win
		src := image.NewNRGBA(image.Rect(0, 0, 1150, 1150))
		rng := rand.New(rand.NewSource(1))
		for i := 0; i < len(src.Pix); i += 4 {
			src.Pix[i] = byte(rng.Intn(256))
			src.Pix[i+1] = byte(rng.Intn(256))
			src.Pix[i+2] = byte(rng.Intn(256))
			src.Pix[i+3] = 128
		}
		res, err := Prepare(pngBytes(t, src))
		require.NoError(t, err)
		assert.Equal(t, typeJPEG, res.MediaType)

		dec, err := jpeg.Decode(bytes.NewReader(res.Data))
		require.NoError(t, err)
		var sum int64
		for y := 0; y < dec.Bounds().Dy(); y++ {
			for x := 0; x < dec.Bounds().Dx(); x++ {
				r, _, _, _ := dec.At(x, y).RGBA()
				sum += int64(r >> 8)
			}
		}
		mean := sum / int64(dec.Bounds().Dx()) / int64(dec.Bounds().Dy())
		assert.Greater(t, mean, int64(120)) // mid-bright: white shows through
	})

	t.Run("oversize_jpeg_shrinks", func(t *testing.T) {
		// a sendable jpeg over only the pixel ceiling must still shrink: all limits gate passthrough
		res, err := Prepare(jpegBytes(t, solid(2600, 45), 95))
		require.NoError(t, err)
		assert.Equal(t, MaxPixels, res.Width)
		assert.Equal(t, 35, res.Height)
		assert.Equal(t, 2600, res.SrcWidth)
		assert.Equal(t, 45, res.SrcHeight)
		assert.True(t, res.Resized())
	})

	t.Run("exif_orientation", func(t *testing.T) {
		t.Run("rotates_and_swaps_source", func(t *testing.T) {
			src := exifJpeg(t, jpegBytes(t, solid(2600, 45), 95), 8) // 8 = rotate 90 ccw
			res, err := Prepare(src)
			require.NoError(t, err)
			assert.NotEmpty(t, res.MediaType)
			// oriented source is 45 wide x 2600 tall, the shrink keeps that aspect
			assert.LessOrEqual(t, res.Width, MaxPixels)
			assert.LessOrEqual(t, res.Height, MaxPixels)
			assert.InDelta(t,
				float64(45)/float64(2600), float64(res.SrcWidth)/float64(res.SrcHeight), 0.01)

			// the raw tag read itself must surface rotate-90 and refuse nonsense
			assert.Equal(t, orientationRotate90, jpegOrientation(src))
		})

		t.Run("malformed_exif_still_fits", func(t *testing.T) {
			// inflated EXIF count must not panic the fitter
			src := app1Jpeg(jpegBytes(t, solid(2600, 45), 95), overrunPayload(10))
			res, err := Prepare(src)
			require.NoError(t, err)
			assert.LessOrEqual(t, res.Width, MaxPixels)
			assert.LessOrEqual(t, res.Height, MaxPixels)
			// the unreadable orientation must leave the honest source size unswapped
			assert.Equal(t, 2600, res.SrcWidth)
			assert.Equal(t, 45, res.SrcHeight)
		})
	})
}

func TestTooManyPixels(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name       string
		w, h       int
		wantReject bool
	}{
		{"exactly_at_limit", 10000, 10000, false},
		{"one_over_the_limit", 10001, 10000, true},
		{"wide_short_at_limit", maxDecodePixels, 1, false},
		{"tall_thin_over_limit", 1, maxDecodePixels + 1, true},
		// the product wraps a signed int negative, which once skipped the guard
		{"signed_product_wraps", math.MaxUint32, math.MaxUint32, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.wantReject, tooManyPixels(c.w, c.h))
		})
	}
}

func TestJPEGOrientation(t *testing.T) {
	t.Parallel()

	fake := []byte{0xff, 0xd8, 0xff, 0xd9} // SOI + EOI, all the scan needs
	xmp := []byte("http://ns.adobe.com/xap/1.0/\x00<x/>")
	badOrder := append([]byte("Exif\x00\x00"), 0x00, 0x2a, 0x00, 0x00, 0x00, 0x08, 0x00, 0x01)

	for _, c := range []struct {
		name string
		data []byte
		want int
	}{
		{"plain_jpeg", jpegBytes(t, solid(4, 3), 80), 0},
		{"garbage_input", []byte("not a jpeg at all"), 0},
		{"little_endian", app1Jpeg(fake, exifPayload(binary.LittleEndian, orientationRotate90)), orientationRotate90},
		{"big_endian", app1Jpeg(fake, exifPayload(binary.BigEndian, orientationRotate270)), orientationRotate270},
		{"xmp_before_exif", app1Jpeg(fake, xmp, exifPayload(binary.LittleEndian, orientationRotate90)), orientationRotate90},
		{"xmp_only", app1Jpeg(fake, xmp), 0},
		{"unknown_byte_order", app1Jpeg(fake, badOrder), 0},
		{"truncated_tiff", app1Jpeg(fake, exifPayload(binary.LittleEndian, 1)[:9]), 0},
		{"orientation_out_of_range", app1Jpeg(fake, exifPayload(binary.LittleEndian, 9)), 0},
		{"ifd_outside_block", app1Jpeg(fake, append(exifPayload(binary.LittleEndian, 1)[:8], 0xff, 0xff, 0xff, 0xff, 0x00, 0x01)), 0},
		{"segment_size_overrun", []byte{0xff, 0xd8, 0xff, 0xe1, 0xff, 0xff, 'E', 'x', 'i', 'f'}, 0},
		{"inflated_count_valid_tag", app1Jpeg(fake, inflatedCount(binary.LittleEndian, orientationRotate90)), orientationRotate90},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, jpegOrientation(c.data))
		})
	}

	// every truncation of a valid payload must return without panicking
	t.Run("truncated_payload_sweep", func(t *testing.T) {
		payload := exifPayload(binary.LittleEndian, orientationRotate90)
		for i := range payload {
			jpegOrientation(app1Jpeg(fake, payload[:i]))
		}
	})

	// an inflated count with any tail width down to the panic window fails softly
	t.Run("count_overrun_sweep", func(t *testing.T) {
		for tail := range 32 {
			jpegOrientation(app1Jpeg(fake, overrunPayload(tail)))
		}
	})
}

func TestFixOrientation(t *testing.T) {
	t.Parallel()

	// 3x2 source with distinct pixel values 1..6
	src := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 3; x++ {
			v := uint8(3*y + x + 1)
			src.SetNRGBA(x, y, color.NRGBA{R: v, G: v, B: v, A: 255})
		}
	}
	gray := func(v uint8) color.NRGBA { return color.NRGBA{R: v, G: v, B: v, A: 255} }

	for _, c := range []struct {
		name string
		tag  int
		want [][]uint8 // expected output rows, hard-coded from the EXIF spec
	}{
		{"no_transform", orientationNormal, [][]uint8{{1, 2, 3}, {4, 5, 6}}},
		{"flip_horizontal", orientationFlipH, [][]uint8{{3, 2, 1}, {6, 5, 4}}},
		{"rotate_180", orientationRotate180, [][]uint8{{6, 5, 4}, {3, 2, 1}}},
		{"flip_vertical", orientationFlipV, [][]uint8{{4, 5, 6}, {1, 2, 3}}},
		{"transpose", orientationTranspose, [][]uint8{{1, 4}, {2, 5}, {3, 6}}},
		{"rotate_90_cw", orientationRotate270, [][]uint8{{4, 1}, {5, 2}, {6, 3}}},
		{"transverse", orientationTransverse, [][]uint8{{6, 3}, {5, 2}, {4, 1}}},
		{"rotate_90_ccw", orientationRotate90, [][]uint8{{3, 6}, {2, 5}, {1, 4}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := fixOrientation(src, c.tag)
			require.Equal(t, len(c.want), got.Bounds().Dy())
			require.Equal(t, len(c.want[0]), got.Bounds().Dx())
			for y, row := range c.want {
				for x, v := range row {
					assert.Equal(t, gray(v), got.NRGBAAt(x, y))
				}
			}
		})
	}
}

func TestDecodeGIF(t *testing.T) {
	t.Parallel()

	red := color.NRGBA{R: 250, G: 30, B: 40, A: 255}

	t.Run("full_frame_untouched", func(t *testing.T) {
		// a frame covering the screen needs no canvas work
		m, err := decodeGIF(gifFrames(t, 4, 3, 1), 4, 3)
		require.NoError(t, err)
		assert.Equal(t, image.Rect(0, 0, 4, 3), m.Bounds())
	})

	t.Run("small_frame_composes", func(t *testing.T) {
		m, err := decodeGIF(gifFramesAt(t, 10, 8, image.Rect(4, 2, 7, 5)), 10, 8)
		require.NoError(t, err)
		assert.Equal(t, image.Rect(0, 0, 10, 8), m.Bounds())
		n, ok := m.(*image.NRGBA)
		require.True(t, ok)
		assert.Equal(t, red, n.NRGBAAt(5, 3))
		assert.Equal(t, color.NRGBA{}, n.NRGBAAt(0, 0))
		assert.Equal(t, color.NRGBA{}, n.NRGBAAt(9, 7))
	})

	t.Run("bad_header", func(t *testing.T) {
		_, err := decodeGIF([]byte("GIF8"), 10, 8)
		assert.Error(t, err)
	})

	t.Run("no_frame", func(t *testing.T) {
		_, err := decodeGIF([]byte("GIF89a\x01\x00\x01\x00\x00\x00\x00"), 1, 1)
		assert.Error(t, err)
	})
}
