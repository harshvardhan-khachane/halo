package main

import (
	"math"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var bangs = map[string]string{
	"g":      "https://www.google.com/search?q=%s",
	"gh":     "https://github.com/search?type=code&q=%s",
	"so":     "https://stackoverflow.com/search?q=%s",
	"mdn":    "https://developer.mozilla.org/en-US/search?q=%s",
	"py":     "https://docs.python.org/3/search.html?q=%s",
	"go":     "https://pkg.go.dev/search?q=%s",
	"npm":    "https://www.npmjs.com/search?q=%s",
	"pypi":   "https://pypi.org/search/?q=%s",
	"rs":     "https://docs.rs/releases/search?query=%s",
	"crates": "https://crates.io/search?q=%s",
	"yt":     "https://www.youtube.com/results?search_query=%s",
	"w":      "https://en.wikipedia.org/w/index.php?search=%s",
	"hn":     "https://hn.algolia.com/?q=%s",
	"ddg":    "https://duckduckgo.com/?q=%s",
	"arxiv":  "https://arxiv.org/search/?searchtype=all&query=%s",
	"hf":     "https://huggingface.co/search/full-text?q=%s",
}

var langAlias = map[string]string{
	"golang": "go", "python": "py", "javascript": "js", "typescript": "ts", "rust": "rs",
	"markdown": "md", "c++": "cpp", "csharp": "cs", "c#": "cs", "shell": "sh", "bash": "sh",
	"powershell": "ps1", "ruby": "rb", "kotlin": "kt", "text": "txt", "yml": "yaml",
}

var filterKeys = set("lang", "ext", "kind", "site", "path", "repo", "sym", "newer", "in")

type filter struct {
	key, val string
	neg      bool
}

type Query struct {
	Raw      string
	Words    []string // raw words, original case
	Phrases  []string
	Exclude  []string
	Filters  []filter
	Regex    string
	Bang     string
	BangRest string
	Instant  bool // the last word is still being typed
	Trailing bool // raw ends in whitespace
}

func splitQuery(s string) []string {
	var out []string
	var b strings.Builder
	inQ := false
	for _, r := range s {
		if r == '"' {
			inQ = !inQ
			b.WriteRune(r)
			continue
		}
		if !inQ && unicode.IsSpace(r) {
			if b.Len() > 0 {
				out = append(out, b.String())
				b.Reset()
			}
			continue
		}
		b.WriteRune(r)
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}

func parseQuery(raw string, instant bool) *Query {
	q := &Query{Raw: raw, Instant: instant}
	q.Trailing = raw != strings.TrimRightFunc(raw, unicode.IsSpace)
	s := strings.TrimSpace(raw)
	if len(s) > 2 && s[0] == '/' {
		if end := strings.LastIndexByte(s, '/'); end > 1 {
			q.Regex = s[1:end]
			s = s[end+1:]
		}
	}
	var rest []string
	for _, t := range splitQuery(s) {
		neg := false
		body := t
		if len(body) > 1 && body[0] == '-' {
			neg = true
			body = body[1:]
		}
		if !neg && len(body) > 1 && body[0] == '!' {
			if _, ok := bangs[strings.ToLower(body[1:])]; ok && q.Bang == "" {
				q.Bang = strings.ToLower(body[1:])
				continue
			}
		}
		rest = append(rest, t)
		if strings.HasPrefix(body, "re:") && len(body) > 3 && !neg {
			q.Regex = strings.Trim(body[3:], `"`)
			continue
		}
		if k, v, ok := strings.Cut(body, ":"); ok && v != "" && filterKeys[strings.ToLower(k)] {
			k = strings.ToLower(k)
			v = strings.Trim(v, `"`)
			q.Filters = append(q.Filters, filter{k, v, neg})
			if k == "sym" && !neg {
				q.Words = append(q.Words, wordsOf(v)...)
			}
			continue
		}
		if strings.HasPrefix(body, `"`) {
			p := strings.Trim(body, `"`)
			if neg {
				q.Exclude = append(q.Exclude, wordsOf(p)...)
			} else if strings.TrimSpace(p) != "" {
				q.Phrases = append(q.Phrases, p)
			}
			continue
		}
		if neg {
			q.Exclude = append(q.Exclude, wordsOf(body)...)
			continue
		}
		q.Words = append(q.Words, wordsOf(body)...)
	}
	if q.Bang != "" {
		q.BangRest = strings.Join(rest, " ")
	}
	return q
}

// ---- results ----

type SearchOpts struct {
	Kind    string
	Lang    string
	Source  string
	Page    int
	Per     int
	Instant bool
}

type SnipLine struct {
	N     int      `json:"n"`
	Text  string   `json:"text"`
	Marks [][2]int `json:"marks,omitempty"` // UTF-16 offsets, regex mode only
}

type Hit struct {
	ID      uint32     `json:"id"`
	Kind    string     `json:"kind"`
	Lang    string     `json:"lang"`
	Title   string     `json:"title"`
	Rel     string     `json:"rel"`
	Repo    string     `json:"repo"`
	Path    string     `json:"path"`
	URL     string     `json:"url"`
	Line    int        `json:"line"`
	Snippet []SnipLine `json:"snippet"`
	Syms    []string   `json:"syms,omitempty"`
	MTime   int64      `json:"mtime,omitempty"`
	Score   float64    `json:"score"`
	Count   int        `json:"count,omitempty"`
}

type Featured struct {
	ID      uint32   `json:"id"`
	Kind    string   `json:"kind"`
	Lang    string   `json:"lang"`
	Title   string   `json:"title"`
	Rel     string   `json:"rel"`
	Path    string   `json:"path"`
	URL     string   `json:"url"`
	Name    string   `json:"name"`
	SymKind string   `json:"symkind"`
	Line    int      `json:"line"`
	Start   int      `json:"start"`
	Lines   []string `json:"lines"`
	Prose   bool     `json:"prose"`
}

type LangCount struct {
	Lang string `json:"lang"`
	N    int    `json:"n"`
}

type SearchResult struct {
	Query     string         `json:"q"`
	TookUS    int64          `json:"took_us"`
	Total     int            `json:"total"`
	Page      int            `json:"page"`
	Per       int            `json:"per"`
	Docs      int            `json:"docs"`
	Kinds     map[string]int `json:"kinds"`
	Langs     []LangCount    `json:"langs"`
	Sources   []SourceCount  `json:"sources"`
	Terms     []string       `json:"terms"`
	Corrected string         `json:"corrected,omitempty"`
	Partial   bool           `json:"partial,omitempty"`
	Regex     bool           `json:"regex,omitempty"`
	Pattern   string         `json:"pattern,omitempty"`
	Bang      string         `json:"bang,omitempty"`
	Complete  string         `json:"complete,omitempty"`
	Error     string         `json:"error,omitempty"`
	Featured  *Featured      `json:"featured,omitempty"`
	Hits      []Hit          `json:"hits"`
}

type alt struct {
	tid uint32
	w   float64
}

type group struct {
	alts []alt
}

type scored struct {
	d uint32
	s float64
}

func (ix *Index) groupFor(term string, typing, exact bool) group {
	var g group
	if tid, ok := ix.dict[term]; ok {
		g.alts = append(g.alts, alt{tid, 1})
	}
	if exact {
		return g
	}
	minLen, limit, base := 4, 16, 0.4
	if typing {
		minLen, limit, base = 2, 48, 0.85
	}
	if len(term) >= minLen {
		for _, tid := range ix.prefix(term, limit) {
			cover := float64(len(term)) / float64(len(ix.terms[tid]))
			g.alts = append(g.alts, alt{tid, base * (0.4 + 0.6*cover)})
		}
	}
	return g
}

// buildGroups makes one AND-group per query word. A compound word the index
// has never seen whole falls back to one group per part.
func (ix *Index) buildGroups(words []string, typing bool) (groups []group, unknown int) {
	for wi, w := range words {
		whole, parts := wordTerms(w, nil)
		if whole == "" && len(parts) == 0 {
			continue
		}
		last := typing && wi == len(words)-1
		g := ix.groupFor(whole, last, false)
		if len(g.alts) == 0 && len(parts) > 1 {
			for _, p := range parts {
				pg := ix.groupFor(p, false, false)
				if len(pg.alts) == 0 {
					unknown++
				}
				groups = append(groups, pg)
			}
			continue
		}
		if len(g.alts) == 0 {
			unknown++
		}
		groups = append(groups, g)
	}
	return groups, unknown
}

func (ix *Index) phraseGroups(phrases []string) []group {
	var gs []group
	for _, p := range phrases {
		for _, t := range phraseTerms(p) {
			gs = append(gs, ix.groupFor(t, false, true))
		}
	}
	return gs
}

func (e *Engine) filterFunc(q *Query) func(*Doc) bool {
	var fs []func(*Doc) bool
	nowMS := time.Now().UnixMilli()
	for _, f := range q.Filters {
		v := strings.ToLower(f.val)
		var fn func(*Doc) bool
		switch f.key {
		case "lang":
			if a, ok := langAlias[v]; ok {
				v = a
			}
			fn = func(d *Doc) bool { return d.Lang == v }
		case "ext":
			v = strings.TrimPrefix(v, ".")
			fn = func(d *Doc) bool { return strings.EqualFold(strings.TrimPrefix(filepath.Ext(d.Path), "."), v) }
		case "kind":
			switch v {
			case "notes", "doc", "docs":
				v = "note"
			case "page", "pages", "site":
				v = "web"
			}
			fn = func(d *Doc) bool { return d.Kind.String() == v }
		case "site", "repo":
			fn = func(d *Doc) bool {
				r := strings.ToLower(d.Repo)
				return r == v || strings.HasSuffix(r, "."+v)
			}
		case "path", "in":
			v = strings.ReplaceAll(v, `\`, "/")
			fn = func(d *Doc) bool { return strings.Contains(strings.ToLower(d.Rel), v) }
		case "sym":
			fn = func(d *Doc) bool {
				for _, s := range d.Symbols {
					if strings.Contains(strings.ToLower(s.Name), v) {
						return true
					}
				}
				return false
			}
		case "newer":
			age := parseAge(v)
			fn = func(d *Doc) bool { return d.MTime >= nowMS-age }
		}
		if fn == nil {
			continue
		}
		if f.neg {
			g := fn
			fn = func(d *Doc) bool { return !g(d) }
		}
		fs = append(fs, fn)
	}
	if len(fs) == 0 {
		return nil
	}
	return func(d *Doc) bool {
		for _, f := range fs {
			if !f(d) {
				return false
			}
		}
		return true
	}
}

// parseAge turns "36h", "7d", "2w", "3m" (months), "1y" into milliseconds.
func parseAge(v string) int64 {
	if v == "" {
		return 0
	}
	unit := v[len(v)-1]
	n, err := strconv.ParseFloat(strings.TrimRight(v, "hdwmy"), 64)
	if err != nil {
		n = 1
	}
	day := 86400e3
	switch unit {
	case 'h':
		return int64(n * 3600e3)
	case 'w':
		return int64(n * 7 * day)
	case 'm':
		return int64(n * 30 * day)
	case 'y':
		return int64(n * 365 * day)
	}
	return int64(n * day)
}

// match scores every doc with BM25F. With all set a doc must match every
// group; otherwise partial matches count, scaled by coverage.
func (e *Engine) match(q *Query, groups []group, all bool) []scored {
	ix := e.ix
	n := len(ix.docs)
	if n == 0 || len(groups) == 0 {
		return nil
	}
	pass := e.filterFunc(q)
	excl := make(map[uint32]bool)
	for _, w := range q.Exclude {
		whole, _ := wordTerms(w, nil)
		if tid, ok := ix.dict[whole]; ok {
			for _, p := range ix.post[tid] {
				excl[p.Doc] = true
			}
		}
	}
	N := float64(max(ix.nAlive, 1))
	var avg [NF]float64
	for f := range avg {
		avg[f] = max(ix.sumLen[f]/N, 1)
	}
	score := make([]float32, n)
	best := make([]float32, n)
	hits := make([]uint8, n)
	gate := make([]int8, n) // 0 unknown, 1 pass, 2 fail
	var cands, touched []uint32
	for _, g := range groups {
		touched = touched[:0]
		for _, a := range g.alts {
			pl := ix.post[a.tid]
			df := float64(len(pl))
			wi := a.w * math.Log(1+(N-df+0.5)/(df+0.5))
			for i := range pl {
				p := &pl[i]
				d := p.Doc
				if !ix.alive[d] {
					continue
				}
				if c := gate[d]; c != 1 {
					if c == 2 {
						continue
					}
					if pass != nil && !pass(ix.docs[d]) || excl[d] {
						gate[d] = 2
						continue
					}
					gate[d] = 1
				}
				fl := &ix.flen[d]
				tfc := 0.0
				for f := 0; f < NF; f++ {
					if tf := p.TF[f]; tf != 0 {
						tfc += fieldWeight[f] * float64(tf) / (1 - fieldB[f] + fieldB[f]*float64(fl[f])/avg[f])
					}
				}
				s := float32(wi * tfc / (bm25K1 + tfc))
				if best[d] == 0 {
					touched = append(touched, d)
				}
				if s > best[d] {
					best[d] = s
				}
			}
		}
		for _, d := range touched {
			if hits[d] == 0 {
				cands = append(cands, d)
			}
			score[d] += best[d]
			if hits[d] < 255 {
				hits[d]++
			}
			best[d] = 0
		}
	}
	need := min(len(groups), 255)
	out := make([]scored, 0, len(cands))
	for _, d := range cands {
		if all && int(hits[d]) < need {
			continue
		}
		s := float64(score[d])
		if !all {
			r := float64(hits[d]) / float64(len(groups))
			s *= r * r
		}
		out = append(out, scored{d, s})
	}
	if len(q.Phrases) > 0 {
		var phr [][]uint32
		for _, p := range q.Phrases {
			var tids []uint32
			for _, t := range phraseTerms(p) {
				tid, ok := ix.dict[t]
				if !ok {
					return nil
				}
				tids = append(tids, tid)
			}
			phr = append(phr, tids)
		}
		keep := out[:0]
		for _, c := range out {
			ok := true
			for _, tids := range phr {
				if !ix.hasPhrase(c.d, tids) {
					ok = false
					break
				}
			}
			if ok {
				keep = append(keep, c)
			}
		}
		out = keep
	}
	return out
}

func prior(d *Doc, s float64, nowMS int64) float64 {
	switch d.Lang { // generated output and data files sink below source and notes
	case "log", "csv", "json":
		s *= 0.7
	}
	if d.Kind == KindWeb {
		if d.Rank > 0 {
			s *= 1 + 0.15*math.Log1p(d.Rank)
		}
		return s
	}
	if d.MTime > 0 {
		age := max(float64(nowMS-d.MTime)/86400e3, 0)
		s *= 1 + 0.15*math.Exp(-age/14)
	}
	return s
}

func sortScored(s []scored) {
	sort.Slice(s, func(i, j int) bool {
		if s[i].s != s[j].s {
			return s[i].s > s[j].s
		}
		return s[i].d < s[j].d
	})
}

func queryKey(words []string) string {
	if len(words) == 0 || len(words) > 4 {
		return ""
	}
	var b strings.Builder
	for _, w := range words {
		b.WriteString(normName(w))
	}
	return b.String()
}

func (ix *Index) adjacentPairs(words []string) [][2]uint32 {
	var out [][2]uint32
	for i := 0; i+1 < len(words); i++ {
		a, pa := wordTerms(words[i], nil)
		if len(pa) != 1 {
			continue
		}
		b, pb := wordTerms(words[i+1], nil)
		if len(pb) != 1 {
			continue
		}
		ta, ok1 := ix.dict[a]
		tb, ok2 := ix.dict[b]
		if ok1 && ok2 {
			out = append(out, [2]uint32{ta, tb})
		}
	}
	return out
}

// rerankBoost rewards exact definitions, exact file names and words that
// appear next to each other, for the head of the ranking only.
func (ix *Index) rerankBoost(d *Doc, key string, adj [][2]uint32) float64 {
	b := 1.0
	if len(key) >= 3 {
		for _, s := range d.Symbols {
			if normName(s.Name) == key {
				if d.Kind == KindCode {
					b *= 1.8
				} else {
					b *= 1.3
				}
				break
			}
		}
		if normName(titleText(d)) == key {
			b *= 1.5
		}
	}
	n := 0
	for _, p := range adj {
		if n == 2 {
			break
		}
		if ix.hasPhrase(d.ID, p[:]) {
			b *= 1.2
			n++
		}
	}
	return b
}

func topLangs(m map[string]int, n int) []LangCount {
	out := make([]LangCount, 0, len(m))
	for l, c := range m {
		out = append(out, LangCount{l, c})
	}
	slices.SortFunc(out, func(a, b LangCount) int {
		if a.N != b.N {
			return b.N - a.N
		}
		return strings.Compare(a.Lang, b.Lang)
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// stopwords still match, they just don't get highlighted in multi-word queries.
var stopwords = set("a", "an", "and", "as", "at", "be", "by", "for", "from", "how", "in", "is", "it", "of", "on", "or", "the", "to", "with")

func highlightTerms(words, phrases []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		if len(t) >= 2 && !seen[t] && !(len(words)+len(phrases) > 1 && stopwords[t]) {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, w := range words {
		// A compound word lights up whole, in any naming convention, but not
		// part by part: ListenAndServe should not mark every "and".
		whole, parts := wordTerms(w, nil)
		add(whole)
		if len(parts) > 1 {
			add(strings.Join(parts, "_"))
			add(strings.Join(parts, "-"))
			add(strings.Join(parts, " "))
		}
	}
	for _, p := range phrases {
		add(strings.ToLower(strings.Join(strings.Fields(p), " ")))
	}
	for _, p := range phrases { // fallback when the phrase spans lines
		for _, t := range phraseTerms(p) {
			add(t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

func (e *Engine) Search(q *Query, opt SearchOpts) *SearchResult {
	t0 := preciseNanos()
	if opt.Per <= 0 {
		opt.Per = 15
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	ix := e.ix
	res := &SearchResult{Query: q.Raw, Page: opt.Page, Per: opt.Per, Docs: ix.nAlive,
		Kinds: map[string]int{}, Langs: []LangCount{}, Sources: []SourceCount{}, Terms: []string{}, Hits: []Hit{}}
	if q.Bang != "" {
		res.Bang = strings.Replace(bangs[q.Bang], "%s", url.QueryEscape(q.BangRest), 1)
	}
	if q.Regex != "" {
		e.regexSearch(q, opt, res)
		res.TookUS = max((preciseNanos()-t0)/1000, 1)
		return res
	}
	typing := q.Instant && !q.Trailing
	words := q.Words
	groups, unknown := ix.buildGroups(words, typing)
	groups = append(groups, ix.phraseGroups(q.Phrases)...)

	var matched []scored
	if len(groups) == 0 {
		if len(q.Filters) == 0 {
			res.TookUS = max((preciseNanos()-t0)/1000, 1)
			return res
		}
		// Filters alone: list matching docs, newest first.
		pass := e.filterFunc(q)
		for id, d := range ix.docs {
			if ix.alive[id] && pass(d) {
				matched = append(matched, scored{uint32(id), float64(d.MTime)})
			}
		}
	} else {
		matched = e.match(q, groups, true)
		if len(matched) == 0 && unknown > 0 {
			fixed := slices.Clone(words)
			changed := false
			for i, w := range words {
				whole, _ := wordTerms(w, nil)
				if whole == "" {
					continue
				}
				if _, ok := ix.dict[whole]; ok {
					continue
				}
				if c, ok := ix.correct(whole); ok {
					fixed[i] = c
					changed = true
				}
			}
			if changed {
				g2, _ := ix.buildGroups(fixed, false)
				g2 = append(g2, ix.phraseGroups(q.Phrases)...)
				if m := e.match(q, g2, true); len(m) > 0 {
					corrected := q.Raw
					for i := range words {
						if fixed[i] != words[i] {
							corrected = strings.Replace(corrected, words[i], fixed[i], 1)
						}
					}
					matched, groups, words = m, g2, fixed
					res.Corrected = strings.TrimSpace(corrected)
				}
			}
		}
		if len(matched) == 0 && len(groups) > 1 {
			matched = e.match(q, groups, false)
			res.Partial = len(matched) > 0
		}
	}

	final := e.facet(matched, opt, res)

	key := queryKey(words)
	if len(groups) > 0 {
		now := time.Now().UnixMilli()
		for i := range final {
			final[i].s = prior(ix.docs[final[i].d], final[i].s, now)
		}
		sortScored(final)
		head := min(len(final), 100)
		adj := ix.adjacentPairs(words)
		if key != "" || len(adj) > 0 {
			for i := 0; i < head; i++ {
				final[i].s *= ix.rerankBoost(ix.docs[final[i].d], key, adj)
			}
			sortScored(final[:head])
		}
	} else {
		sortScored(final)
	}

	res.Total = len(final)
	res.Terms = highlightTerms(words, q.Phrases)
	if res.Terms == nil {
		res.Terms = []string{}
	}
	lo := opt.Page * opt.Per
	hi := min(lo+opt.Per, len(final))
	for i := lo; i < hi; i++ {
		res.Hits = append(res.Hits, ix.hit(ix.docs[final[i].d], final[i].s, res.Terms))
	}
	if opt.Page == 0 && key != "" {
		res.Featured = ix.featured(final[:min(len(final), 8)], key, words)
	}
	if typing && len(q.Words) > 0 {
		res.Complete = ix.complete(q.Words[len(q.Words)-1])
	}
	res.TookUS = max((preciseNanos()-t0)/1000, 1)
	return res
}

func (ix *Index) complete(w string) string {
	whole, _ := wordTerms(w, nil)
	if len(whole) < 2 {
		return ""
	}
	c := ix.prefix(whole, 1)
	if len(c) == 0 {
		return ""
	}
	if tid, ok := ix.dict[whole]; ok && ix.df(tid) >= ix.df(c[0]) {
		return ""
	}
	return ix.terms[c[0]][len(whole):]
}

func (ix *Index) hit(d *Doc, score float64, terms []string) Hit {
	snip, line := makeSnippet(d, terms)
	return Hit{
		ID: d.ID, Kind: d.Kind.String(), Lang: d.Lang, Title: d.Title, Rel: d.Rel, Repo: d.Repo,
		Path: d.Path, URL: docURL(d, line, snip), Line: line, Snippet: snip, Syms: matchedSyms(d, terms),
		MTime: d.MTime, Score: math.Round(score*1000) / 1000,
	}
}

func docURL(d *Doc, line int, snip []SnipLine) string {
	if d.Kind == KindWeb {
		u := d.Path
		if line > 0 && len(snip) > 0 {
			if frag := textFragment(snip[0].Text); frag != "" {
				u += "#:~:text=" + frag
			}
		}
		return u
	}
	if line < 1 {
		line = 1
	}
	p := filepath.ToSlash(d.Path)
	return (&url.URL{Scheme: "vscode", Host: "file", Path: "/" + p + ":" + strconv.Itoa(line) + ":1"}).String()
}

// textFragment builds a Chrome text fragment so the page opens scrolled to
// the matching sentence.
func textFragment(text string) string {
	f := strings.Fields(strings.Trim(text, "… "))
	if len(f) < 3 {
		return ""
	}
	f = f[:min(len(f), 6)]
	enc := url.QueryEscape(strings.Join(f, " "))
	enc = strings.ReplaceAll(enc, "+", "%20")
	return strings.ReplaceAll(enc, "-", "%2D")
}

func matchedSyms(d *Doc, terms []string) []string {
	if d.Kind != KindCode || len(terms) == 0 {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, s := range d.Symbols {
		if seen[s.Name] {
			continue
		}
		for _, t := range terms {
			if indexWord(s.Name, t, 0) >= 0 {
				out = append(out, s.Name)
				seen[s.Name] = true
				break
			}
		}
		if len(out) == 5 {
			break
		}
	}
	return out
}

// ---- featured answers ----

func (ix *Index) featured(top []scored, key string, words []string) *Featured {
	for _, m := range top {
		d := ix.docs[m.d]
		for _, s := range d.Symbols {
			if d.Kind == KindCode {
				if len(key) >= 3 && normName(s.Name) == key {
					if f := codeFeatured(d, s); f != nil {
						return f
					}
				}
			} else if headingMatches(s.Name, key, words) {
				if f := proseFeatured(d, s); f != nil {
					return f
				}
			}
		}
	}
	return nil
}

func headingMatches(h, key string, words []string) bool {
	if normName(h) == key {
		return true
	}
	if len(words) < 2 {
		return false
	}
	for _, w := range words {
		whole, _ := wordTerms(w, nil)
		if indexWord(h, whole, 0) < 0 {
			return false
		}
	}
	return true
}

func indentOf(l string) int {
	n := 0
	for _, c := range l {
		switch c {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

func isCommentLine(l string) bool {
	t := strings.TrimSpace(l)
	for _, p := range []string{"//", "#", "/*", "*", "--", `"""`, "'''", "@", ";"} {
		if strings.HasPrefix(t, p) && !strings.HasPrefix(t, "#include") {
			return true
		}
	}
	return false
}

var indentLangs = set("py", "rb", "lua", "ex", "yaml", "nim")

func codeFeatured(d *Doc, s Symbol) *Featured {
	lines := strings.Split(d.Content, "\n")
	idx := s.Line - 1
	if idx < 0 || idx >= len(lines) {
		return nil
	}
	start := idx
	for start > 0 && idx-start < 8 && isCommentLine(lines[start-1]) {
		start--
	}
	end := idx
	if indentLangs[d.Lang] {
		base := indentOf(lines[idx])
		for i := idx + 1; i < len(lines) && i <= idx+20; i++ {
			if strings.TrimSpace(lines[i]) != "" && indentOf(lines[i]) <= base {
				break
			}
			end = i
		}
	} else {
		depth, opened := 0, false
		for i := idx; i < len(lines) && i <= idx+20; i++ {
			for _, c := range lines[i] {
				if c == '{' {
					depth++
					opened = true
				} else if c == '}' {
					depth--
				}
			}
			end = i
			if opened && depth <= 0 {
				break
			}
			if !opened && i == idx {
				tr := strings.TrimRight(lines[i], " \t")
				if !strings.HasSuffix(tr, "(") && !strings.HasSuffix(tr, ",") {
					if i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "{") {
						continue
					}
					break
				}
			}
		}
	}
	for end > idx && strings.TrimSpace(lines[end]) == "" {
		end--
	}
	return &Featured{
		ID: d.ID, Kind: "code", Lang: d.Lang, Title: d.Title, Rel: d.Rel, Path: d.Path, URL: docURL(d, s.Line, nil),
		Name: s.Name, SymKind: s.Kind, Line: s.Line, Start: start + 1, Lines: lines[start : end+1],
	}
}

func proseFeatured(d *Doc, s Symbol) *Featured {
	lines := strings.Split(d.Content, "\n")
	heads := map[int]bool{}
	for _, x := range d.Symbols {
		heads[x.Line] = true
	}
	var out []string
	total := 0
	for i := s.Line; i < len(lines) && len(out) < 6 && total < 900; i++ {
		if heads[i+1] {
			break
		}
		t := strings.TrimSpace(lines[i])
		if t == "" || strings.HasPrefix(t, "```") {
			continue
		}
		if len(t) > 600 {
			t = t[:600] + "…"
		}
		out = append(out, t)
		total += len(t)
	}
	if len(out) == 0 {
		return nil
	}
	return &Featured{
		ID: d.ID, Kind: d.Kind.String(), Lang: d.Lang, Title: d.Title, Rel: d.Rel, Path: d.Path,
		URL: docURL(d, s.Line, []SnipLine{{Text: s.Name}}), Name: s.Name, SymKind: s.Kind,
		Line: s.Line, Start: s.Line + 1, Lines: out, Prose: true,
	}
}

// ---- regex mode ----

func hasUpper(s string) bool {
	for _, r := range s {
		if unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

func (e *Engine) regexSearch(q *Query, opt SearchOpts, res *SearchResult) {
	res.Regex = true
	res.Pattern = q.Regex
	src := q.Regex
	if !hasUpper(src) {
		src = "(?i)" + src
	}
	re, err := regexp.Compile(src)
	if err != nil {
		res.Error = "bad regex: " + err.Error()
		return
	}
	ix := e.ix
	pass := e.filterFunc(q)
	var need []string
	for _, w := range q.Words {
		need = append(need, strings.ToLower(w))
	}
	deadline := time.Now().Add(2500 * time.Millisecond)
	var matched []scored
	locsOf := map[uint32][][]int{}
	for id, d := range ix.docs {
		if !ix.alive[id] || pass != nil && !pass(d) {
			continue
		}
		if id&63 == 0 && time.Now().After(deadline) {
			res.Partial = true
			break
		}
		ok := true
		for _, w := range need {
			if indexWord(d.Content, w, 0) < 0 {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		locs := re.FindAllStringIndex(d.Content, 500)
		k := 0
		for _, l := range locs {
			if l[1] > l[0] {
				locs[k] = l
				k++
			}
		}
		if k == 0 {
			continue
		}
		locsOf[uint32(id)] = locs[:k]
		matched = append(matched, scored{uint32(id), float64(k)})
	}
	found := e.facet(matched, opt, res)
	sort.Slice(found, func(i, j int) bool {
		if found[i].s != found[j].s {
			return found[i].s > found[j].s
		}
		return ix.docs[found[i].d].Rel < ix.docs[found[j].d].Rel
	})
	res.Total = len(found)
	lo := opt.Page * opt.Per
	hi := min(lo+opt.Per, len(found))
	for i := lo; i < hi; i++ {
		d := ix.docs[found[i].d]
		locs := locsOf[d.ID]
		snip, first := regexSnippet(d.Content, locs, 4)
		res.Hits = append(res.Hits, Hit{
			ID: d.ID, Kind: d.Kind.String(), Lang: d.Lang, Title: d.Title, Rel: d.Rel, Repo: d.Repo,
			Path: d.Path, URL: docURL(d, first, snip), Line: first, Snippet: snip, MTime: d.MTime, Count: len(locs),
		})
	}
}

type SourceCount struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Site  bool   `json:"site"`
	N     int    `json:"n"`
}

// srcKey names the source a doc came from: its root folder, or its host.
func srcKey(d *Doc) string {
	if d.Kind == KindWeb {
		return d.Repo
	}
	return d.Root
}

// facet counts each filter group against the other active filters (so a
// selected language still shows its siblings) and returns the docs that pass
// all of them.
func (e *Engine) facet(matched []scored, opt SearchOpts, res *SearchResult) []scored {
	ix := e.ix
	langN := map[string]int{}
	srcN := map[string]int{}
	final := make([]scored, 0, len(matched))
	all := 0
	for _, m := range matched {
		d := ix.docs[m.d]
		k, s := d.Kind.String(), srcKey(d)
		okK := opt.Kind == "" || opt.Kind == k
		okL := opt.Lang == "" || opt.Lang == d.Lang
		okS := opt.Source == "" || opt.Source == s
		if okL && okS {
			res.Kinds[k]++
			all++
		}
		if okK && okS {
			langN[d.Lang]++
		}
		if okK && okL {
			srcN[s]++
		}
		if okK && okL && okS {
			final = append(final, m)
		}
	}
	res.Kinds["all"] = all
	res.Langs = topLangs(langN, 12)
	labels := map[string]string{}
	for _, r := range e.cfg.Roots {
		labels[r.Path] = r.Label
	}
	res.Sources = []SourceCount{}
	for key, n := range srcN {
		label, isRoot := labels[key]
		if !isRoot {
			label = key
		}
		res.Sources = append(res.Sources, SourceCount{key, label, !isRoot, n})
	}
	slices.SortFunc(res.Sources, func(a, b SourceCount) int {
		if a.N != b.N {
			return b.N - a.N
		}
		return strings.Compare(a.Label, b.Label)
	})
	return final
}
