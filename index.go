package main

import (
	"slices"
	"sort"
	"strings"
)

// Fields of a document, scored together with BM25F.
const (
	FTitle = iota // file name or page title
	FPath         // relative path or URL
	FSym          // symbol names and headings
	FBody         // content
	NF
)

var (
	fieldWeight = [NF]float64{2.5, 1.2, 3.0, 1.0}
	fieldB      = [NF]float64{0.3, 0.4, 0.5, 0.75}
)

const (
	bm25K1 = 1.2
	maxPos = 256 // body positions kept per term per doc, for phrases
)

type Posting struct {
	Doc uint32
	TF  [NF]uint16
	Pos []uint32
}

type tmpPost struct {
	tf  [NF]uint16
	pos []uint32
}

// analyzed is a document turned into terms, computed off the lock.
type analyzed struct {
	terms map[string]*tmpPost
	flen  [NF]uint32
}

func titleText(d *Doc) string {
	if d.Kind == KindWeb {
		return d.Title
	}
	t := d.Title
	if i := strings.LastIndexByte(t, '.'); i > 0 {
		t = t[:i]
	}
	return t
}

func analyze(d *Doc) *analyzed {
	a := &analyzed{terms: make(map[string]*tmpPost, 128)}
	field := func(f int, s string) {
		a.flen[f] = uint32(tokenize(s, func(t string, pos int) {
			tp := a.terms[t]
			if tp == nil {
				tp = &tmpPost{}
				a.terms[t] = tp
			}
			if tp.tf[f] < 65535 {
				tp.tf[f]++
			}
			if f == FBody && len(tp.pos) < maxPos {
				tp.pos = append(tp.pos, uint32(pos))
			}
		}))
	}
	field(FTitle, titleText(d))
	field(FPath, d.Rel)
	if len(d.Symbols) > 0 {
		var sb strings.Builder
		for _, s := range d.Symbols {
			sb.WriteString(s.Name)
			sb.WriteByte('\n')
		}
		field(FSym, sb.String())
	}
	field(FBody, d.Content)
	return a
}

// Index is an in-memory inverted index. Documents are append-only: an update
// adds a new doc and marks the old one dead. Posting lists stay sorted by doc
// id because ids only grow. Callers hold Engine.mu.
type Index struct {
	docs    []*Doc
	alive   []bool
	flen    [][NF]uint32
	nAlive  int
	nKind   [3]int
	sumLen  [NF]float64
	dict    map[string]uint32
	terms   []string
	post    [][]Posting
	sorted  []uint32 // term ids in lexical order, for prefix search
	pending []uint32 // terms not yet in sorted / tri
	tri     map[uint32][]uint32
	byPath  map[string]uint32
}

func newIndex() *Index {
	return &Index{
		dict:   make(map[string]uint32),
		tri:    make(map[uint32][]uint32),
		byPath: make(map[string]uint32),
	}
}

func (ix *Index) add(d *Doc, a *analyzed) {
	if old, ok := ix.byPath[d.Path]; ok {
		ix.remove(old)
	}
	id := uint32(len(ix.docs))
	d.ID = id
	ix.docs = append(ix.docs, d)
	ix.alive = append(ix.alive, true)
	ix.flen = append(ix.flen, a.flen)
	ix.nAlive++
	ix.nKind[d.Kind]++
	for f := 0; f < NF; f++ {
		ix.sumLen[f] += float64(a.flen[f])
	}
	for t, tp := range a.terms {
		tid, ok := ix.dict[t]
		if !ok {
			t = strings.Clone(t)
			tid = uint32(len(ix.terms))
			ix.dict[t] = tid
			ix.terms = append(ix.terms, t)
			ix.post = append(ix.post, nil)
			ix.pending = append(ix.pending, tid)
		}
		var pos []uint32
		if len(tp.pos) > 0 {
			pos = slices.Clip(tp.pos)
		}
		ix.post[tid] = append(ix.post[tid], Posting{Doc: id, TF: tp.tf, Pos: pos})
	}
	ix.byPath[d.Path] = id
}

func (ix *Index) remove(id uint32) {
	if int(id) >= len(ix.docs) || !ix.alive[id] {
		return
	}
	d := ix.docs[id]
	ix.alive[id] = false
	ix.nAlive--
	ix.nKind[d.Kind]--
	for f := 0; f < NF; f++ {
		ix.sumLen[f] -= float64(ix.flen[id][f])
	}
	if cur, ok := ix.byPath[d.Path]; ok && cur == id {
		delete(ix.byPath, d.Path)
	}
}

// finish folds newly seen terms into the prefix list and trigram index.
func (ix *Index) finish() {
	if len(ix.pending) == 0 {
		return
	}
	if len(ix.pending) > 2000 || len(ix.sorted) == 0 {
		ix.sorted = make([]uint32, len(ix.terms))
		for i := range ix.sorted {
			ix.sorted[i] = uint32(i)
		}
		slices.SortFunc(ix.sorted, func(a, b uint32) int { return strings.Compare(ix.terms[a], ix.terms[b]) })
	} else {
		for _, tid := range ix.pending {
			t := ix.terms[tid]
			i := sort.Search(len(ix.sorted), func(i int) bool { return ix.terms[ix.sorted[i]] >= t })
			ix.sorted = slices.Insert(ix.sorted, i, tid)
		}
	}
	for _, tid := range ix.pending {
		t := ix.terms[tid]
		if len(t) < 3 || len(t) > 24 {
			continue
		}
		gramsOf(t, func(g uint32) { ix.tri[g] = append(ix.tri[g], tid) })
	}
	ix.pending = ix.pending[:0]
}

func (ix *Index) df(tid uint32) int { return len(ix.post[tid]) }

// prefix returns up to limit terms that extend p (p itself excluded),
// most frequent first.
func (ix *Index) prefix(p string, limit int) []uint32 {
	i := sort.Search(len(ix.sorted), func(i int) bool { return ix.terms[ix.sorted[i]] >= p })
	var out []uint32
	for scanned := 0; i < len(ix.sorted) && scanned < 4000; i++ {
		tid := ix.sorted[i]
		t := ix.terms[tid]
		if !strings.HasPrefix(t, p) {
			break
		}
		scanned++
		if len(t) == len(p) {
			continue
		}
		out = append(out, tid)
	}
	slices.SortFunc(out, func(a, b uint32) int { return ix.df(b) - ix.df(a) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (ix *Index) posting(tid, doc uint32) *Posting {
	pl := ix.post[tid]
	i := sort.Search(len(pl), func(i int) bool { return pl[i].Doc >= doc })
	if i < len(pl) && pl[i].Doc == doc {
		return &pl[i]
	}
	return nil
}

// hasPhrase reports whether the terms appear at consecutive body positions.
func (ix *Index) hasPhrase(doc uint32, tids []uint32) bool {
	if len(tids) == 0 {
		return true
	}
	ps := make([][]uint32, len(tids))
	for i, t := range tids {
		p := ix.posting(t, doc)
		if p == nil {
			return false
		}
		ps[i] = p.Pos
	}
	if len(tids) == 1 {
		return true
	}
	for _, p0 := range ps[0] {
		ok := true
		for i := 1; i < len(ps); i++ {
			if _, found := slices.BinarySearch(ps[i], p0+uint32(i)); !found {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// ---- spelling correction over the term dictionary ----

func gramsOf(t string, fn func(uint32)) {
	s := "\x02" + t + "\x03"
	for i := 0; i+3 <= len(s); i++ {
		fn(uint32(s[i])<<16 | uint32(s[i+1])<<8 | uint32(s[i+2]))
	}
}

// correct finds the most common indexed term within edit distance 1 or 2.
func (ix *Index) correct(w string) (string, bool) {
	if len(w) < 3 || len(w) > 24 {
		return "", false
	}
	counts := make(map[uint32]int)
	n := 0
	gramsOf(w, func(g uint32) {
		n++
		for _, tid := range ix.tri[g] {
			counts[tid]++
		}
	})
	minShared := n / 3
	if minShared < 1 {
		minShared = 1
	}
	type cand struct {
		tid uint32
		c   int
	}
	var cs []cand
	for tid, c := range counts {
		if c < minShared {
			continue
		}
		if d := len(ix.terms[tid]) - len(w); d > 2 || d < -2 {
			continue
		}
		cs = append(cs, cand{tid, c})
	}
	slices.SortFunc(cs, func(a, b cand) int { return b.c - a.c })
	if len(cs) > 400 {
		cs = cs[:400]
	}
	maxD := 1
	if len(w) >= 6 {
		maxD = 2
	}
	best, bestD, bestDF := "", maxD+1, 0
	for _, c := range cs {
		t := ix.terms[c.tid]
		d := osaDistance(w, t, maxD)
		if d > maxD {
			continue
		}
		df := ix.df(c.tid)
		if d < bestD || d == bestD && df > bestDF {
			best, bestD, bestDF = t, d, df
		}
	}
	return best, best != ""
}

// osaDistance is the optimal-string-alignment edit distance (transpositions
// count as one edit), giving up early once it exceeds max.
func osaDistance(a, b string, max int) int {
	ra, rb := []rune(a), []rune(b)
	n, m := len(ra), len(rb)
	if n-m > max || m-n > max {
		return max + 1
	}
	prev2 := make([]int, m+1)
	prev := make([]int, m+1)
	cur := make([]int, m+1)
	for j := 0; j <= m; j++ {
		prev[j] = j
	}
	for i := 1; i <= n; i++ {
		cur[0] = i
		rowMin := cur[0]
		for j := 1; j <= m; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			v := min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				v = min(v, prev2[j-2]+1)
			}
			cur[j] = v
			rowMin = min(rowMin, v)
		}
		if rowMin > max {
			return max + 1
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return prev[m]
}
