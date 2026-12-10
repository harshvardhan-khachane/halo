package main

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxTokenLen = 48

func isWordByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// eachWord calls fn for every identifier-like run of letters, digits and
// underscores in s. Runs longer than maxTokenLen (hashes, base64) are skipped.
func eachWord(s string, fn func(w string)) {
	i, n := 0, len(s)
	for i < n {
		c := s[i]
		if c < utf8.RuneSelf {
			if !isWordByte(c) {
				i++
				continue
			}
		} else {
			r, sz := utf8.DecodeRuneInString(s[i:])
			if !isWordRune(r) {
				i += sz
				continue
			}
		}
		start := i
		for i < n {
			c := s[i]
			if c < utf8.RuneSelf {
				if !isWordByte(c) {
					break
				}
				i++
				continue
			}
			r, sz := utf8.DecodeRuneInString(s[i:])
			if !isWordRune(r) {
				break
			}
			i += sz
		}
		if i-start <= maxTokenLen {
			fn(s[start:i])
		}
	}
}

// wordTerms turns one identifier into its search terms: the whole word
// (lowercased, underscores dropped, so parseConfig, parse_config and
// PARSE_CONFIG all become "parseconfig") and its parts ("parse", "config").
// HTTPServer splits as HTTP|Server. Parts shorter than two runes are dropped.
// The parts slice is reused, so callers that keep it must copy it.
func wordTerms(w string, parts []string) (string, []string) {
	parts = parts[:0]
	simple := true
	for i := 0; i < len(w); i++ {
		c := w[i]
		if c == '_' || c >= 'A' && c <= 'Z' || c >= utf8.RuneSelf {
			simple = false
			break
		}
	}
	if simple {
		if len(w) < 2 {
			return "", parts
		}
		return w, append(parts, w)
	}
	rs := []rune(w)
	start := 0
	flush := func(end int) {
		if end-start >= 2 {
			parts = append(parts, strings.ToLower(string(rs[start:end])))
		}
		start = end
	}
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if r == '_' {
			flush(i)
			start = i + 1
			continue
		}
		if i > start && unicode.IsUpper(r) {
			p := rs[i-1]
			if unicode.IsLower(p) || unicode.IsDigit(p) {
				flush(i)
			} else if unicode.IsUpper(p) && i+1 < len(rs) && unicode.IsLower(rs[i+1]) {
				flush(i)
			}
		}
	}
	flush(len(rs))
	whole := strings.ToLower(strings.ReplaceAll(w, "_", ""))
	if utf8.RuneCountInString(whole) < 2 {
		whole = ""
	}
	return whole, parts
}

// tokenize emits every term of s with its position. A compound identifier
// emits its whole form at the position of its first part, then one position
// per part, so phrase queries work on parts. Returns positions used.
func tokenize(s string, fn func(term string, pos int)) int {
	pos := 0
	var parts []string
	eachWord(s, func(w string) {
		var whole string
		whole, parts = wordTerms(w, parts)
		if whole == "" && len(parts) == 0 {
			return
		}
		if whole != "" {
			fn(whole, pos)
		}
		if len(parts) == 0 || len(parts) == 1 && parts[0] == whole {
			pos++
			return
		}
		for _, p := range parts {
			fn(p, pos)
			pos++
		}
	})
	return pos
}

// phraseTerms is the position-advancing term stream of s, used to match
// quoted phrases against body positions.
func phraseTerms(s string) []string {
	var out []string
	eachWord(s, func(w string) {
		whole, parts := wordTerms(w, nil)
		if len(parts) == 0 {
			if whole != "" {
				out = append(out, whole)
			}
			return
		}
		out = append(out, parts...)
	})
	return out
}

func wordsOf(s string) []string {
	var out []string
	eachWord(s, func(w string) { out = append(out, w) })
	return out
}

// normName folds a symbol or file name for exact-match comparisons.
func normName(s string) string {
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			b = append(b, c+32)
		case c == '_' || c == '-' || c == ' ' || c == '.':
		default:
			b = append(b, c)
		}
	}
	return string(b)
}

func lowerByte(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 32
	}
	return c
}

// atBoundary reports whether a match starting at s[i] begins a word or a
// camelCase hump, so "config" matches parseConfig but "go" skips "algorithm".
func atBoundary(s string, i int) bool {
	if i == 0 {
		return true
	}
	p := s[i-1]
	if p >= utf8.RuneSelf {
		r, _ := utf8.DecodeLastRuneInString(s[:i])
		return !isWordRune(r)
	}
	if !isWordByte(p) || p == '_' {
		return true
	}
	c := s[i]
	return (p >= 'a' && p <= 'z' || p >= '0' && p <= '9') && c >= 'A' && c <= 'Z'
}

// indexWord finds t (already lowercase) in s, ASCII case-insensitively,
// starting at a word boundary. Returns -1 if absent.
func indexWord(s, t string, from int) int {
	if len(t) == 0 {
		return -1
	}
	c0 := t[0]
	for i := from; i+len(t) <= len(s); i++ {
		if lowerByte(s[i]) != c0 {
			continue
		}
		j := 1
		for j < len(t) && lowerByte(s[i+j]) == t[j] {
			j++
		}
		if j == len(t) && atBoundary(s, i) {
			return i
		}
	}
	return -1
}

// markRanges returns the merged byte ranges of every boundary match of terms.
func markRanges(s string, terms []string) [][2]int {
	var rs [][2]int
	for _, t := range terms {
		for i := indexWord(s, t, 0); i >= 0; i = indexWord(s, t, i+1) {
			rs = append(rs, [2]int{i, i + len(t)})
		}
	}
	return mergeRanges(rs)
}

func mergeRanges(rs [][2]int) [][2]int {
	if len(rs) < 2 {
		return rs
	}
	for i := 1; i < len(rs); i++ {
		for j := i; j > 0 && rs[j][0] < rs[j-1][0]; j-- {
			rs[j], rs[j-1] = rs[j-1], rs[j]
		}
	}
	out := rs[:1]
	for _, r := range rs[1:] {
		l := &out[len(out)-1]
		if r[0] <= l[1] {
			if r[1] > l[1] {
				l[1] = r[1]
			}
			continue
		}
		out = append(out, r)
	}
	return out
}
