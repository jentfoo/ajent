package tools

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenProbed(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(name string, content []byte) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, content, 0o644))
		return p
	}

	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	require.NoError(t, png.Encode(&pngBuf, img))

	bin := append(bytes.Repeat([]byte{'a'}, sniffLen-1), 0)   // NUL ends the window
	bin = append(bin, bytes.Repeat([]byte{'b'}, sniffLen)...) // tail beyond it must not matter

	for _, tc := range []struct {
		name     string
		path     string
		wantKind fileKind
		wantData []byte
	}{
		{"small_text", write("small.txt", []byte("plain words\n")), fileText, []byte("plain words\n")},
		{"empty_file", write("empty.txt", nil), fileText, []byte{}},
		{"text_beyond_window", write("big.txt", bytes.Repeat([]byte("abcdefgh\n"), sniffLen)),
			fileText, bytes.Repeat([]byte("abcdefgh\n"), sniffLen)},
		{"exact_window_size", write("edge.txt", bytes.Repeat([]byte{'a'}, sniffLen)),
			fileText, bytes.Repeat([]byte{'a'}, sniffLen)},
		{"binary_handle_rewound", write("bin.dat", bin), fileBinary, bin},
		{"image_returns_full_bytes", write("pic.png", pngBuf.Bytes()), fileImage, pngBuf.Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, info, kind, err := openProbed(tc.path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = f.Close() })
			assert.Equal(t, tc.wantKind, kind)
			require.NotNil(t, info)
			// every kind hands back the whole file from its first byte, rewound
			// past the sniff, so one open serves classification and content
			data, err := io.ReadAll(f)
			require.NoError(t, err)
			assert.Equal(t, tc.wantData, data)
			assert.Equal(t, int64(len(tc.wantData)), info.Size())
		})
	}

	t.Run("missing_path_errors", func(t *testing.T) {
		f, _, kind, err := openProbed(filepath.Join(dir, "nope.txt"))
		require.ErrorIs(t, err, fs.ErrNotExist)
		assert.Nil(t, f)
		assert.Equal(t, fileText, kind) // error paths default to text
	})

	t.Run("directory_errors", func(t *testing.T) {
		f, _, kind, err := openProbed(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is a directory")
		assert.Nil(t, f)
		assert.Equal(t, fileText, kind)
	})
}

func TestDetect(t *testing.T) {
	t.Parallel()

	var pngBuf, jpegBuf, gifBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	require.NoError(t, png.Encode(&pngBuf, img))
	require.NoError(t, jpeg.Encode(&jpegBuf, img, nil))
	require.NoError(t, gif.Encode(&gifBuf, img, nil))

	wav := []byte("RIFF\x24\x08\x00\x00WAVEfmt \x10\x00\x00\x00")
	wav = append(wav, make([]byte, 16)...)
	// minimal 24-bit bmp of 4x4: file header plus BITMAPINFOHEADER, zero pixels
	bmp := make([]byte, 102)
	bmp[0], bmp[1] = 'B', 'M'
	bmp[2] = 102
	bmp[10] = 54
	bmp[14] = 40
	bmp[18] = 4
	bmp[22] = 4
	bmp[26] = 1
	bmp[28] = 24

	for _, tc := range []struct {
		name string
		data []byte
		want fileKind
	}{
		{"png", pngBuf.Bytes(), fileImage},
		{"jpeg", jpegBuf.Bytes(), fileImage},
		{"gif", gifBuf.Bytes(), fileImage},
		{"bmp", bmp, fileImage},
		{"text looking like bmp", []byte("BMW owners manual, a fine automobile\\nwith more lines"), fileText},
		{"wav is binary", wav, fileBinary},
		{"plain text", []byte("just some text"), fileText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, detect(tc.data))
		})
	}
}

func TestStatRegular(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fi, err := statRegular(filepath.Join(dir, "missing.txt"))
	require.NoError(t, err)
	assert.Nil(t, fi) // a missing file is not refused here

	p := filepath.Join(dir, "reg.txt")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	fi, err = statRegular(p)
	require.NoError(t, err)
	require.NotNil(t, fi)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
}

func TestWritePerm(t *testing.T) {
	t.Parallel()

	assert.Equal(t, os.FileMode(0o644), writePerm(nil)) // a new file gets the default

	dir := t.TempDir()
	p := filepath.Join(dir, "m.txt")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	fi, err := os.Stat(p)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), writePerm(fi)) // an overwrite keeps the mode
}

func TestReadBytes(t *testing.T) {
	t.Parallel()

	// what a read injects is line-numbered text, so sizing it by the file's raw
	// bytes runs short by the prefix on every line
	m := Measurement{Kind: KindText, Bytes: 20000, Lines: 500}
	assert.Equal(t, int64(20000+500*numberedLinePrefix), ReadBytes(m))

	t.Run("matches_numbered_output", func(t *testing.T) {
		data := []byte(strings.Repeat("fmt.Println(\"hi\")\n", 300))
		w, err := numberLines(bytes.NewReader(data), 1, ReadFileLimit().Lines, 0, false)
		require.NoError(t, err)
		require.Zero(t, w.truncatedAt)
		assert.Equal(t, int64(len(w.out)), ReadBytes(Measurement{
			Kind: KindText, Bytes: int64(len(data)), Lines: 300,
		}))
	})

	t.Run("clamped_to_line_limit", func(t *testing.T) {
		// the tool stops at its line limit, so the reserve must not keep counting
		over := Measurement{Kind: KindText, Bytes: 100, Lines: ReadFileLimit().Lines * 4}
		capped := Measurement{Kind: KindText, Bytes: 100, Lines: ReadFileLimit().Lines}
		assert.Equal(t, ReadBytes(capped), ReadBytes(over))
	})

	t.Run("uncounted_lines_fall_back_to_bytes", func(t *testing.T) {
		// Measure skips counting lines above its ceiling
		assert.Equal(t, int64(9000), ReadBytes(Measurement{Kind: KindText, Bytes: 9000}))
	})
}

func TestNumberLines(t *testing.T) {
	t.Parallel()

	t.Run("window_from_start", func(t *testing.T) {
		w, err := numberLines(strings.NewReader("alpha\nbeta\ngamma\n"), 1, 10, 0, false)
		require.NoError(t, err)
		assert.Zero(t, w.truncatedAt)
		assert.Equal(t, 3, w.lastEmitted)
		assert.Equal(t, 3, w.total)
		assert.Contains(t, w.out, "     1\talpha\n")
	})

	t.Run("overlong_line_reports_remainder", func(t *testing.T) {
		long := strings.Repeat("y", MaxLineRunes+1500) // 1.5 KB past the cap
		w, err := numberLines(strings.NewReader(long), 1, 10, 0, false)
		require.NoError(t, err)
		assert.Zero(t, w.truncatedAt)
		assert.Contains(t, w.out, " ... [line truncated, +1.5 KB]")
	})

	t.Run("tiny_remainder_rounds_up", func(t *testing.T) {
		long := strings.Repeat("y", MaxLineRunes+5)
		w, err := numberLines(strings.NewReader(long), 1, 10, 0, false)
		require.NoError(t, err)
		assert.Zero(t, w.truncatedAt)
		assert.Contains(t, w.out, " ... [line truncated, +0.1 KB]")
	})

	t.Run("short_line_no_marker", func(t *testing.T) {
		w, err := numberLines(strings.NewReader("ok\n"), 1, 10, 0, false)
		require.NoError(t, err)
		assert.Zero(t, w.truncatedAt)
		assert.NotContains(t, w.out, "truncated")
	})

	// the streaming pass replaced a whole-file split: every window, bound and
	// line-ending shape must render as that split did, read whole or trickled a
	// few bytes at a time so chunk edges land inside CRLF pairs, runes and
	// overlong lines alike
	for _, tc := range lineFixtures {
		t.Run(tc.name, func(t *testing.T) {
			assertRefWindows(t, tc.body, 0)
			for _, n := range []int{1, 2, 3, 5, 8} {
				t.Run(fmt.Sprintf("read_%d", n), func(t *testing.T) {
					assertRefWindows(t, tc.body, n)
				})
			}
		})
	}

	t.Run("read_error_returns_none", func(t *testing.T) {
		boom := errors.New("disk gone")
		w, err := numberLines(io.MultiReader(strings.NewReader("alpha\nbeta\n"), errReader{boom}), 1, 10, 0, false)
		require.ErrorIs(t, err, boom)
		assert.Zero(t, w.total) // a failed read yields no window to trust
	})
}

// lineFixtures covers the line shapes the scanner meets: trailing and missing
// newlines, CRLF mixed with lone CR, blank lines, overlong lines of ASCII,
// multibyte and invalid UTF-8 at the cap edge, lines past the kept head, and a
// long line mid-file.
var lineFixtures = []struct {
	name string
	body string
}{
	{"empty", ""},
	{"newline_only", "\n"},
	{"crlf_only", "\r\n"},
	{"cr_only", "\r"},
	{"no_trailing_newline", "alpha\nbeta\ngamma"},
	{"trailing_newline", "alpha\nbeta\ngamma\n"},
	{"blank_lines", "\n\na\n\n\nb\n"},
	{"crlf", "alpha\r\nbeta\r\ngamma\r\n"},
	{"crlf_mixed", "alpha\r\nbeta\ngamma\r\n"},
	{"lone_cr", "a\rb\r\nc\r"},
	{"double_cr", "a\r\r\nb\r\r\r\n"},
	{"overlong_ascii", strings.Repeat("y", MaxLineRunes+1500) + "\nshort\n"},
	{"overlong_cjk", strings.Repeat("\u6f22", MaxLineRunes+10) + "\nshort\n"},
	{"overlong_cjk_past_head", strings.Repeat("\u6f22\u5b57", MaxLineRunes+10) + "\nshort\n"}, // head cut lands mid-rune
	{"overlong_mixed", strings.Repeat("a\xe4\xb8\x80", MaxLineRunes/3+5) + "\nshort\n"},
	{"invalid_at_cap", strings.Repeat("a", MaxLineRunes-1) + "\xe4\b" + strings.Repeat("z", 3000) + "\nshort\n"},
	{"latin1_long", strings.Repeat("caf\xe9 ", 3000) + "\nshort\n"},
	{"overlong_mid_file", "one\n" + strings.Repeat("x", 9000) + "\nthree\nfour\n"},
	{"many_lines", strings.Repeat("line\n", 40)},
}

// windowSpec is one window of lineGrid: its start, limit, byte bound and
// explicit-limit flag.
type windowSpec struct {
	start, limit, maxBytes int
	explicit               bool
}

// lineGrid sweeps windows, byte bounds and the explicit-limit flag together.
var lineGrid = []windowSpec{
	{1, 1, 0, false}, {1, 2, 0, false}, {1, 5, 0, false}, {1, 1000, 0, false}, {1, 3, 0, true},
	{1, 1000, 0, true}, {2, 1, 0, false}, {2, 3, 0, false}, {3, 1000, 0, false}, {3, 1000, 0, true},
	{7, 2, 0, false}, {40, 5, 0, false}, {41, 5, 0, false}, {100, 1000, 0, false}, {100, 1000, 0, true},
	{1, 1000, 10, false}, {1, 1000, 40, false}, {1, 1000, 200, false}, {1, 3, 40, true}, {2, 1000, 60, false},
	{1, 0, 0, false}, {1, 0, 0, true},
}

// refNumberLines is the whole-file split the streaming pass replaced, kept as
// the oracle: both must agree byte for byte.
func refNumberLines(data []byte, start, limit, maxBytes int, explicitLimit bool) (out string, lastEmitted, truncatedAt, total int) {
	lines := bytes.Split([]byte(normalizeToLF(string(data))), []byte{'\n'})
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	total = len(lines)
	var b strings.Builder
	end := min(start+limit-1, total)
	for i := start - 1; i < end; i++ {
		line := capLine(string(lines[i]))
		if dropped := len(lines[i]) - len(line); dropped > 0 {
			kb := math.Ceil(float64(dropped)*10/(1<<10)) / 10
			line += fmt.Sprintf(" ... [line truncated, +%.1f KB]", kb)
		}
		if b.Len() > 0 && maxBytes > 0 && b.Len()+len(line)+1 > maxBytes {
			return b.String(), i, i, total
		}
		fmt.Fprintf(&b, "%6d\t%s\n", i+1, line)
	}
	if start > total {
		return "", 0, 0, total
	}
	if end < total && !explicitLimit {
		return b.String(), end, end, total
	}
	return b.String(), end, 0, total
}

// assertRefWindows scans body over every window of lineGrid, at most trickle
// bytes per Read (0 reads whole), and checks each result against the reference.
func assertRefWindows(t *testing.T, body string, trickle int) {
	t.Helper()

	data := []byte(body)
	for _, g := range lineGrid {
		var r io.Reader = strings.NewReader(body)
		if trickle > 0 {
			r = trickled{r: r, n: trickle}
		}
		wantOut, wantLast, wantCut, wantTotal := refNumberLines(data, g.start, g.limit, g.maxBytes, g.explicit)
		w, err := numberLines(r, g.start, g.limit, g.maxBytes, g.explicit)
		require.NoError(t, err)
		assert.Equal(t, wantOut, w.out, "start=%d limit=%d bytes=%d explicit=%v", g.start, g.limit, g.maxBytes, g.explicit)
		assert.Equal(t, wantLast, w.lastEmitted)
		assert.Equal(t, wantCut, w.truncatedAt)
		assert.Equal(t, wantTotal, w.total)
		assert.Equal(t, hashBytes(data), w.hash) // every byte read is hashed
	}
}

// trickled hands out at most n bytes per Read.
type trickled struct {
	r io.Reader
	n int
}

func (t trickled) Read(p []byte) (int, error) {
	if len(p) > t.n {
		p = p[:t.n]
	}
	return t.r.Read(p)
}

// Runs serially, since it measures process-wide allocation.
func TestNumberLinesBoundedLine(t *testing.T) {
	// pins the memory invariant: a line far past any buffer is consumed in
	// pieces, so a window over it allocates the window, not the line
	const lineBytes = 64 << 20
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	r := io.MultiReader(
		strings.NewReader("head\n"),
		&byteStream{chunk: []byte("x"), remaining: lineBytes},
		strings.NewReader("\ntail\n"),
	)
	w, err := numberLines(r, 1, 10, 0, false)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)

	assert.Equal(t, 3, w.total)
	assert.Equal(t, 3, w.lastEmitted)
	assert.Zero(t, w.truncatedAt)
	assert.Contains(t, w.out, "     1\thead\n")
	capped := strings.Repeat("x", MaxLineRunes)
	assert.Contains(t, w.out, "     2\t"+capped+" ... [line truncated, +")
	assert.NotContains(t, w.out, capped+"x") // nothing past the cap survived
	assert.Contains(t, w.out, "     3\ttail\n")
	// a buffered line would allocate the whole 64 MB plus growth; the window,
	// the read chunk and the kept head stay far below that
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(16<<20), "bytes allocated")
}

// byteStream yields remaining copies of chunk without holding them.
type byteStream struct {
	chunk     []byte
	remaining int64
}

func (s *byteStream) Read(p []byte) (int, error) {
	if s.remaining <= 0 {
		return 0, io.EOF
	}
	n := 0
	for s.remaining > 0 && len(p)-n >= len(s.chunk) {
		n += copy(p[n:], s.chunk)
		s.remaining--
	}
	return n, nil
}
