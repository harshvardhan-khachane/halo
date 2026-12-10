package main

import (
	"bufio"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Kind uint8

const (
	KindCode Kind = iota
	KindNote
	KindWeb
)

func (k Kind) String() string {
	switch k {
	case KindNote:
		return "note"
	case KindWeb:
		return "web"
	}
	return "code"
}

type Symbol struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	Line int    `json:"line"`
}

type Doc struct {
	ID      uint32
	Kind    Kind
	Path    string // absolute file path, or URL
	Rel     string // label/relative/path, or host/path
	Root    string // root folder, or host
	Repo    string // first folder under the root, or host
	Title   string
	Lang    string
	Content string
	Symbols []Symbol
	Links   []string
	MTime   int64 // unix milliseconds
	Size    int64
	Rank    float64 // PageRank, scaled so the average page is 1
}

type Root struct {
	Path  string
	Label string
}

type Site struct {
	Seed  string
	Scope string
	Max   int
	When  int64
}

type Config struct {
	Roots []Root
	Sites []Site
}

type storeFile struct {
	Version int
	Config  Config
	Docs    []*Doc
}

const storeVersion = 1

type Engine struct {
	mu        sync.RWMutex
	ix        *Index
	cfg       Config
	dir       string
	loadTook  time.Duration
	saveMu    sync.Mutex
	dirty     atomic.Bool
	changedAt atomic.Int64
	skip      sync.Map // path -> mtime of files read and rejected (binary, minified)
}

func (e *Engine) storePath() string { return filepath.Join(e.dir, "store.gob") }

func openEngine(dir string) (*Engine, error) {
	e := &Engine{ix: newIndex(), dir: dir}
	t0 := time.Now()
	f, err := os.Open(e.storePath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return e, nil
		}
		return nil, err
	}
	defer f.Close()
	var sf storeFile
	if err := gob.NewDecoder(bufio.NewReaderSize(f, 1<<20)).Decode(&sf); err != nil {
		return nil, fmt.Errorf("reading %s: %w", e.storePath(), err)
	}
	e.cfg = sf.Config
	e.indexDocs(sf.Docs)
	e.loadTook = time.Since(t0)
	return e, nil
}

func (e *Engine) markDirty() {
	e.dirty.Store(true)
	e.changedAt.Store(time.Now().UnixNano())
}

func (e *Engine) save() error {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		return err
	}
	tmp := e.storePath() + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	e.dirty.Store(false)
	e.mu.RLock()
	sf := storeFile{Version: storeVersion, Config: e.cfg}
	sf.Docs = make([]*Doc, 0, e.ix.nAlive)
	for id, d := range e.ix.docs {
		if e.ix.alive[id] {
			sf.Docs = append(sf.Docs, d)
		}
	}
	err = gob.NewEncoder(bw).Encode(&sf)
	e.mu.RUnlock()
	if err == nil {
		err = bw.Flush()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		e.dirty.Store(true)
		return err
	}
	return os.Rename(tmp, e.storePath())
}

// runJobs loads documents on every core, analyzes them off the lock, and
// adds them to the index. A job returns (nil, path) to drop path's document.
func (e *Engine) runJobs(n int, job func(i int) (*Doc, string)) (added int) {
	if n == 0 {
		return 0
	}
	type result struct {
		doc  *Doc
		path string
		a    *analyzed
	}
	idx := make(chan int, 256)
	out := make(chan result, 256)
	var wg sync.WaitGroup
	for w := 0; w < runtime.NumCPU(); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				d, p := job(i)
				r := result{doc: d, path: p}
				if d != nil {
					r.a = analyze(d)
				}
				out <- r
			}
		}()
	}
	go func() {
		for i := 0; i < n; i++ {
			idx <- i
		}
		close(idx)
		wg.Wait()
		close(out)
	}()
	e.mu.Lock()
	k := 0
	for r := range out {
		if r.doc == nil {
			if id, ok := e.ix.byPath[r.path]; ok {
				e.ix.remove(id)
			}
		} else {
			e.ix.add(r.doc, r.a)
			added++
		}
		if k++; k%2048 == 0 { // let searches in during big loads
			e.mu.Unlock()
			e.mu.Lock()
		}
	}
	e.ix.finish()
	e.mu.Unlock()
	return added
}

func (e *Engine) indexDocs(docs []*Doc) {
	e.runJobs(len(docs), func(i int) (*Doc, string) { return docs[i], docs[i].Path })
}

func (e *Engine) roots() []Root {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Clone(e.cfg.Roots)
}

func samePath(a, b string) bool { return strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) }

func within(child, parent string) bool {
	c := strings.ToLower(filepath.Clean(child)) + string(filepath.Separator)
	p := strings.ToLower(filepath.Clean(parent))
	if !strings.HasSuffix(p, string(filepath.Separator)) {
		p += string(filepath.Separator)
	}
	return strings.HasPrefix(c, p) && c != p
}

// dropDocs removes every live doc matching pred. Caller holds e.mu.
func (e *Engine) dropDocs(pred func(*Doc) bool) int {
	n := 0
	for id, d := range e.ix.docs {
		if e.ix.alive[id] && pred(d) {
			e.ix.remove(uint32(id))
			n++
		}
	}
	return n
}

func (e *Engine) addRoot(path, label string, w io.Writer) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a folder", abs)
	}
	if label == "" {
		label = filepath.Base(abs)
		if label == "." || label == string(filepath.Separator) || strings.HasSuffix(label, ":\\") {
			label = strings.TrimSuffix(filepath.VolumeName(abs), ":")
		}
	}
	e.mu.Lock()
	for _, r := range e.cfg.Roots {
		if samePath(r.Path, abs) {
			e.mu.Unlock()
			fmt.Fprintf(w, "%s is already indexed; rescanning\n", abs)
			_, err := e.rescan([]Root{r}, w, true, false)
			return err
		}
		if within(abs, r.Path) {
			e.mu.Unlock()
			return fmt.Errorf("%s is already covered by %s", abs, r.Path)
		}
	}
	var keep []Root
	for _, r := range e.cfg.Roots {
		if within(r.Path, abs) {
			old := r.Path
			e.dropDocs(func(d *Doc) bool { return d.Kind != KindWeb && d.Root == old })
			fmt.Fprintf(w, "folding %s into the new root\n", old)
			continue
		}
		keep = append(keep, r)
	}
	root := Root{Path: abs, Label: label}
	e.cfg.Roots = append(keep, root)
	e.mu.Unlock()
	e.markDirty()
	_, err = e.rescan([]Root{root}, w, true, false)
	return err
}

// rescan brings the index in line with the files under roots: new and
// modified files are (re)indexed, deleted ones dropped.
func (e *Engine) rescan(roots []Root, w io.Writer, verbose, force bool) (int, error) {
	t0 := time.Now()
	type job struct {
		root Root
		fe   fileEntry
	}
	var jobs []job
	seen := make(map[string]bool)
	scanned := make(map[string]bool)
	var firstErr error
	files := 0
	for _, r := range roots {
		entries, err := scanRoot(r)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		scanned[r.Path] = true
		files += len(entries)
		e.mu.RLock()
		for _, fe := range entries {
			seen[fe.path] = true
			if !force {
				if id, ok := e.ix.byPath[fe.path]; ok {
					if d := e.ix.docs[id]; d.MTime == fe.mtime && d.Size == fe.size {
						continue
					}
				} else if m, ok := e.skip.Load(fe.path); ok && m.(int64) == fe.mtime {
					continue
				}
			}
			jobs = append(jobs, job{r, fe})
		}
		e.mu.RUnlock()
	}
	e.mu.Lock()
	removed := e.dropDocs(func(d *Doc) bool { return d.Kind != KindWeb && scanned[d.Root] && !seen[d.Path] })
	e.mu.Unlock()
	added := e.runJobs(len(jobs), func(i int) (*Doc, string) {
		j := jobs[i]
		d := loadFile(j.root, j.fe)
		if d == nil {
			e.skip.Store(j.fe.path, j.fe.mtime)
		}
		return d, j.fe.path
	})
	changes := added + removed
	if changes > 0 {
		e.markDirty()
	}
	if verbose {
		fmt.Fprintf(w, "✓ %d files scanned · %d indexed · %d removed · %s\n",
			files, added, removed, time.Since(t0).Round(time.Millisecond))
	}
	return changes, firstErr
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

func (e *Engine) removeSource(target string, w io.Writer) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	abs, _ := filepath.Abs(target)
	for i, r := range e.cfg.Roots {
		if strings.EqualFold(r.Label, target) || samePath(r.Path, target) || samePath(r.Path, abs) {
			root := r.Path
			n := e.dropDocs(func(d *Doc) bool { return d.Kind != KindWeb && d.Root == root })
			e.cfg.Roots = slices.Delete(e.cfg.Roots, i, i+1)
			fmt.Fprintf(w, "✓ removed folder %s (%d docs)\n", root, n)
			e.markDirty()
			return nil
		}
	}
	t := strings.TrimSuffix(strings.ToLower(target), "/")
	isURL := strings.Contains(t, "://")
	match := func(seedOrPath, host string) bool {
		if isURL {
			return strings.HasPrefix(strings.ToLower(seedOrPath), t)
		}
		return host == t
	}
	n := e.dropDocs(func(d *Doc) bool { return d.Kind == KindWeb && match(d.Path, strings.ToLower(d.Repo)) })
	var keep []Site
	for _, s := range e.cfg.Sites {
		if !match(s.Seed, hostOf(s.Seed)) {
			keep = append(keep, s)
		}
	}
	sites := len(e.cfg.Sites) - len(keep)
	e.cfg.Sites = keep
	if n == 0 && sites == 0 {
		return fmt.Errorf("no folder, label, host or URL matches %q", target)
	}
	computePageRank(e.ix)
	e.markDirty()
	fmt.Fprintf(w, "✓ removed %d pages and %d site(s)\n", n, sites)
	return nil
}

type adminReq struct {
	Cmd     string   `json:"cmd"`
	Args    []string `json:"args"`
	Label   string   `json:"label,omitempty"`
	Max     int      `json:"max,omitempty"`
	Delay   string   `json:"delay,omitempty"`
	Workers int      `json:"workers,omitempty"`
	Scope   string   `json:"scope,omitempty"`
}

func (e *Engine) admin(ctx context.Context, req adminReq, w io.Writer) error {
	switch req.Cmd {
	case "add":
		if len(req.Args) == 0 {
			return errors.New("usage: halo add <folder> [-as label]")
		}
		for _, a := range req.Args {
			if err := e.addRoot(a, req.Label, w); err != nil {
				return err
			}
		}
	case "rm", "remove":
		if len(req.Args) == 0 {
			return errors.New("usage: halo rm <folder|label|host|url>")
		}
		for _, a := range req.Args {
			if err := e.removeSource(a, w); err != nil {
				return err
			}
		}
	case "crawl":
		if len(req.Args) == 0 {
			return errors.New("usage: halo crawl <url> [-max 300] [-delay 250ms]")
		}
		delay, _ := time.ParseDuration(req.Delay)
		for _, a := range req.Args {
			o := crawlOpts{Max: req.Max, Delay: delay, Workers: req.Workers, Scope: req.Scope}
			if err := e.crawlSite(ctx, a, o, w); err != nil {
				return err
			}
		}
	case "reindex":
		_, err := e.rescan(e.roots(), w, true, true)
		return err
	default:
		return fmt.Errorf("unknown command %q", req.Cmd)
	}
	return nil
}

type RootStat struct {
	Path  string `json:"path"`
	Label string `json:"label"`
	Docs  int    `json:"docs"`
}

type SiteStat struct {
	Seed string `json:"seed"`
	Host string `json:"host"`
	Docs int    `json:"docs"`
}

type Stats struct {
	Docs     int        `json:"docs"`
	Code     int        `json:"code"`
	Notes    int        `json:"notes"`
	Web      int        `json:"web"`
	Terms    int        `json:"terms"`
	Postings int        `json:"postings"`
	Bytes    int64      `json:"bytes"`
	Roots    []RootStat `json:"roots"`
	Sites    []SiteStat `json:"sites"`
	LoadMS   int64      `json:"load_ms"`
	MemMB    int        `json:"mem_mb"`
	Version  string     `json:"version"`
	DataDir  string     `json:"data_dir"`
}

func (e *Engine) stats() Stats {
	e.mu.RLock()
	defer e.mu.RUnlock()
	s := Stats{Version: version, DataDir: e.dir, LoadMS: e.loadTook.Milliseconds(), Terms: len(e.ix.terms),
		Roots: []RootStat{}, Sites: []SiteStat{}}
	byRoot := map[string]int{}
	byHost := map[string]int{}
	for id, d := range e.ix.docs {
		if !e.ix.alive[id] {
			continue
		}
		s.Docs++
		s.Bytes += int64(len(d.Content))
		switch d.Kind {
		case KindCode:
			s.Code++
		case KindNote:
			s.Notes++
		case KindWeb:
			s.Web++
		}
		if d.Kind == KindWeb {
			byHost[strings.ToLower(d.Repo)]++
		} else {
			byRoot[d.Root]++
		}
	}
	for _, r := range e.cfg.Roots {
		s.Roots = append(s.Roots, RootStat{r.Path, r.Label, byRoot[r.Path]})
	}
	for _, st := range e.cfg.Sites {
		h := hostOf(st.Seed)
		s.Sites = append(s.Sites, SiteStat{st.Seed, h, byHost[h]})
	}
	for _, p := range e.ix.post {
		s.Postings += len(p)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	s.MemMB = int(ms.HeapAlloc >> 20)
	return s
}
