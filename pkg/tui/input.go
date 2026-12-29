package tui

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type keyType int

const (
	keyIgnore keyType = iota
	keyRune
	keyPaste
	keyEnter
	keyNewline
	keyBackspace
	keyDelete
	keyLeft
	keyRight
	keyUp
	keyDown
	keyWordLeft
	keyWordRight
	keyHome
	keyEnd
	keyKillToEnd
	keyKillLine
	keyKillWord
	keyUndo // Ctrl+Y: restore the buffer of the last Clear or kill
	keyInterrupt
	keyEOF
	keyRedraw
	keySuspend
	keyPageUp
	keyPageDown
	keyCursorReport
	keyStatusReport // DSR reply (CSI 0 n): the terminal has caught up
	keyColorReport  // OSC 11 reply: the terminal's default background color
	keyDeviceAttrs  // DA1 reply (CSI ... c), used only to fence an earlier query
	keyEscape
	keyTab
	keyBackTab
	keyReverseSearch
	keyAltUp          // Alt+↑ recalls the newest queued prompt into the editor (ControlRecallQueued)
	keyClipboardPaste // Ctrl+V: probe the clipboard for an image (ControlClipboardImage)
	keyShiftLeft      // Shift+←: the backward permission-mode control (ControlModeCycleBack)
	keyShiftRight     // Shift+→: the forward permission-mode control (ControlModeCycle)
	keyPickerCopy     // Ctrl+X: copy the highlighted picker row (ControlCopySelection)
)

// key is one decoded input event.
type key struct {
	typ     keyType
	text    string // literal text for keyRune and keyPaste, payload for keyColorReport
	row     int    // reported cursor row for keyCursorReport
	partial bool   // keyPaste delivered at the bracketed cap, its tail is still arriving
	phys    string // canonical physical key name for a configurable line-ending key, else ""
}

const (
	readChunk     = 1024 // bytes read from the source per call
	escByte       = 0x1b
	belByte       = 0x07
	maxControlLen = 1024 // a CSI longer than this without a final byte is dropped as truncated
)

// maxPasteLen bounds an unterminated paste. On reaching it the body so far is
// delivered rather than held forever. Far above tcell's cap because applyKey
// turns anything over pasteThreshold into a placeholder, so large pastes are supported.
const maxPasteLen = 4 << 20

// bulkRun is the text volume above which held unbracketed keystrokes flush as
// one keyPaste, aligned with pasteThreshold so both transports agree on size
const bulkRun = pasteThreshold

var (
	pasteStartBytes = []byte(pasteStart)
	pasteEndBytes   = []byte(pasteEnd)
)

// escTimeout is how long a lone escape byte is held before it is reported as
// keyEscape rather than the start of a longer sequence.
const escTimeout = 50 * time.Millisecond

// bulkStall is how long a held bulk run waits out silence before flushing as
// one paste. Below escTimeout so completed runs deliver promptly; chunk gaps
// inside an in-flight paste stay well under it.
const bulkStall = 20 * time.Millisecond

// resetTimer drains any unreceived tick before re-arming t for d: a stale fire
// must never resurface as fresh after the Reset.
func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

// physNames records the canonical name of a configurable line-ending control byte.
var physNames = map[byte]string{
	0x0a: physNameCtrlJ,
	0x0d: physNameEnter,
}

// controlKeys maps single control bytes to their editing action.
var controlKeys = map[byte]keyType{
	0x01: keyHome,
	0x02: keyLeft,
	0x03: keyInterrupt,
	0x04: keyEOF,
	0x05: keyEnd,
	0x06: keyRight,
	0x08: keyBackspace,
	0x0a: keyNewline,
	0x0b: keyKillToEnd,
	0x0c: keyRedraw,
	0x0d: keyEnter,
	0x0e: keyDown,
	0x10: keyUp,
	0x12: keyReverseSearch,  // Ctrl+R
	0x15: keyKillLine,       // Ctrl+U
	0x16: keyClipboardPaste, // Ctrl+V
	0x17: keyKillWord,
	0x18: keyPickerCopy, // Ctrl+X
	0x19: keyUndo,       // Ctrl+Y
	0x1a: keySuspend,
	0x7f: keyBackspace,
	0x09: keyTab,
}

// decodeKey decodes the first key in b. ok is false when b holds only part of a
// sequence and more input is needed.
func decodeKey(b []byte) (key, int, bool) { return decodeKeyFrom(b, 0) }

// decodeKeyFrom is decodeKey plus a hint: pasteFrom bytes at the start of an in-progress paste
// body are already known to hold no terminator. Still pure: the offset is just another input.
func decodeKeyFrom(b []byte, pasteFrom int) (k key, n int, ok bool) {
	if len(b) == 0 {
		return key{}, 0, false
	} else if b[0] == escByte {
		return decodeEscape(b, pasteFrom)
	} else if t, found := controlKeys[b[0]]; found {
		k := key{typ: t, phys: physNames[b[0]]}
		return k, 1, true
	} else if b[0] < 0x20 {
		return key{typ: keyIgnore}, 1, true
	}
	r, size := utf8.DecodeRune(b)
	if r == utf8.RuneError && size <= 1 && !utf8.FullRune(b) {
		return key{}, 0, false // partial multi byte rune
	}
	return key{typ: keyRune, text: string(b[:size])}, size, true
}

func decodeEscape(b []byte, pasteFrom int) (key, int, bool) {
	if len(b) < 2 {
		return key{}, 0, false
	}
	switch b[1] {
	case '[':
		return decodeCSI(b, pasteFrom)
	case ']':
		return decodeOSC(b)
	case '_':
		return decodeAPC(b)
	case 'P', 'X', '^':
		// DCS, SOS, PM: string sequences whose payload is never editor input,
		// consumed whole for the same reason as APC
		return consumeToST(b)
	case 'O':
		if len(b) < 3 {
			return key{}, 0, false // SS3 is a fixed three bytes
		}
		if b[2] == escByte {
			return key{typ: keyIgnore}, 2, true // ESC aborts, leave it for the next decode
		}
		k := key{typ: ss3Key(b[2])}
		if k.typ == keyEnter {
			k.phys = physNameEnter // keypad enter is the same physical key as Enter
		}
		return k, 3, true
	case 0x0d, 0x0a:
		return key{typ: keyNewline, phys: physNameAltEnter}, 2, true // alt+enter
	case 'b':
		return key{typ: keyWordLeft}, 2, true
	case 'f':
		return key{typ: keyWordRight}, 2, true
	case 0x7f:
		return key{typ: keyKillWord}, 2, true
	default:
		// unrecognized prefix: drop the Esc, decode the second byte on its own
		return key{typ: keyIgnore}, 1, true
	}
}

func decodeCSI(b []byte, pasteFrom int) (key, int, bool) {
	i := 2
	for i < len(b) && b[i] != escByte && (b[i] < 0x40 || b[i] > 0x7e) {
		if i >= maxControlLen {
			return key{typ: keyIgnore}, i, true // cap reached, resync at the next byte
		}
		i++
	}
	if i >= len(b) {
		return key{}, 0, false // incomplete: wait for the final byte
	}
	if b[i] == escByte {
		return key{typ: keyIgnore}, i, true // ESC aborts, resync at the next byte
	}
	params, final, n := string(b[2:i]), b[i], i+1

	switch final {
	case 'A', 'B', 'C', 'D':
		return key{typ: arrowKey(final, params)}, n, true
	case 'H':
		return key{typ: keyHome}, n, true
	case 'F':
		return key{typ: keyEnd}, n, true
	case 'R':
		row, _, _ := strings.Cut(params, ";")
		v, err := strconv.Atoi(row)
		if err != nil {
			return key{typ: keyIgnore}, n, true
		}
		return key{typ: keyCursorReport, row: v}, n, true
	case 'c':
		return key{typ: keyDeviceAttrs}, n, true
	case 'n':
		if params == "0" { // DSR "no malfunction": answers statusQuery
			return key{typ: keyStatusReport}, n, true
		}
		return key{typ: keyIgnore}, n, true
	case '~':
		return decodeTilde(b, params, n, pasteFrom)
	case 'Z':
		if field, _, _ := strings.Cut(params, ";"); field == "" || field == "1" {
			return key{typ: keyBackTab}, n, true
		}
		return key{typ: keyIgnore}, n, true
	default:
		return key{typ: keyIgnore}, n, true
	}
}

// decodeOSC decodes an OSC reply, terminated by BEL or ST. Only the OSC 11
// background answer is reported. Every other OSC is swallowed so a reply to a
// query we never made cannot leak into the editor as runes.
func decodeOSC(b []byte) (key, int, bool) {
	for i := 2; i < len(b); i++ {
		switch {
		case b[i] == belByte:
			return oscKey(string(b[2:i])), i + 1, true
		case b[i] == escByte:
			if i+1 >= len(b) {
				return key{}, 0, false // ST may still be forming
			} else if b[i+1] != '\\' {
				return key{typ: keyIgnore}, i, true // ESC aborts, resync at that byte
			}
			return oscKey(string(b[2:i])), i + 2, true
		case i >= maxControlLen:
			return key{typ: keyIgnore}, i, true // cap reached, resync at the next byte
		}
	}
	return key{}, 0, false // incomplete: wait for the terminator
}

// oscKey returns the color report an OSC 11 payload carries, else keyIgnore.
func oscKey(payload string) key {
	if spec, ok := strings.CutPrefix(payload, "11;"); ok {
		return key{typ: keyColorReport, text: spec}
	}
	return key{typ: keyIgnore}
}

// decodeAPC consumes an application-programming-command (ESC _ ... ST) whole.
// Nothing inside one is editor input, so an unhandled sequence must never
// decode as runes.
func decodeAPC(b []byte) (key, int, bool) { return consumeToST(b) }

// consumeToST scans a string sequence opened at b[1] for its ST terminator and
// swallows it whole. A bare ESC aborts and resyncs at that byte, and the scan
// caps at maxControlLen so a stalled sequence cannot absorb the stream.
func consumeToST(b []byte) (key, int, bool) {
	for i := 2; i < len(b); i++ {
		switch {
		case b[i] == escByte:
			if i+1 >= len(b) {
				return key{}, 0, false // ST may still be forming
			} else if b[i+1] != '\\' {
				return key{typ: keyIgnore}, i, true // ESC aborts, resync at that byte
			}
			return key{typ: keyIgnore}, i + 2, true
		case i >= maxControlLen:
			return key{typ: keyIgnore}, i, true // cap reached, resync at the next byte
		}
	}
	return key{}, 0, false // incomplete: wait for the terminator
}

func decodeTilde(b []byte, params string, n int, pasteFrom int) (key, int, bool) {
	code, _, _ := strings.Cut(params, ";")
	switch code {
	case "1", "7":
		return key{typ: keyHome}, n, true
	case "3":
		return key{typ: keyDelete}, n, true
	case "4", "8":
		return key{typ: keyEnd}, n, true
	case "5":
		return key{typ: keyPageUp}, n, true
	case "6":
		return key{typ: keyPageDown}, n, true
	case "200":
		pasteFrom = min(max(pasteFrom, 0), max(len(b)-n, 0)) // clamp an out-of-range hint
		end := bytes.Index(b[n+pasteFrom:], pasteEndBytes)
		if end < 0 {
			if len(b)-n >= maxPasteLen {
				// deliver the capped body minus the bytes that could still begin the
				// terminator: a head split here must survive into the overflow scan.
				// partial tells the reader its tail is still in flight
				hold := len(b) - len(pasteEnd) + 1
				return key{typ: keyPaste, text: string(b[n:hold]), partial: true}, hold, true
			}
			return key{}, 0, false // wait for more of the body
		}
		termAt := n + pasteFrom + end
		return key{typ: keyPaste, text: string(b[n:termAt])}, termAt + len(pasteEnd), true
	default:
		return key{typ: keyIgnore}, n, true
	}
}

// modifier bits in tcell's CSI parameter encoding (the value is 1 + bitmask).
const (
	modShift = 1 << iota // shift: never promotes word movement, claims ←/→ as mode controls
	modAlt               // alt: Alt+↑ recalls, and with ctrl promotes to word movement
	modCtrl              // ctrl: promotes arrows to word movement
	modMeta              // meta: modeled but unused here
)

// csiModifier parses the second field of a CSI params string into tcell's raw
// modifier bitmask (the value minus its leading 1), masked to the modeled bits so
// a stray high value cannot alias into Ctrl or Alt.
func csiModifier(params string) int {
	_, rest, _ := strings.Cut(params, ";")
	if rest == "" {
		return 0 // no modifier field: plain key
	}
	field, _, _ := strings.Cut(rest, ";")   // drop any fields after the modifier
	modStr, _, _ := strings.Cut(field, ":") // drop sub-parameters (CSI u)
	v, err := strconv.Atoi(modStr)
	if err != nil || v < 2 {
		return 0 // malformed or unmodified
	}
	const modeled = modShift | modAlt | modCtrl | modMeta
	return (v - 1) & modeled
}

// ss3Key maps an SS3 final byte to a key. Only the safe subset is mapped: tcell
// would give PC-keypad navigation for p-y, but we never emit DECKPAM so they are
// unreachable here, and mapping them could turn an inert key into a wrong action.
func ss3Key(final byte) keyType {
	switch final {
	case 'A', 'B', 'C', 'D':
		return arrowKey(final, "")
	case 'H':
		return keyHome
	case 'F':
		return keyEnd
	case 'M':
		return keyEnter // keypad enter
	default:
		return keyIgnore
	}
}

// arrowKey maps a final byte to a movement, promoting to word movement when the
// parameters carry a ctrl or alt modifier, and to the mode controls on shift.
func arrowKey(final byte, params string) keyType {
	mod := csiModifier(params)
	switch final {
	case 'A':
		if mod&modAlt != 0 { // Alt+↑ recalls the newest queued prompt
			return keyAltUp
		}
		return keyUp
	case 'B':
		return keyDown
	case 'C', 'D':
		if mod&(modCtrl|modAlt) != 0 {
			if final == 'C' {
				return keyWordRight
			}
			return keyWordLeft
		}
		if mod&modShift != 0 { // Shift+←/→: out-of-band permission-mode controls
			if final == 'C' {
				return keyShiftRight
			}
			return keyShiftLeft
		}
		if final == 'C' {
			return keyRight
		}
		return keyLeft
	default:
		return keyIgnore
	}
}

// inputReader decodes keys from a terminal in raw mode. Cursor position and
// status reports are delivered separately so a query cannot swallow a keystroke.
type inputReader struct {
	src      io.Reader
	keys     chan key
	reads    chan readResult // source chunks, closed when the read pump ends
	reports  chan int        // never closed: cursorRow polls it, so it needs no end signal
	status   chan struct{}   // DSR replies answering the resize barrier probe
	colors   chan string     // OSC 11 background answers
	attrs    chan struct{}   // DA1 replies, the fence behind an OSC 11 query
	stop     chan struct{}   // closed by abort: ends run and the read pump
	stopOnce sync.Once
	stall    time.Duration // held bulk run's quiet window, zero takes bulkStall
}

func newInputReader(src io.Reader) *inputReader {
	return &inputReader{
		src:     src,
		keys:    make(chan key, 64),
		reads:   make(chan readResult, 1),
		reports: make(chan int, 4),
		status:  make(chan struct{}, 4),
		colors:  make(chan string, 1),
		attrs:   make(chan struct{}, 1),
		stop:    make(chan struct{}),
	}
}

// abort ends run and its read pump at their next channel boundary. A read
// parked on the source is freed by expiring the source's read deadline, not
// by abort.
func (r *inputReader) abort() {
	r.stopOnce.Do(func() { close(r.stop) })
}

// dropPasteTail discards the remainder of a capped paste body, reporting whether
// its terminator was reached. The bytes that could still begin one are kept.
func dropPasteTail(buf []byte) ([]byte, bool) {
	if i := bytes.Index(buf, pasteEndBytes); i >= 0 {
		return buf[i+len(pasteEndBytes):], true
	}
	return buf[max(len(buf)-len(pasteEnd)+1, 0):], false
}

// pendingPasteStart reports whether b could still grow into a bracketed-paste
// start: the complete ESC[200~ header, or any strict prefix of one longer than
// a bare escape byte (a lone Esc keeps its own timeout so it stays reportable).
func pendingPasteStart(b []byte) bool {
	if bytes.HasPrefix(b, pasteStartBytes) {
		return true
	}
	return len(b) > 1 && bytes.HasPrefix(pasteStartBytes, b)
}

// readResult is one chunk from the source, or the failure that ended it.
type readResult struct {
	data []byte
	err  error
}

// run decodes until the source ends or abort fires, then closes keys. A
// genuine Ctrl+D byte (0x04) is decoded as keyEOF, and a closed input stream
// emits no keystroke: readers stop on the channel close alone, so an external
// EOF never races with typed input as an editing key.
//
// A lone escape byte is indistinguishable from the start of a longer sequence
// until either more bytes arrive or enough time passes, so it is held for
// escTimeout before being reported as keyEscape. A viable bracketed-paste start
// (the header, or any prefix of one) holds without arming that timer: its tail
// can stall mid-delivery on slow links.
//
// A bulk run that reaches maxPasteLen is delivered as one paste, and its tail
// drops until the run goes quiet for bulkStall. An unbracketed paste has no
// terminator to match, so decoding the tail as ordinary keys would let a pasted
// \r submit mid-paste.
func (r *inputReader) run() {
	defer close(r.keys)
	defer close(r.status)
	defer close(r.colors)
	defer close(r.attrs)

	go r.pump()

	var buf []byte
	var pasteScanned int   // bytes of an in-progress paste body already known to hold no terminator
	var pasteOverflow bool // a capped bracketed paste: its tail drops up to the terminator
	var bulkOverflow bool  // a capped bulk run: its tail drops until the run goes quiet
	stall := bulkStall
	if r.stall > 0 {
		stall = r.stall
	}
	timer := time.NewTimer(escTimeout) // holds a lone escape byte before keyEscape
	flusher := time.NewTimer(stall)    // flushes a held bulk run after its stall window

	// held text keys, enter included so pasted CR cannot submit mid-run
	// over bulkRun flushes as one keyPaste, under it typing replays as-is
	var pending []key
	var pendingBytes int
	flushText := func() {
		if len(pending) == 0 {
			return
		}
		if pendingBytes >= bulkRun {
			// join as literal bytes, enter as \r and newline as \n so CRLF folds to
			// one break like any paste body
			var b strings.Builder
			for _, k := range pending {
				switch k.typ {
				case keyEnter:
					b.WriteByte('\r')
				case keyNewline:
					b.WriteByte('\n')
				default:
					b.WriteString(k.text)
				}
			}
			r.emit(key{typ: keyPaste, text: b.String()})
		} else {
			for _, k := range pending {
				r.emit(k)
			}
		}
		pending, pendingBytes = nil, 0
	}

	for {
		for {
			if pasteOverflow {
				var done bool
				buf, done = dropPasteTail(buf)
				if !done {
					break // still inside the capped body, nothing here decodes as a key
				}
				pasteOverflow = false
			} else if bulkOverflow {
				// no terminator to match: the tail drops whole, a raw Ctrl+C included,
				// until the stall ends it
				buf = nil
				break
			}
			k, n, ok := decodeKeyFrom(buf, pasteScanned)
			if !ok {
				break
			}
			buf = buf[n:]
			pasteScanned = 0 // any in-progress paste resolved (or was delivered at cap)
			pasteOverflow = k.partial
			switch k.typ {
			case keyRune, keyEnter, keyNewline:
				pending = append(pending, k)
				if k.typ == keyRune {
					pendingBytes += len(k.text)
				} else {
					pendingBytes++ // enter and newline each join as one body byte
				}
				if pendingBytes >= maxPasteLen {
					// no terminator here: cap like a bracketed paste, dropping the
					// tail until the run goes quiet so a pasted CR cannot submit
					flushText()
					bulkOverflow = true
				}
			default:
				if k.typ == keyInterrupt {
					// an abort discards the run: replayed first, the paste would make a
					// non-empty draft that turns Ctrl+C into a clear instead of an interrupt
					pending, pendingBytes = nil, 0
				} else {
					flushText()
				}
				r.emit(k)
			}
		}
		if len(buf) == 0 {
			buf = nil // drop the consumed backing array
		} else if bytes.HasPrefix(buf, pasteStartBytes) {
			// no terminator yet: only the last len(pasteEnd)-1 body bytes can still begin one
			pasteScanned = max(len(buf)-len(pasteStart)-len(pasteEnd)+1, 0)
		}

		var pendingEsc <-chan time.Time
		// not armed on bytes that may still become paste: a capped body can hide a split
		// terminator, and a viable start header can be a fragmented head whose drop would
		// turn the rest of the paste into ordinary keystrokes
		if len(buf) > 0 && buf[0] == escByte && !pasteOverflow && !pendingPasteStart(buf) {
			resetTimer(timer, escTimeout)
			pendingEsc = timer.C
		}
		// a held bulk run waits out back-to-back chunks: only a stall flushes it.
		// a capped tail holds the same way: only a stall ends the paste
		var pendingFlush <-chan time.Time
		switch {
		case len(buf) == 0 && (pendingBytes >= bulkRun || bulkOverflow):
			resetTimer(flusher, stall)
			pendingFlush = flusher.C
		case len(buf) == 0:
			flushText() // a typing-sized run replays at once, no stall window
		}

		select {
		case <-r.stop:
			return
		case res, ok := <-r.reads:
			if !ok {
				return // the pump ended without a final chunk, nothing left to decode
			}
			if pendingEsc != nil && !timer.Stop() {
				<-timer.C
			}
			if pendingFlush != nil && !flusher.Stop() {
				<-flusher.C
			}
			buf = append(buf, res.data...)
			if res.err != nil {
				flushText()  // deliver text read up to the close
				r.flush(buf) // deliver undecoded runes read up to the close
				return       // defer closes keys, stream end emits no editing keystroke
			}
		case <-pendingEsc:
			flushText() // held text precedes the dropped sequence
			if len(buf) == 1 {
				select {
				case r.keys <- key{typ: keyEscape}: // a genuine lone Esc
				case <-r.stop:
					return
				}
			}
			buf = nil // truncated sequence: drop it rather than leak its bytes as runes
			pasteScanned = 0
		case <-pendingFlush:
			flushText()
			bulkOverflow = false // the stall also ends a capped run's tail drop
		}
	}
}

// pump reads raw source chunks into reads until the source ends. It parks in a
// read while the source stays open past abort, and expiring the source's read
// deadline is what frees it then. Closing reads marks the pump's end.
func (r *inputReader) pump() {
	defer close(r.reads)
	for {
		chunk := make([]byte, readChunk)
		n, err := r.src.Read(chunk)
		select {
		case r.reads <- readResult{data: chunk[:n], err: err}:
		case <-r.stop:
			return
		}
		if err != nil {
			return
		}
	}
}

// emit routes a decoded key to the right consumer.
func (r *inputReader) emit(k key) {
	switch k.typ {
	case keyCursorReport:
		sendLatest(r.reports, k.row)
	case keyStatusReport:
		select {
		case r.status <- struct{}{}:
		default:
		}
	case keyColorReport:
		sendLatest(r.colors, k.text)
	case keyDeviceAttrs:
		select {
		case r.attrs <- struct{}{}:
		default:
		}
	case keyIgnore:
	default:
		select {
		case r.keys <- k:
		case <-r.stop:
		}
	}
}

// sendLatest leaves ch holding the newest value, dropping an older one to make room: a report
// describes the current state, so only the last one is true. Bounded (one drain, one retry)
// so the reader never spins. Single writer only, so a second would need its own lock.
func sendLatest[T any](ch chan T, v T) {
	select {
	case ch <- v:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- v:
	default:
	}
}

// flush reports a trailing lone escape that the source ended on.
func (r *inputReader) flush(buf []byte) {
	if len(buf) == 1 && buf[0] == escByte {
		select {
		case r.keys <- key{typ: keyEscape}:
		case <-r.stop:
		}
	}
}
