package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"time"
)

//go:embed ui/index.html
var uiHTML []byte

func cmdServe(args []string, openUI bool) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	p := fs.Int("port", port(), "port to listen on (127.0.0.1 only)")
	open := fs.Bool("open", false, "open the UI in a browser")
	noOpen := fs.Bool("no-open", false, "don't open a browser")
	noWatch := fs.Bool("no-watch", false, "don't watch folders for changes")
	interval := fs.Duration("interval", 4*time.Second, "how often to check folders for changes")
	fs.Parse(args)
	base := fmt.Sprintf("http://127.0.0.1:%d", *p)
	if serverUpAt(base) {
		fmt.Printf("halo is already running at %s\n", base)
		if (openUI || *open) && !*noOpen {
			openBrowser(base)
		}
		return nil
	}
	fmt.Printf("\n  %s◯ halo%s %s\n", ansiAccent, ansiReset, version)
	e, err := openEngine(dataDir())
	if err != nil {
		return err
	}
	st := e.stats()
	fmt.Printf("  %s%s docs · %s terms · loaded in %s%s\n", ansiDim, comma(st.Docs), comma(st.Terms),
		e.loadTook.Round(time.Millisecond), ansiReset)
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *p))
	if err != nil {
		return err
	}
	fmt.Printf("  ➜  %s%s%s\n\n", ansiBold, base, ansiReset)
	if st.Docs == 0 {
		fmt.Println("  nothing indexed yet: try `halo add D:\\Coding` or open Sources in the UI")
	}
	go e.watch(*interval, !*noWatch, os.Stdout)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		<-sig
		if e.dirty.Load() {
			fmt.Println("\n  saving index…")
			if err := e.save(); err != nil {
				fmt.Fprintln(os.Stderr, "  save failed:", err)
			}
		}
		os.Exit(0)
	}()
	if (openUI || *open) && !*noOpen {
		go openBrowser(base)
	}
	srv := &http.Server{Handler: e.routes(*p), ReadHeaderTimeout: 10 * time.Second}
	return srv.Serve(ln)
}

// watch keeps folders in sync and saves the index a moment after it changes.
func (e *Engine) watch(interval time.Duration, rescan bool, w io.Writer) {
	first := true
	for {
		if rescan || first {
			t0 := time.Now()
			n, _ := e.rescan(e.roots(), w, false, false)
			if n > 0 {
				fmt.Fprintf(w, "  ↻ %s  %d file change(s) indexed in %s\n", time.Now().Format("15:04:05"), n,
					time.Since(t0).Round(time.Millisecond))
			}
		}
		first = false
		if e.dirty.Load() && time.Since(time.Unix(0, e.changedAt.Load())) > 2*time.Second {
			if err := e.save(); err != nil {
				fmt.Fprintln(w, "  save failed:", err)
			}
		}
		time.Sleep(interval)
	}
}

func (e *Engine) routes(port int) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(uiHTML)
	})
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "halo") })
	mux.HandleFunc("GET /api/search", e.handleSearch)
	mux.HandleFunc("GET /api/doc", e.handleDoc)
	mux.HandleFunc("GET /api/stats", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, e.stats()) })
	mux.HandleFunc("POST /api/admin", e.handleAdmin)
	hosts := map[string]bool{
		fmt.Sprintf("127.0.0.1:%d", port): true,
		fmt.Sprintf("localhost:%d", port): true,
		fmt.Sprintf("[::1]:%d", port):     true,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts[r.Host] { // DNS-rebinding guard
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func (e *Engine) handleSearch(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	opt := SearchOpts{Kind: v.Get("kind"), Lang: v.Get("lang"), Source: v.Get("src"), Instant: v.Get("instant") == "1"}
	opt.Page, _ = strconv.Atoi(v.Get("page"))
	opt.Per, _ = strconv.Atoi(v.Get("per"))
	opt.Page = max(opt.Page, 0)
	opt.Per = min(max(opt.Per, 1), 100)
	writeJSON(w, e.Search(parseQuery(v.Get("q"), opt.Instant), opt))
}

func (e *Engine) handleDoc(w http.ResponseWriter, r *http.Request) {
	id64, err := strconv.ParseUint(r.URL.Query().Get("id"), 10, 32)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	id := uint32(id64)
	if int(id) >= len(e.ix.docs) || !e.ix.alive[id] {
		http.Error(w, "gone", http.StatusNotFound)
		return
	}
	d := e.ix.docs[id]
	syms := d.Symbols
	if syms == nil {
		syms = []Symbol{}
	}
	writeJSON(w, map[string]any{
		"id": d.ID, "kind": d.Kind.String(), "lang": d.Lang, "title": d.Title, "rel": d.Rel, "path": d.Path,
		"url": docURL(d, 1, nil), "content": d.Content, "symbols": syms, "mtime": d.MTime, "size": d.Size,
	})
}

type flushWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func (fw flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if fw.f != nil {
		fw.f.Flush()
	}
	return n, err
}

// handleAdmin runs add/rm/crawl/reindex and streams progress as text. The
// custom header can't be sent cross-origin without a preflight, which we
// never answer, so other sites can't drive it.
func (e *Engine) handleAdmin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Halo") != "1" {
		http.Error(w, "missing X-Halo header", http.StatusForbidden)
		return
	}
	var req adminReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	f, _ := w.(http.Flusher)
	fw := flushWriter{w, f}
	if err := e.admin(r.Context(), req, fw); err != nil {
		fmt.Fprintf(fw, "✗ %v\n", err)
	}
	if e.dirty.Load() {
		if err := e.save(); err != nil {
			fmt.Fprintf(fw, "✗ save failed: %v\n", err)
		}
	}
}
