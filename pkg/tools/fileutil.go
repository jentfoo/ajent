package tools

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/jentfoo/ajent/pkg/img"
)

// fileKind discriminates what a probed path holds.
type fileKind int

const (
	fileText fileKind = iota
	fileBinary
	fileImage
)

// errNotRegular reports that a path is a pipe, device or socket rather than
// a readable file.
var errNotRegular = errors.New("not a regular file")

// specialFile reports a pipe, device or socket mode, whose open can block
// forever.
func specialFile(m os.FileMode) bool {
	return m&(os.ModeNamedPipe|os.ModeDevice|os.ModeSocket) != 0
}

// statRegular stats path, reporting the not-a-regular-file refusal when it
// names a pipe, device or socket. A failed stat returns no fi and no error; the
// open that follows reports a missing file.
func statRegular(path string) (os.FileInfo, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, nil
	}
	if specialFile(fi.Mode()) {
		return nil, &fs.PathError{Op: "open", Path: path, Err: errNotRegular}
	}
	return fi, nil
}

// refuseSpecial returns the open refusal for path when it names a pipe, device
// or socket, nil when it may be opened. Stat errors are left to the open that
// follows.
func refuseSpecial(path string) error {
	_, err := statRegular(path)
	return err
}

// openProbed opens path, refusing a special file, and classifies it from its
// first sniffLen bytes: a NUL byte there marks binary, a known image signature
// an image. The file comes back rewound to its start for the caller, who reads
// the content on the same handle the classification saw and closes it. A failed
// open, stat or sniff returns no file.
func openProbed(path string) (f *os.File, info os.FileInfo, kind fileKind, err error) {
	if err := refuseSpecial(path); err != nil {
		return nil, nil, fileText, err
	}
	f, err = os.Open(path)
	if err != nil {
		return nil, nil, fileText, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	if info, err = f.Stat(); err != nil {
		return nil, nil, fileText, err
	}
	head, err := readSniff(f)
	if err != nil {
		return nil, nil, fileText, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, nil, fileText, err
	}
	return f, info, detect(head), nil
}

const sniffLen = 8 << 10

// readSniff reads up to sniffLen bytes from r. A file shorter than the window
// ends the read rather than erroring.
func readSniff(r io.Reader) ([]byte, error) {
	head := make([]byte, sniffLen)
	n, err := io.ReadFull(r, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return head[:n], nil
}

// writePerm returns fi's permission bits, or 0o644 when fi is nil (a new file).
// Overwrites must not silently widen (or narrow) an owner-only mode like 0o600.
func writePerm(fi os.FileInfo) os.FileMode {
	if fi != nil {
		return fi.Mode().Perm()
	}
	return 0o644
}

// detect classifies a buffer as text, binary or image. The image check runs
// before the NUL scan: png, webp, bmp and tiff all carry NUL bytes in their
// headers, so the byte scan alone would call them binary.
func detect(data []byte) (out fileKind) {
	// png, webp and bmp all carry NUL bytes in their headers, so the sniff runs
	// first; the bare jpeg marker stands in for img.Sniff because a jpeg whose
	// frame header sits beyond the sniff window fails DecodeConfig, and 0xff 0xd8
	// cannot start text (look-alikes like "BMW ..." and sibling RIFF files stay out)
	if _, ok := img.Sniff(data); ok || (len(data) >= 2 && data[0] == 0xff && data[1] == 0xd8) {
		return fileImage
	}
	sniff := data
	if len(sniff) > sniffLen {
		sniff = sniff[:sniffLen]
	}
	if bytes.IndexByte(sniff, 0) >= 0 {
		return fileBinary
	}
	return fileText
}

// numberedLinePrefix is what numberLines writes ahead of every line: a six-wide
// line number and a tab.
const numberedLinePrefix = 7

// ReadBytes reports how many bytes a read of a measured file injects: its content
// plus the line-number prefix numberLines writes, bounded by the tool's line
// limit. It lets a caller size an injected read before running it. A measurement
// that skipped counting lines (one above the measure ceiling) reports its bytes
// alone.
func ReadBytes(m Measurement) int64 {
	lines := int64(m.Lines)
	if limit := int64(ReadFileLimit().Lines); limit > 0 && lines > limit {
		lines = limit
	}
	return m.Bytes + lines*numberedLinePrefix
}

// readChunk sizes the scanner's read buffer. A longer line is consumed in
// pieces, never held whole.
const readChunk = 64 << 10

// preCap bounds the bytes kept of any one line. MaxLineRunes runes occupy at
// most MaxLineRunes*utf8.UTFMax bytes, so capping the kept head of a longer
// line gives what capping the whole line would; the rest only counts toward
// the line's size.
const preCap = MaxLineRunes * utf8.UTFMax

// lineWindow is what one streaming pass over a text file yields for read.
type lineWindow struct {
	out         string // the numbered window, each line capped at MaxLineRunes
	lastEmitted int    // last line number shown, 0 when none was
	truncatedAt int    // first line a bound withheld, 0 when nothing was cut
	total       int    // lines in the file
	hash        string // sha256 of every byte read, hex, for the tracker
}

// numberLines streams r once and returns the line-numbered lines of its
// window, from start for up to limit of them and at most maxBytes when positive
// (always one line), each capped at MaxLineRunes, along with the file's whole
// line count and content hash. Only the window is kept. An explicitLimit
// reached counts as complete: leftover past it reports no truncation.
func numberLines(r io.Reader, start, limit, maxBytes int, explicitLimit bool) (lineWindow, error) {
	s := lineScanner{
		start: start, end: start + limit - 1, maxBytes: maxBytes, explicitLim: explicitLimit,
		h: sha256.New(), buf: make([]byte, readChunk), pre: make([]byte, 0, preCap),
	}
	return s.scan(io.TeeReader(r, s.h))
}

// lineScanner streams a text file once for read. It numbers the lines of one
// window while counting every line and hashing every byte to EOF, so the
// footer and the tracker learn what a whole-file read would have from the
// window alone. A line is never held whole past preCap.
type lineScanner struct {
	start, end  int // the window, 1-based and inclusive
	maxBytes    int
	explicitLim bool
	h           hash.Hash
	buf         []byte
	pre         []byte // kept head of the current line, up to preCap bytes
	size        int    // normalized bytes of the current line
	total       int    // lines completed so far
	lastEmitted int
	truncatedAt int
	pendingCR   bool // a chunk ended in \r: CRLF or content, the next byte decides
	b           strings.Builder
}

// scan drives the one pass over r, ending in the window it yields. A read
// error returns none.
func (s *lineScanner) scan(r io.Reader) (lineWindow, error) {
	for {
		n, err := r.Read(s.buf)
		if n > 0 {
			s.chunk(s.buf[:n])
		}
		if errors.Is(err, io.EOF) {
			return s.finish(), nil
		}
		if err != nil {
			return lineWindow{}, err
		}
	}
}

// chunk feeds one read. Lines split on \n and a \r before one drops as CRLF,
// while a \r ending the chunk waits for the next byte to decide which it is.
func (s *lineScanner) chunk(p []byte) {
	if s.pendingCR {
		s.pendingCR = false
		if p[0] != '\n' {
			s.add([]byte{'\r'}) // a lone \r is content
		}
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if p[len(p)-1] == '\r' {
				s.pendingCR = true
				p = p[:len(p)-1]
			}
			s.add(p)
			return
		}
		seg := p[:i]
		if len(seg) > 0 && seg[len(seg)-1] == '\r' {
			seg = seg[:len(seg)-1] // CRLF: the \r goes with its \n
		}
		s.add(seg)
		s.endLine()
		p = p[i+1:]
	}
}

// active reports whether the window shows the line accumulating and no bound
// has cut the window yet.
func (s *lineScanner) active() bool {
	return s.truncatedAt == 0 && s.total+1 >= s.start && s.total+1 <= s.end
}

// add folds p into the current line: its size always, its kept head only while
// the window shows the line.
func (s *lineScanner) add(p []byte) {
	s.size += len(p)
	if s.active() && len(s.pre) < preCap {
		s.pre = append(s.pre, p[:min(len(p), preCap-len(s.pre))]...)
	}
}

// endLine closes off the current line: counts it, and renders it while the
// window shows it.
func (s *lineScanner) endLine() {
	n := s.total + 1
	if s.active() {
		text := capLine(string(s.pre))
		if dropped := s.size - len(text); dropped > 0 { // capped: say what remains, offset cannot reach it
			// ceil to one decimal so a tiny remainder never reads "+0.0 KB"
			kb := math.Ceil(float64(dropped)*10/(1<<10)) / 10
			text += fmt.Sprintf(" ... [line truncated, +%.1f KB]", kb)
		}
		if s.b.Len() > 0 && s.maxBytes > 0 && s.b.Len()+len(text)+1 > s.maxBytes {
			s.lastEmitted, s.truncatedAt = n-1, n-1 // byte bound: whole lines only
		} else {
			fmt.Fprintf(&s.b, "%6d\t%s\n", n, text)
			s.lastEmitted = n
		}
	}
	s.total++
	s.pre = s.pre[:0]
	s.size = 0
}

// finish closes the pass at EOF: a held \r is content, an unterminated line
// still counts, and the window reports as a whole-file render would.
func (s *lineScanner) finish() lineWindow {
	if s.pendingCR {
		s.add([]byte{'\r'})
	}
	if s.size > 0 {
		s.endLine()
	}
	if s.truncatedAt == 0 { // the byte bound settled the report mid-window otherwise
		end := min(s.end, s.total)
		switch {
		case s.start > s.total: // offset past EOF: nothing shown
		case end < s.total && !s.explicitLim: // more lines remain past what was emitted
			s.lastEmitted, s.truncatedAt = end, end
		default:
			s.lastEmitted = end
		}
	}
	return lineWindow{
		out: s.b.String(), lastEmitted: s.lastEmitted, truncatedAt: s.truncatedAt,
		total: s.total, hash: hex.EncodeToString(s.h.Sum(nil)),
	}
}

// detectLineEnding returns the majority line ending of data: "\r\n" when CRLF
// pairs outnumber plain LF newlines, else "\n". A new or empty file gets LF.
func detectLineEnding(data []byte) string {
	var crlf, lf int
	for i := 0; i < len(data); i++ {
		if data[i] != '\n' {
			continue
		}
		if i > 0 && data[i-1] == '\r' {
			crlf++
		} else {
			lf++
		}
	}
	if crlf > lf {
		return "\r\n"
	}
	return "\n"
}

// normalizeToLF rewrites CRLF pairs to LF. A lone \r (legitimate mid-line in
// shell output) is left alone.
func normalizeToLF(s string) string {
	if !strings.Contains(s, "\r\n") {
		return s
	}
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// restoreLineEndings rewrites LF to ending so a write matches the document's
// existing line ending, always "\r\n" or "\n".
func restoreLineEndings(s, ending string) string {
	if ending == "\r\n" && strings.Contains(s, "\n") {
		return strings.ReplaceAll(s, "\n", "\r\n")
	}
	return s
}
