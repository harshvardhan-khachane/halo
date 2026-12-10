package main

import (
	"regexp"
	"strconv"
	"strings"
)

// symRule recognises a definition on a single (left-trimmed) line.
type symRule struct {
	prefix string // cheap test before the regexp; "" = always try
	kind   string
	re     *regexp.Regexp // group 1 is the name
	paren  bool           // only lines with "(" that don't end in ";"
	top    bool           // only unindented lines
	indent bool           // only indented lines
}

func rule(prefix, kind, pat string) symRule {
	return symRule{prefix: prefix, kind: kind, re: regexp.MustCompile(pat)}
}

var jsRules = []symRule{
	rule("function", "func", `^function\s*\*?\s*([\w$]+)`),
	rule("class ", "class", `^class\s+([\w$]+)`),
	rule("interface ", "type", `^interface\s+([\w$]+)`),
	rule("type ", "type", `^type\s+([\w$]+)\s*(?:<[^=]*>)?\s*=`),
	rule("enum ", "type", `^enum\s+([\w$]+)`),
	rule("const ", "func", `^const\s+([\w$]+)\s*(?::[^=]+)?=\s*(?:async\s+)?(?:function\b|\([^)]*\)\s*(?::[^=]+)?=>|[\w$]+\s*=>)`),
	rule("let ", "func", `^let\s+([\w$]+)\s*(?::[^=]+)?=\s*(?:async\s+)?(?:function\b|\([^)]*\)\s*(?::[^=]+)?=>|[\w$]+\s*=>)`),
	{kind: "method", re: regexp.MustCompile(`^(?:get\s+|set\s+)?\*?([\w$]+)\s*\([^)]*\)\s*(?::\s*[^{]+)?\{\s*$`), paren: true, indent: true},
}

var cRules = []symRule{
	rule("struct ", "type", `^struct\s+(\w+)\s*(?:\{|$)`),
	rule("class ", "class", `^class\s+(?:[A-Z_]+\s+)?(\w+)\s*(?:[:{]|final|$)`),
	rule("enum ", "type", `^enum\s+(?:class\s+)?(\w+)`),
	rule("union ", "type", `^union\s+(\w+)`),
	rule("typedef ", "type", `^typedef\s+.*?(\w+)\s*;\s*$`),
	rule("#define ", "macro", `^#define\s+(\w+)`),
	rule("namespace ", "mod", `^namespace\s+([\w:]+)`),
	{kind: "func", re: regexp.MustCompile(`^(?:[\w:*&<>,\[\]]+\s+)+\**&?([A-Za-z_~][\w:~]*)\s*\(`), paren: true, top: true},
}

var jvmRules = []symRule{
	rule("class ", "class", `^class\s+(\w+)`),
	rule("interface ", "type", `^interface\s+(\w+)`),
	rule("enum ", "type", `^enum\s+(?:class\s+)?(\w+)`),
	rule("record ", "type", `^record\s+(\w+)`),
	rule("struct ", "type", `^struct\s+(\w+)`),
	rule("object ", "type", `^object\s+(\w+)`),
	rule("trait ", "type", `^trait\s+(\w+)`),
	rule("fun ", "func", `^fun\s+(?:<[^>]*>\s*)?(?:[\w.]+\.)?(\w+)`),
	rule("func ", "func", `^func\s+(\w+)`),
	rule("def ", "func", `^def\s+(\w+)`),
	{kind: "method", re: regexp.MustCompile(`^(?:[\w<>\[\],.?]+\s+)+(\w+)\s*\([^;]*$`), paren: true},
}

var symRules = map[string][]symRule{
	"go": {
		rule("func ", "func", `^func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)`),
		rule("type ", "type", `^type\s+([A-Za-z_]\w*)`),
	},
	"py": {
		rule("def ", "func", `^def\s+(\w+)`),
		rule("class ", "class", `^class\s+(\w+)`),
	},
	"js": jsRules, "ts": jsRules, "vue": jsRules, "svelte": jsRules,
	"rs": {
		rule("fn ", "func", `^fn\s+(\w+)`),
		rule("struct ", "type", `^struct\s+(\w+)`),
		rule("enum ", "type", `^enum\s+(\w+)`),
		rule("trait ", "type", `^trait\s+(\w+)`),
		rule("type ", "type", `^type\s+(\w+)`),
		rule("mod ", "mod", `^mod\s+(\w+)`),
		rule("macro_rules!", "macro", `^macro_rules!\s*(\w+)`),
	},
	"c": cRules, "cpp": cRules,
	"java": jvmRules, "cs": jvmRules, "kt": jvmRules, "scala": jvmRules, "swift": jvmRules, "dart": jvmRules,
	"rb": {
		rule("def ", "func", `^def\s+(?:self\.)?([\w?!=]+)`),
		rule("class ", "class", `^class\s+([\w:]+)`),
		rule("module ", "mod", `^module\s+([\w:]+)`),
	},
	"php": {
		rule("function ", "func", `^function\s+&?(\w+)`),
		rule("class ", "class", `^class\s+(\w+)`),
		rule("interface ", "type", `^interface\s+(\w+)`),
		rule("trait ", "type", `^trait\s+(\w+)`),
	},
	"lua": {
		rule("function ", "func", `^function\s+([\w.:]+)`),
		rule("local function ", "func", `^local\s+function\s+(\w+)`),
	},
	"sh": {
		rule("function ", "func", `^function\s+([\w:-]+)`),
		{kind: "func", re: regexp.MustCompile(`^([\w:-]+)\s*\(\)\s*\{?`), paren: true, top: true},
	},
	"ps1":   {rule("", "func", `(?i)^(?:function|filter)\s+([\w-]+)`)},
	"sql":   {rule("", "table", `(?i)^create\s+(?:or\s+replace\s+)?(?:temp(?:orary)?\s+)?(?:table|view|function|procedure|index|type|trigger)\s+(?:if\s+not\s+exists\s+)?([\w."]+)`)},
	"proto": {rule("message ", "type", `^message\s+(\w+)`), rule("service ", "type", `^service\s+(\w+)`), rule("rpc ", "func", `^rpc\s+(\w+)`), rule("enum ", "type", `^enum\s+(\w+)`)},
	"make":  {{kind: "target", re: regexp.MustCompile(`^([\w./-]+)\s*:(?:[^=]|$)`), top: true}},
	"ex":    {rule("def", "func", `^defp?\s+([\w?!]+)`), rule("defmodule ", "mod", `^defmodule\s+([\w.]+)`)},
	"zig":   {rule("fn ", "func", `^fn\s+(\w+)`), rule("const ", "type", `^const\s+(\w+)\s*=\s*(?:packed\s+|extern\s+)?(?:struct|enum|union)`)},
	"toml":  {rule("[", "section", `^\[+\s*([^\]]+?)\s*\]+`)},
	"ini":   {rule("[", "section", `^\[\s*([^\]]+?)\s*\]`)},
}

var modifiers = []string{"export ", "default ", "async ", "public ", "private ", "protected ", "internal ",
	"static ", "final ", "abstract ", "override ", "virtual ", "inline ", "extern ", "unsafe ", "pub(crate) ",
	"pub(super) ", "pub ", "sealed ", "open ", "data ", "suspend ", "declare ", "readonly ", "partial ",
	"synchronized ", "native ", "constexpr ", "operator "}

var notNames = set("if", "for", "while", "switch", "catch", "return", "sizeof", "else", "do", "try",
	"function", "new", "delete", "throw", "case", "elif", "with", "match", "when", "foreach", "using",
	"lock", "fixed", "unless", "until", "defined", "typeof", "await", "yield", "super", "this", "assert")

var notFirst = set("return", "new", "throw", "else", "case", "await", "yield", "delete", "goto", "echo")

func stripModifiers(t string) string {
	for {
		changed := false
		for _, m := range modifiers {
			if strings.HasPrefix(t, m) {
				t = strings.TrimLeft(t[len(m):], " \t")
				changed = true
			}
		}
		if !changed {
			return t
		}
	}
}

// extractSymbols finds definitions (functions, types, classes) and, for
// Markdown, headings. It is a line-based heuristic, not a parser.
func extractSymbols(lang, content string) []Symbol {
	rules := symRules[lang]
	md := lang == "md"
	if rules == nil && !md {
		return nil
	}
	var out []Symbol
	inFence := false
	ln := 0
	for rest := content; rest != "" && len(out) < 3000; {
		var raw string
		raw, rest, _ = strings.Cut(rest, "\n")
		ln++
		if len(raw) > 400 {
			continue
		}
		t := strings.TrimLeft(raw, " \t")
		if md {
			if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
				inFence = !inFence
				continue
			}
			if inFence || !strings.HasPrefix(raw, "#") {
				continue
			}
			level := 0
			for level < len(raw) && raw[level] == '#' {
				level++
			}
			if level > 6 || level >= len(raw) || raw[level] != ' ' {
				continue
			}
			if name := strings.TrimSpace(strings.TrimRight(raw[level:], "# ")); name != "" {
				out = append(out, Symbol{name, "h" + strconv.Itoa(level), ln})
			}
			continue
		}
		if t == "" {
			continue
		}
		indented := len(t) < len(raw)
		s := stripModifiers(t)
		for _, r := range rules {
			if r.top && indented || r.indent && !indented {
				continue
			}
			if r.prefix != "" && !strings.HasPrefix(s, r.prefix) {
				continue
			}
			if r.paren {
				if !strings.Contains(s, "(") || strings.HasSuffix(strings.TrimRight(s, " \t"), ";") {
					continue
				}
				first, _, _ := strings.Cut(s, " ")
				if notFirst[first] {
					continue
				}
			}
			m := r.re.FindStringSubmatch(s)
			if m == nil || len(m[1]) < 2 || notNames[m[1]] {
				continue
			}
			out = append(out, Symbol{m[1], r.kind, ln})
			break
		}
	}
	return out
}
