package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// RelaxJSON blanks out the two things hand edited configuration files carry that
// encoding/json rejects: // line comments and trailing commas. String literals
// are left untouched.
//
// Blanked rather than removed, so every byte offset still refers to the same
// place in the original file and a later syntax error can be reported against
// what the user actually wrote.
func RelaxJSON(data []byte) []byte {
	out, _ := RelaxJSONReport(data)
	return out
}

// RelaxJSONReport relaxes data like RelaxJSON and reports whether any // line
// comment was blanked, so a caller can warn about lost comments specifically
// instead of inferring them from any change.
func RelaxJSONReport(data []byte) (out []byte, hasComments bool) {
	out = bytes.Clone(data)
	hasComments = blankComments(out)
	blankTrailingCommas(out)
	return out, hasComments
}

// RelaxedObject relaxes raw like RelaxJSON and applies the document shape rule
// every settings loader shares: blank or comment-only content returns (nil,
// nil), so a caller treats the file as an absent layer. Any other top-level
// value that is not an object returns an error naming path, at the value's
// position. Content after the opening brace may still fail to decode.
func RelaxedObject(path string, raw []byte) ([]byte, error) {
	data := RelaxJSON(raw)
	start := firstNonSpace(data)
	if start < 0 {
		return nil, nil // blank or comment-only content behaves as an absent file
	}
	if data[start] == '{' {
		return data, nil
	}
	return nil, JSONError(path, data, nonObjectError(data))
}

// nonObjectError builds the shape refusal for a document whose top-level value
// is not an object, positioned at that value. Callers wrap it with JSONError
// to name the file.
func nonObjectError(data []byte) error {
	start := firstNonSpace(data)
	return &offsetError{
		msg:    "expected a JSON object at the top level, found " + jsonValueName(data[start:]),
		offset: int64(start),
	}
}

// firstNonSpace returns data's first byte offset that is not whitespace, or -1.
func firstNonSpace(data []byte) int {
	return bytes.IndexFunc(data, func(r rune) bool { return !unicode.IsSpace(r) })
}

// jsonValueName names the kind of v's leading JSON value for error messages.
func jsonValueName(v []byte) string {
	switch c := v[0]; {
	case c == '[':
		return "an array"
	case c == '"':
		return "a string"
	case c == '-' || (c >= '0' && c <= '9'):
		return "a number"
	case bytes.HasPrefix(v, []byte("null")):
		return "null"
	case c == 't' || c == 'f':
		return "a boolean"
	default:
		return "something that is not JSON"
	}
}

// blankComments overwrites // line comments with spaces, reporting whether any
// were found.
func blankComments(b []byte) bool {
	var inString, escaped, found bool
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case inString:
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
		case c == '"':
			inString = true
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			found = true
			for ; i < len(b) && b[i] != '\n'; i++ {
				b[i] = ' '
			}
		}
	}
	return found
}

// blankTrailingCommas overwrites a comma followed only by whitespace and a
// closing bracket. Comments are blanked first, so whitespace is all that can
// intervene.
func blankTrailingCommas(b []byte) {
	var inString, escaped bool
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case inString:
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
		case c == '"':
			inString = true
		case c == ',':
			j := i + 1
			for j < len(b) && (b[j] == ' ' || b[j] == '\t' || b[j] == '\r' || b[j] == '\n') {
				j++
			}
			if j < len(b) && (b[j] == '}' || b[j] == ']') {
				b[i] = ' '
			}
		}
	}
}

// JSONError returns err annotated with the file, line and column it happened
// at, plus the offending source line, so a malformed configuration file says
// where to look. Secret values on that line are masked, making the result safe
// to print or log.
func JSONError(path string, data []byte, err error) error {
	offset, ok := jsonErrorOffset(err)
	if !ok {
		return fmt.Errorf("%s: %w", path, err)
	}
	line, col, text, start := locate(data, offset)
	// the relaxed bytes share raw's offsets and blank comments, so the pending
	// scan reads the same token stream the decode did
	pending := secretValuePending(RelaxJSON(data)[:start])
	return fmt.Errorf("%s:%d:%d: %w\n    %s\n    %s^",
		path, line, col, err, redactSecretLine(text, pending), strings.Repeat(" ", max(col-1, 0)))
}

// secretKeys are JSON keys whose values must never appear in echoed source lines.
var secretKeys = []string{"apiKey", "token", "secret"}

// redactedMask is what a secret value is replaced with.
const redactedMask = `[redacted]`

// isSecretKey reports whether name spells a known-secret key. The comparison
// is case-insensitive, matching how encoding/json binds struct fields, so a
// variant spelling still carries the credential.
func isSecretKey(name string) bool {
	return slices.ContainsFunc(secretKeys, func(k string) bool { return strings.EqualFold(k, name) })
}

// redactSecretLine masks the value of every known-secret key on the line, so a
// malformed file's echoed source cannot leak credentials into logs. Minified
// files carry many members per line, so keys are matched anywhere on it.
// valuePending says the line begins the value of a key named on an earlier
// line, so the line's leading value is masked too.
func redactSecretLine(line string, valuePending bool) string {
	var b strings.Builder
	i := 0
	if valuePending {
		if start, end, ok := valueSpan(line, 0); ok {
			b.WriteString(line[:start])
			b.WriteString(redactedMask)
			i = end
		}
	}
	for i < len(line) {
		if line[i] != '"' {
			b.WriteByte(line[i])
			i++
			continue
		}
		start, end, ok := secretValueSpan(line, i)
		if !ok {
			b.WriteByte(line[i])
			i++
			continue
		}
		b.WriteString(line[i:start])
		b.WriteString(redactedMask)
		i = end
	}
	return b.String()
}

// secretValuePending reports whether the document before a line leaves a
// known-secret key's value outstanding: the key dangles after its name and
// optional colon, or its string value is still open across the line break.
// The value then begins or continues on the line a syntax error reports, so
// the redactor masks that line's leading value too.
func secretValuePending(data []byte) bool {
	s := string(data)
	var inString, escaped, inSecret, pending bool
	var sigil, openSigil byte // last significant byte outside strings, and the one before an open
	content := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
				switch {
				case inSecret:
					pending = false // the secret's string value completed
				case openSigil != ':':
					pending = isSecretKey(s[content:i])
				}
				inSecret = false
				sigil = '"'
			}
			continue
		}
		switch c {
		case '"':
			inString, openSigil, inSecret = true, sigil, pending
			content = i + 1
		case ':':
			sigil = c
		case ' ', '\t', '\r', '\n':
			// blanks leave the outstanding state alone
		default:
			pending = false
			sigil = c
		}
	}
	return pending
}

// secretValueSpan reports the span of text to mask for a known-secret key whose
// quoted name starts at line[i]. The name must sit in key position: a quote
// directly following a colon is a value that merely spells a key name, as in
// "model": "token", so it is left alone. A string value is masked exactly.
// Anything else, or a missing colon, leaves the value's end unknown and masks
// the rest of the line. ok is false when there is no value to hide.
func secretValueSpan(line string, i int) (start, end int, ok bool) {
	if p := prevNonBlank(line, i); p >= 0 && line[p] == ':' {
		return 0, 0, false // value position: a string spelling a key name
	}
	quote := strings.IndexByte(line[i+1:], '"')
	if quote < 0 || !isSecretKey(line[i+1:i+1+quote]) {
		return 0, 0, false
	}

	j := skipSpace(line, i+quote+2) // just past the closing quote of the name
	if j >= len(line) {
		return 0, 0, false // nothing follows the key on this line
	}
	if line[j] != ':' { // a broken pair hides everything after the name
		return j, len(line), true
	}
	return valueSpan(line, j+1)
}

// valueSpan reports the span of text to mask for the value starting at
// line[i]: a closed string exactly, anything else to the end of the line,
// since a bare or broken value has no reliable end. ok is false when the line
// ends before any value begins.
func valueSpan(line string, i int) (start, end int, ok bool) {
	start = skipSpace(line, i)
	if start >= len(line) {
		return 0, 0, false // nothing follows the colon on this line
	}
	if line[start] != '"' { // a bare value has no reliable end
		return start, len(line), true
	}
	for j := start + 1; j < len(line); j++ {
		switch line[j] {
		case '\\':
			j++
		case '"':
			return start, j + 1, true
		}
	}
	return start, len(line), true // the string never closes
}

// skipSpace returns the index of the first byte at or after i that is not blank.
func skipSpace(line string, i int) int {
	for ; i < len(line); i++ {
		if line[i] != ' ' && line[i] != '\t' && line[i] != '\r' {
			return i
		}
	}
	return i
}

// prevNonBlank returns the index of the closest byte before i that is not blank,
// or -1 at the line's start.
func prevNonBlank(line string, i int) int {
	for i--; i >= 0; i-- {
		if line[i] != ' ' && line[i] != '\t' && line[i] != '\r' {
			return i
		}
	}
	return -1
}

// offsetError marks a message that belongs at a known byte offset of the source
// document, letting JSONError report line and column for errors it constructs.
type offsetError struct {
	msg    string
	offset int64
}

func (e *offsetError) Error() string { return e.msg }

// jsonErrorOffset returns the byte offset an encoding/json error carries.
func jsonErrorOffset(err error) (int64, bool) {
	var oe *offsetError
	if errors.As(err, &oe) {
		return oe.offset, true
	}
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return syntax.Offset, true
	}
	var typ *json.UnmarshalTypeError
	if errors.As(err, &typ) {
		return typ.Offset, true
	}
	return 0, false
}

// locate converts a byte offset into a one based line and column, that line's
// text, and the offset where the line begins.
func locate(data []byte, offset int64) (line, col int, text string, start int) {
	if offset > int64(len(data)) {
		offset = int64(len(data))
	} else if offset < 0 {
		offset = 0
	}
	before := data[:offset]
	line = bytes.Count(before, []byte("\n")) + 1
	start = bytes.LastIndexByte(before, '\n') + 1
	col = int(offset) - start + 1

	rest := data[start:]
	if end := bytes.IndexByte(rest, '\n'); end >= 0 {
		rest = rest[:end]
	}
	return line, col, strings.TrimRight(string(rest), "\r"), start
}

// DuplicateKeys returns the dotted paths of object keys that appear more than
// once. encoding/json keeps the last silently, so a duplicated key is a setting
// that looks applied and is not.
func DuplicateKeys(data []byte) []string {
	dec := json.NewDecoder(bytes.NewReader(data))
	var dup []string
	if err := walkDuplicates(dec, "", &dup); err != nil {
		return nil // a malformed file is reported by the decode, not here
	}
	return dup
}

// walkDuplicates consumes exactly one JSON value, recording repeated keys.
func walkDuplicates(dec *json.Decoder, path string, dup *[]string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // a scalar consumes itself
	}

	switch delim {
	case '{':
		seen := make(map[string]bool)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := keyTok.(string)
			child := join(path, key)
			if seen[key] {
				*dup = append(*dup, child)
			}
			seen[key] = true
			if err := walkDuplicates(dec, child, dup); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := walkDuplicates(dec, path+"[]", dup); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token() // the closing delimiter
	return err
}
