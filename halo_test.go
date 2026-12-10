package main

import (
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestWordTerms(t *testing.T) {
	cases := map[string][]string{
		"parseConfig":  {"parseconfig", "parse", "config"},
		"parse_config": {"parseconfig", "parse", "config"},
		"HTTPServer":   {"httpserver", "http", "server"},
		"utf8Decode":   {"utf8decode", "utf8", "decode"},
		"__init__":     {"init", "init"},
		"x":            {""},
	}
	for in, want := range cases {
		whole, parts := wordTerms(in, nil)
		got := append([]string{whole}, parts...)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("wordTerms(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestTokenizePositions(t *testing.T) {
	var got []string
	tokenize("call parseConfig(now)", func(term string, pos int) {
		got = append(got, term+"@"+string(rune('0'+pos)))
	})
	want := []string{"call@0", "parseconfig@1", "parse@1", "config@2", "now@3"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestBoundaryMatch(t *testing.T) {
	if indexWord("an algorithm", "go", 0) >= 0 {
		t.Error(`"go" should not match inside "algorithm"`)
	}
	if indexWord("parseConfig()", "config", 0) != 5 {
		t.Error(`"config" should match the camelCase hump`)
	}
}

func TestGitignore(t *testing.T) {
	rules := parseGitignore([]byte("*.log\n/build\nnode_modules/\n!keep.log\ndocs/**/*.tmp\n"), "")
	cases := []struct {
		path string
		dir  bool
		want bool
	}{
		{"a/b/x.log", false, true},
		{"keep.log", false, false},
		{"build", true, true},
		{"src/build", true, false},
		{"web/node_modules", true, true},
		{"docs/a/b/c.tmp", false, true},
		{"main.go", false, false},
	}
	for _, c := range cases {
		if got := ignored(rules, c.path, c.dir); got != c.want {
			t.Errorf("ignored(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestParseHTML(t *testing.T) {
	src := `<html><head><title>csv &mdash; CSV files</title><script>var x = "<b>no</b>";</script></head>
<body><div class="related" role="navigation"><a href="genindex.html">index</a> | <a href="next.html">next</a></div>
<header>Site banner</header>
<main><h1>csv — CSV File Reading<a class="headerlink" href="#csv">¶</a></h1>
<p>The <code>csv</code> module implements classes
to read and write tabular data.</p><ul><li>one<li>two</ul>
<pre>import csv
reader = csv.reader(f)</pre>
<nav><a href="/other/page.html">Other</a></nav>
<h2>Module Contents</h2><p>More text &amp; stuff</p></main></body></html>`
	base, _ := url.Parse("https://docs.example.org/3/library/csv.html")
	p := parseHTML(src, base)
	if p.title != "csv — CSV files" {
		t.Errorf("title = %q", p.title)
	}
	for _, bad := range []string{"index", "Site banner", "Other", "var x", "¶"} {
		if strings.Contains(p.text, bad) {
			t.Errorf("text should not contain %q:\n%s", bad, p.text)
		}
	}
	for _, good := range []string{"The csv module implements classes to read and write tabular data.", "reader = csv.reader(f)", "More text & stuff"} {
		if !strings.Contains(p.text, good) {
			t.Errorf("text missing %q:\n%s", good, p.text)
		}
	}
	if len(p.headings) != 2 || p.headings[0].Name != "csv — CSV File Reading" || p.headings[1].Name != "Module Contents" {
		t.Fatalf("headings = %+v", p.headings)
	}
	lines := strings.Split(p.text, "\n")
	for _, h := range p.headings {
		if lines[h.Line-1] != h.Name {
			t.Errorf("heading %q points at line %d = %q", h.Name, h.Line, lines[h.Line-1])
		}
	}
	wantLinks := []string{"https://docs.example.org/3/library/genindex.html", "https://docs.example.org/3/library/next.html", "https://docs.example.org/other/page.html"}
	if !reflect.DeepEqual(p.links, wantLinks) {
		t.Errorf("links = %v", p.links)
	}
}

func TestRobots(t *testing.T) {
	r := &robots{rules: []robotRule{{false, "/private"}, {true, "/private/ok"}, {false, "/*.pdf$"}}}
	cases := map[string]bool{"/": true, "/private/x": false, "/private/ok/y": true, "/a/b.pdf": false, "/a/b.pdfx": true}
	for p, want := range cases {
		if got := r.allowed(p); got != want {
			t.Errorf("allowed(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestSearchEndToEnd(t *testing.T) {
	e := &Engine{ix: newIndex()}
	docs := []*Doc{
		{Kind: KindCode, Path: "/r/a.go", Rel: "r/a.go", Title: "a.go", Lang: "go",
			Content: "package a\n\n// parseConfig reads the file.\nfunc parseConfig(path string) error {\n\treturn nil\n}\n"},
		{Kind: KindCode, Path: "/r/b.go", Rel: "r/b.go", Title: "b.go", Lang: "go",
			Content: "package b\n\nfunc main() {\n\tcfg := parseConfig(\"x\")\n}\n"},
		{Kind: KindNote, Path: "/r/notes.md", Rel: "r/notes.md", Title: "notes.md", Lang: "md",
			Content: "# Config notes\n\nThe config parser handles errors.\n"},
	}
	for _, d := range docs {
		d.Symbols = extractSymbols(d.Lang, d.Content)
	}
	e.indexDocs(docs)

	res := e.Search(parseQuery("parse_config", false), SearchOpts{})
	if res.Total != 2 || res.Hits[0].Rel != "r/a.go" {
		t.Fatalf("parse_config: total %d, first %+v", res.Total, res.Hits)
	}
	if res.Featured == nil || res.Featured.Name != "parseConfig" || res.Featured.Start != 3 {
		t.Errorf("featured = %+v", res.Featured)
	}
	if res := e.Search(parseQuery("parsConfg", false), SearchOpts{}); res.Corrected == "" || res.Total == 0 {
		t.Errorf("expected a spelling correction, got %+v", res)
	}
	if res := e.Search(parseQuery(`"config parser"`, false), SearchOpts{}); res.Total != 1 || res.Hits[0].Rel != "r/notes.md" {
		t.Errorf("phrase: %+v", res.Hits)
	}
	if res := e.Search(parseQuery("config -errors", false), SearchOpts{}); res.Total != 2 {
		t.Errorf("exclude: total %d", res.Total)
	}
	if res := e.Search(parseQuery("conf", true), SearchOpts{}); res.Total != 3 || res.Complete != "ig" {
		t.Errorf("instant prefix: total %d complete %q", res.Total, res.Complete)
	}
	if res := e.Search(parseQuery("/parse\\w+\\(/ lang:go", false), SearchOpts{}); res.Total != 2 {
		t.Errorf("regex: total %d err %q", res.Total, res.Error)
	}
	if res := e.Search(parseQuery("!gh tokio spawn", false), SearchOpts{}); !strings.Contains(res.Bang, "github.com/search") || !strings.Contains(res.Bang, "tokio+spawn") {
		t.Errorf("bang = %q", res.Bang)
	}
}
