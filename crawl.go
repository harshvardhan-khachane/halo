package main

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"html"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const userAgent = "halo/0.1 (personal search engine; respects robots.txt)"

type crawlOpts struct {
	Max     int
	Delay   time.Duration
	Workers int
	Scope   string
}

func defaultScope(u *url.URL) string {
	p := u.Path
	if !strings.HasSuffix(p, "/") {
		p = p[:strings.LastIndexByte(p, '/')+1]
	}
	return u.Scheme + "://" + u.Host + p
}

func (e *Engine) crawlSite(ctx context.Context, seed string, o crawlOpts, w io.Writer) error {
	u, err := url.Parse(strings.TrimSpace(seed))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("not an http(s) URL: %s", seed)
	}
	u.Fragment = ""
	u.Host = strings.ToLower(u.Host)
	if u.Path == "" {
		u.Path = "/"
	}
	scope := o.Scope
	if scope == "" {
		scope = defaultScope(u)
	}
	if o.Max <= 0 {
		o.Max = 300
	}
	if o.Workers <= 0 {
		o.Workers = 4
	}
	o.Workers = min(o.Workers, 8)
	if o.Delay < 100*time.Millisecond {
		o.Delay = 250 * time.Millisecond
	}
	client := &http.Client{Timeout: 20 * time.Second}
	rb := fetchRobots(ctx, client, u)
	if rb.delay > o.Delay {
		o.Delay = rb.delay
	}
	if !rb.allowed(u.EscapedPath()) {
		return fmt.Errorf("robots.txt disallows %s", u)
	}
	fmt.Fprintf(w, "crawling %s\n  scope %s · up to %d pages · one request per %v\n", u, scope, o.Max, o.Delay)
	t0 := time.Now()
	pages := crawl(ctx, client, u.String(), scope, rb, o, w)
	if len(pages) == 0 {
		return errors.New("no pages fetched")
	}
	e.runJobs(len(pages), func(i int) (*Doc, string) { return pages[i], pages[i].Path })
	e.mu.Lock()
	computePageRank(e.ix)
	site := Site{Seed: u.String(), Scope: scope, Max: o.Max, When: time.Now().Unix()}
	replaced := false
	for i, s := range e.cfg.Sites {
		if s.Seed == site.Seed {
			e.cfg.Sites[i] = site
			replaced = true
		}
	}
	if !replaced {
		e.cfg.Sites = append(e.cfg.Sites, site)
	}
	e.mu.Unlock()
	e.markDirty()
	fmt.Fprintf(w, "✓ indexed %d pages from %s in %s\n", len(pages), u.Host, time.Since(t0).Round(time.Second))
	return nil
}

func crawl(ctx context.Context, c *http.Client, seed, scope string, rb *robots, o crawlOpts, w io.Writer) []*Doc {
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		seen     = map[string]bool{seed: true}
		hashes   = map[uint64]bool{}
		queue    = []string{seed}
		docs     []*Doc
		launched int
	)
	tick := time.NewTicker(o.Delay)
	defer tick.Stop()
	sem := make(chan struct{}, o.Workers)
	for {
		mu.Lock()
		if len(queue) == 0 || launched >= o.Max {
			mu.Unlock()
			wg.Wait()
			mu.Lock()
			done := len(queue) == 0 || launched >= o.Max
			mu.Unlock()
			if done {
				break
			}
			continue
		}
		next := queue[0]
		queue = queue[1:]
		launched++
		mu.Unlock()
		select {
		case <-ctx.Done():
			wg.Wait()
			return docs
		case <-tick.C:
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(link string) {
			defer wg.Done()
			defer func() { <-sem }()
			d, links, err := fetchPage(ctx, c, link)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				fmt.Fprintf(w, "  ✗ %s (%v)\n", link, err)
				return
			}
			if d != nil {
				seen[d.Path] = true
				h := fnv.New64a()
				io.WriteString(h, d.Content)
				if sum := h.Sum64(); !hashes[sum] {
					hashes[sum] = true
					docs = append(docs, d)
					fmt.Fprintf(w, "  [%d] %s  %s\n", len(docs), strings.TrimPrefix(d.Rel, d.Repo), clip(d.Title, 60))
				}
			}
			for _, l := range links {
				if seen[l] || !strings.HasPrefix(l, scope) {
					continue
				}
				seen[l] = true
				if lu, err := url.Parse(l); err == nil && rb.allowed(lu.EscapedPath()) {
					queue = append(queue, l)
				}
			}
		}(next)
	}
	return docs
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func fetchPage(ctx context.Context, c *http.Client, link string) (*Doc, []string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", link, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := c.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.Contains(ct, "html") {
		return nil, nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, nil, err
	}
	final := *resp.Request.URL
	final.Fragment = ""
	final.Host = strings.ToLower(final.Host)
	page := parseHTML(strings.ToValidUTF8(string(body), "�"), &final)
	if page.noindex || strings.TrimSpace(page.text) == "" {
		return nil, page.links, nil
	}
	title := strings.TrimSpace(page.title)
	if title == "" && len(page.headings) > 0 {
		title = page.headings[0].Name
	}
	if title == "" {
		title = final.Path
	}
	var internal []string
	for _, l := range page.links {
		if hostOf(l) == final.Host {
			internal = append(internal, l)
		}
	}
	d := &Doc{
		Kind: KindWeb, Path: final.String(), Rel: final.Host + final.EscapedPath(), Root: final.Host, Repo: final.Host,
		Title: title, Lang: "web", Content: page.text, Symbols: page.headings, Links: internal,
		MTime: time.Now().UnixMilli(), Size: int64(len(body)),
	}
	return d, page.links, nil
}

// ---- HTML to text, from scratch ----

type htmlPage struct {
	title    string
	text     string
	headings []Symbol
	links    []string
	noindex  bool
}

var blockTags = set("p", "div", "li", "ul", "ol", "tr", "td", "th", "table", "section", "article", "main",
	"header", "footer", "nav", "aside", "blockquote", "pre", "dt", "dd", "dl", "figure", "figcaption",
	"h1", "h2", "h3", "h4", "h5", "h6", "hr", "br", "form", "details", "summary", "caption", "tbody", "thead")
var rawTags = set("script", "style", "noscript", "template", "svg", "iframe", "object", "canvas", "math")
var chromeTags = set("nav", "aside", "footer", "form", "button", "select", "dialog")
var voidTags = set("area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr")
var chromeRoles = set("navigation", "banner", "contentinfo", "search", "complementary", "menu", "menubar", "toolbar")
var chromeClasses = []string{"sphinxsidebar", "related", "navbar", "breadcrumb", "breadcrumbs", "sidebar", "site-header", "site-footer", "skip-link", "mobile-nav", "headerlink", "toc-drawer", "md-sidebar", "md-header", "md-footer"}

// isChrome spots navigation that is not marked up as <nav>: ARIA roles and
// the sidebar classes common doc generators use.
func isChrome(attrs string) bool {
	if chromeRoles[strings.ToLower(attr(attrs, "role"))] || strings.EqualFold(attr(attrs, "aria-hidden"), "true") {
		return true
	}
	cls := attr(attrs, "class")
	if cls == "" {
		return false
	}
	for _, c := range strings.Fields(strings.ToLower(cls)) {
		for _, x := range chromeClasses {
			if c == x {
				return true
			}
		}
	}
	return false
}

var skipLinkExt = set(".png", ".jpg", ".jpeg", ".gif", ".svg", ".webp", ".ico", ".pdf", ".zip", ".gz", ".tgz",
	".tar", ".mp4", ".mp3", ".css", ".js", ".json", ".xml", ".txt", ".woff", ".woff2", ".exe", ".dmg", ".whl", ".epub", ".rss")

func normalizeLink(base *url.URL, href string) (string, bool) {
	href = strings.TrimSpace(href)
	lh := strings.ToLower(href)
	if href == "" || href[0] == '#' || strings.HasPrefix(lh, "javascript:") || strings.HasPrefix(lh, "mailto:") ||
		strings.HasPrefix(lh, "tel:") || strings.HasPrefix(lh, "data:") {
		return "", false
	}
	ref, err := url.Parse(href)
	if err != nil {
		return "", false
	}
	abs := base.ResolveReference(ref)
	if abs.Scheme != "http" && abs.Scheme != "https" || abs.RawQuery != "" {
		return "", false
	}
	abs.Fragment, abs.RawFragment = "", ""
	abs.Host = strings.ToLower(abs.Host)
	if skipLinkExt[strings.ToLower(path.Ext(abs.Path))] {
		return "", false
	}
	return abs.String(), true
}

func isSpaceByte(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

func attr(attrs, name string) string {
	la := strings.ToLower(attrs)
	for off := 0; ; {
		i := strings.Index(la[off:], name)
		if i < 0 {
			return ""
		}
		i += off
		end := i + len(name)
		off = end
		if i > 0 && !isSpaceByte(la[i-1]) {
			continue
		}
		k := end
		for k < len(la) && isSpaceByte(la[k]) {
			k++
		}
		if k >= len(la) || la[k] != '=' {
			continue
		}
		k++
		for k < len(la) && isSpaceByte(la[k]) {
			k++
		}
		if k < len(la) && (la[k] == '"' || la[k] == '\'') {
			q := la[k]
			e := strings.IndexByte(la[k+1:], q)
			if e < 0 {
				return html.UnescapeString(attrs[k+1:])
			}
			return html.UnescapeString(attrs[k+1 : k+1+e])
		}
		e := k
		for e < len(la) && !isSpaceByte(la[e]) && la[e] != '>' {
			e++
		}
		return html.UnescapeString(attrs[k:e])
	}
}

func indexFold(s, sub string) int {
	n := len(sub)
	for i := 0; i+n <= len(s); i++ {
		if strings.EqualFold(s[i:i+n], sub) {
			return i
		}
	}
	return -1
}

func cleanHeading(h string) string {
	h = strings.Map(func(r rune) rune {
		if r == '¶' || r == '§' {
			return -1
		}
		return r
	}, h)
	return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(h), "#🔗 "))
}

// parseHTML extracts readable text, headings (with their line numbers in
// that text) and links. Navigation chrome is skipped; links in it still count.
func parseHTML(src string, base *url.URL) htmlPage {
	var (
		p         htmlPage
		b         strings.Builder
		title     strings.Builder
		hb        strings.Builder
		line      = 1
		lineStart = true
		space     bool
		suppress  int
		inMain    int
		pre       int
		inTitle   bool
		gotTitle  bool
		headTag   string
		hLine     int
		seen      = map[string]bool{}
	)
	b.Grow(len(src) / 4)
	newline := func() {
		if !lineStart {
			b.WriteByte('\n')
			line++
			lineStart = true
		}
		space = false
	}
	writeText := func(t string) {
		if inTitle {
			title.WriteString(t)
			return
		}
		if suppress > 0 {
			return
		}
		if pre > 0 {
			t = strings.ReplaceAll(t, "\r", "")
			b.WriteString(t)
			line += strings.Count(t, "\n")
			if t != "" {
				lineStart = t[len(t)-1] == '\n'
			}
			if headTag != "" {
				hb.WriteString(t)
			}
			return
		}
		for _, r := range t {
			if unicode.IsSpace(r) {
				space = true
				continue
			}
			if space && !lineStart {
				b.WriteByte(' ')
				if headTag != "" {
					hb.WriteByte(' ')
				}
			}
			space = false
			b.WriteRune(r)
			lineStart = false
			if headTag != "" {
				hb.WriteRune(r)
			}
		}
	}
	type frame struct {
		name           string
		sup, main, pre bool
	}
	var stack []frame
	open := func(name, attrs string) {
		switch name {
		case "title":
			if !gotTitle {
				inTitle = true
			}
		case "a":
			if href := attr(attrs, "href"); href != "" {
				if l, ok := normalizeLink(base, href); ok && !seen[l] {
					seen[l] = true
					p.links = append(p.links, l)
				}
			}
		case "meta":
			if strings.EqualFold(attr(attrs, "name"), "robots") && strings.Contains(strings.ToLower(attr(attrs, "content")), "noindex") {
				p.noindex = true
			}
		}
		if blockTags[name] {
			newline()
		}
		if voidTags[name] || strings.HasSuffix(attrs, "/") {
			return
		}
		f := frame{name: name, pre: name == "pre"}
		f.main = name == "main" || name == "article" || strings.EqualFold(attr(attrs, "role"), "main")
		f.sup = chromeTags[name] || name == "header" && inMain == 0 || isChrome(attrs)
		if f.sup {
			suppress++
		}
		if f.main {
			inMain++
		}
		if f.pre {
			pre++
		}
		if len(stack) < 2048 {
			stack = append(stack, f)
		}
		if len(name) == 2 && name[0] == 'h' && name[1] >= '1' && name[1] <= '4' && suppress == 0 {
			headTag = name
			hb.Reset()
			hLine = line
		}
	}
	closeTag := func(name string) {
		if name == "title" && inTitle {
			inTitle = false
			gotTitle = true
		}
		if headTag == name {
			if h := cleanHeading(hb.String()); h != "" {
				p.headings = append(p.headings, Symbol{Name: h, Kind: name, Line: hLine})
			}
			headTag = ""
		}
		// Pop to the matching element; this also closes unclosed <p>/<li>.
		for i := len(stack) - 1; i >= 0; i-- {
			if stack[i].name != name {
				continue
			}
			for _, f := range stack[i:] {
				if f.sup {
					suppress--
				}
				if f.main {
					inMain--
				}
				if f.pre {
					pre--
				}
			}
			stack = stack[:i]
			break
		}
		if blockTags[name] {
			newline()
		}
	}
	n := len(src)
	for i := 0; i < n; {
		if src[i] != '<' {
			j := strings.IndexByte(src[i:], '<')
			if j < 0 {
				j = n - i
			}
			writeText(html.UnescapeString(src[i : i+j]))
			i += j
			continue
		}
		if strings.HasPrefix(src[i:], "<!--") {
			j := strings.Index(src[i+4:], "-->")
			if j < 0 {
				break
			}
			i += 4 + j + 3
			continue
		}
		if i+1 < n && (src[i+1] == '!' || src[i+1] == '?') {
			j := strings.IndexByte(src[i:], '>')
			if j < 0 {
				break
			}
			i += j + 1
			continue
		}
		j := i + 1
		closing := false
		if j < n && src[j] == '/' {
			closing = true
			j++
		}
		ns := j
		for j < n && (src[j] >= 'a' && src[j] <= 'z' || src[j] >= 'A' && src[j] <= 'Z' || src[j] >= '0' && src[j] <= '9' || src[j] == '-') {
			j++
		}
		if j == ns {
			writeText("<")
			i++
			continue
		}
		name := strings.ToLower(src[ns:j])
		k := j
		var q byte
		for k < n {
			ch := src[k]
			if q != 0 {
				if ch == q {
					q = 0
				}
			} else if ch == '"' || ch == '\'' {
				q = ch
			} else if ch == '>' {
				break
			}
			k++
		}
		attrs := src[j:min(k, n)]
		i = k + 1
		if closing {
			closeTag(name)
			continue
		}
		open(name, attrs)
		if rawTags[name] && !strings.HasSuffix(attrs, "/") {
			end := indexFold(src[i:], "</"+name)
			if end < 0 {
				i = n
			} else {
				i += end
				if gt := strings.IndexByte(src[i:], '>'); gt < 0 {
					i = n
				} else {
					i += gt + 1
				}
			}
		}
	}
	p.text = strings.Map(func(r rune) rune {
		if r == '¶' {
			return -1
		}
		return r
	}, b.String())
	p.title = strings.Join(strings.Fields(html.UnescapeString(title.String())), " ")
	return p
}

// ---- robots.txt ----

type robotRule struct {
	allow bool
	pat   string
}

type robots struct {
	rules []robotRule
	delay time.Duration
}

func fetchRobots(ctx context.Context, c *http.Client, u *url.URL) *robots {
	r := &robots{}
	req, err := http.NewRequestWithContext(ctx, "GET", u.Scheme+"://"+u.Host+"/robots.txt", nil)
	if err != nil {
		return r
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.Do(req)
	if err != nil {
		return r
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		r.rules = []robotRule{{false, "/"}}
		return r
	}
	if resp.StatusCode != 200 {
		return r
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	type grp struct {
		agents []string
		rules  []robotRule
		delay  time.Duration
	}
	var groups []*grp
	var cur *grp
	lastAgent := false
	for _, line := range strings.Split(string(body), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "user-agent":
			if !lastAgent || cur == nil {
				cur = &grp{}
				groups = append(groups, cur)
			}
			cur.agents = append(cur.agents, strings.ToLower(v))
			lastAgent = true
		case "allow", "disallow":
			lastAgent = false
			if cur != nil && v != "" {
				cur.rules = append(cur.rules, robotRule{k == "allow", v})
			}
		case "crawl-delay":
			lastAgent = false
			if cur != nil {
				if f, err := strconv.ParseFloat(v, 64); err == nil {
					cur.delay = time.Duration(min(f, 10) * float64(time.Second))
				}
			}
		default:
			lastAgent = false
		}
	}
	pick := func(match func(string) bool) bool {
		found := false
		for _, g := range groups {
			for _, a := range g.agents {
				if match(a) {
					r.rules = append(r.rules, g.rules...)
					r.delay = max(r.delay, g.delay)
					found = true
					break
				}
			}
		}
		return found
	}
	if !pick(func(a string) bool { return strings.Contains(a, "halo") }) {
		pick(func(a string) bool { return a == "*" })
	}
	return r
}

func (r *robots) allowed(p string) bool {
	if p == "" {
		p = "/"
	}
	best, allow := -1, true
	for _, rule := range r.rules {
		if robotsMatch(rule.pat, p) && (len(rule.pat) > best || len(rule.pat) == best && rule.allow) {
			best, allow = len(rule.pat), rule.allow
		}
	}
	return allow
}

func robotsMatch(pat, p string) bool {
	anchored := strings.HasSuffix(pat, "$")
	pat = strings.TrimSuffix(pat, "$")
	parts := strings.Split(pat, "*")
	if !strings.HasPrefix(p, parts[0]) {
		return false
	}
	pos := len(parts[0])
	for _, part := range parts[1:] {
		i := strings.Index(p[pos:], part)
		if i < 0 {
			return false
		}
		pos += i + len(part)
	}
	if anchored {
		if len(parts) == 1 {
			return p == parts[0]
		}
		return strings.HasSuffix(p, parts[len(parts)-1])
	}
	return true
}

// ---- PageRank ----

func computePageRank(ix *Index) {
	var web []uint32
	idx := map[string]int{}
	for id, d := range ix.docs {
		if ix.alive[id] && d.Kind == KindWeb {
			idx[d.Path] = len(web)
			web = append(web, uint32(id))
		}
	}
	n := len(web)
	if n == 0 {
		return
	}
	out := make([][]int32, n)
	for i, id := range web {
		seen := map[int]bool{}
		for _, l := range ix.docs[id].Links {
			if j, ok := idx[l]; ok && j != i && !seen[j] {
				seen[j] = true
				out[i] = append(out[i], int32(j))
			}
		}
	}
	const damp = 0.85
	pr := make([]float64, n)
	next := make([]float64, n)
	for i := range pr {
		pr[i] = 1 / float64(n)
	}
	for it := 0; it < 40; it++ {
		dangling := 0.0
		clear(next)
		for i, o := range out {
			if len(o) == 0 {
				dangling += pr[i]
				continue
			}
			share := pr[i] / float64(len(o))
			for _, j := range o {
				next[j] += share
			}
		}
		base := (1-damp)/float64(n) + damp*dangling/float64(n)
		for i := range next {
			next[i] = base + damp*next[i]
		}
		pr, next = next, pr
	}
	for i, id := range web {
		ix.docs[id].Rank = pr[i] * float64(n)
	}
}
