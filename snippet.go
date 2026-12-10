package main

import (
	"strings"
	"unicode/utf8"
)

// window cuts a display window of about width bytes out of line, starting a
// little before byte offset at. Indentation is dropped. It returns the text
// and the shift to subtract from a line offset to get a text offset.
func window(line string, at, width int) (string, int) { return windowStrip(line, at, width, -1) }

// windowStrip is window that drops only the first strip bytes of indentation
// (all of it when strip < 0), so context lines keep their relative indent.
func windowStrip(line string, at, width, strip int) (string, int) {
	ws := len(line) - len(strings.TrimLeft(line, " \t"))
	if strip >= 0 && strip < ws {
		ws = strip
	}
	start := ws
	if at-60 > ws {
		start = at - 60
	}
	for start < len(line) && !utf8.RuneStart(line[start]) {
		start++
	}
	end := min(len(line), start+width)
	for end < len(line) && end > start && !utf8.RuneStart(line[end]) {
		end--
	}
	text := strings.TrimRight(line[start:end], " \t\r")
	shift := start
	if start > ws {
		text = "…" + text
		shift -= len("…")
	}
	if end < len(line) {
		text += "…"
	}
	return text, shift
}

func u16len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

type numLine struct {
	n    int
	text string
}

func lineSpan(c string, from, to int) []numLine {
	var out []numLine
	ln := 0
	for rest := c; ; {
		var l string
		var more bool
		l, rest, more = strings.Cut(rest, "\n")
		ln++
		if ln >= from && ln <= to {
			out = append(out, numLine{ln, l})
		}
		if !more || ln >= to {
			break
		}
	}
	return out
}

// makeSnippet picks the line that matches the most query terms (definitions
// win ties) and returns it with a little context.
func makeSnippet(d *Doc, terms []string) ([]SnipLine, int) {
	c := d.Content
	code := d.Kind == KindCode
	var symLine map[int]bool
	if code && len(d.Symbols) > 0 {
		symLine = make(map[int]bool, len(d.Symbols))
		for _, s := range d.Symbols {
			symLine[s.Line] = true
		}
	}
	maxLine := 20000
	if code {
		maxLine = 2000
	}
	best, bestScore, bestAt := 0, 0, 0
	ln := 0
	for pos := 0; pos < len(c) && ln < 100000; {
		end := strings.IndexByte(c[pos:], '\n')
		if end < 0 {
			end = len(c)
		} else {
			end += pos
		}
		ln++
		if end > pos && end-pos <= maxLine && len(terms) > 0 {
			line := c[pos:end]
			sc, at := 0, -1
			for _, t := range terms {
				if i := indexWord(line, t, 0); i >= 0 {
					sc += 10 + len(t)
					if at < 0 || i < at {
						at = i
					}
				}
			}
			if sc > 0 {
				if symLine[ln] {
					sc += 8
				}
				if sc > bestScore {
					best, bestScore, bestAt = ln, sc, at
				}
			}
		}
		pos = end + 1
	}
	if best == 0 {
		return leadSnippet(d), 0
	}
	if code {
		var out []SnipLine
		span := lineSpan(c, best-1, best+1)
		strip := -1
		for _, l := range span {
			if strings.TrimSpace(l.text) != "" {
				ws := len(l.text) - len(strings.TrimLeft(l.text, " \t"))
				if strip < 0 || ws < strip {
					strip = ws
				}
			}
		}
		for _, l := range span {
			if l.n != best && strings.TrimSpace(l.text) == "" {
				continue
			}
			at := 0
			if l.n == best {
				at = bestAt
			}
			t, _ := windowStrip(l.text, at, 180, strip)
			out = append(out, SnipLine{N: l.n, Text: t})
		}
		return out, best
	}
	ls := lineSpan(c, best, best+1)
	t, _ := window(ls[0].text, bestAt, 280)
	out := []SnipLine{{N: best, Text: t}}
	if utf8.RuneCountInString(t) < 100 && len(ls) > 1 && strings.TrimSpace(ls[1].text) != "" {
		t2, _ := window(ls[1].text, 0, 200)
		out = append(out, SnipLine{N: best + 1, Text: t2})
	}
	return out, best
}

func leadSnippet(d *Doc) []SnipLine {
	want := 2
	if d.Kind == KindCode {
		want = 3
	}
	var out []SnipLine
	ln := 0
	for rest := d.Content; rest != "" && len(out) < want && ln < 400; {
		var l string
		l, rest, _ = strings.Cut(rest, "\n")
		ln++
		if strings.TrimSpace(l) == "" || d.Kind == KindWeb && strings.TrimSpace(l) == d.Title {
			continue
		}
		t, _ := window(l, 0, 220)
		out = append(out, SnipLine{N: ln, Text: t})
	}
	return out
}

func regexSnippet(content string, locs [][]int, maxLines int) ([]SnipLine, int) {
	var out []SnipLine
	line, pos, last := 1, 0, -1
	for _, l := range locs {
		line += strings.Count(content[pos:l[0]], "\n")
		pos = l[0]
		if line == last {
			continue
		}
		if len(out) >= maxLines {
			break
		}
		ls := strings.LastIndexByte(content[:l[0]], '\n') + 1
		le := strings.IndexByte(content[l[0]:], '\n')
		if le < 0 {
			le = len(content)
		} else {
			le += l[0]
		}
		text := content[ls:le]
		var ms [][2]int
		for _, m := range locs {
			if m[0] >= ls && m[0] < le {
				ms = append(ms, [2]int{m[0] - ls, min(m[1], le) - ls})
			}
		}
		disp, shift := window(text, ms[0][0], 220)
		var marks [][2]int
		for _, m := range ms {
			a, b := m[0]-shift, m[1]-shift
			if a < 0 || b > len(disp) || a >= b {
				continue
			}
			marks = append(marks, [2]int{u16len(disp[:a]), u16len(disp[:b])})
		}
		out = append(out, SnipLine{N: line, Text: disp, Marks: marks})
		last = line
	}
	first := 0
	if len(out) > 0 {
		first = out[0].N
	}
	return out, first
}
