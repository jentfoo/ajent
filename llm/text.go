package llm

import "unicode/utf8"

// CutUTF8 cuts s to at most n bytes, dropping a partial trailing rune so the
// result stays valid UTF-8. n <= 0 returns the empty string.
func CutUTF8(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
