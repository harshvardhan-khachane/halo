package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const version = "0.1.0"

var (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiAccent = "\x1b[1;38;5;221m"
	ansiPath   = "\x1b[38;5;117m"
	ansiMark   = "\x1b[1;38;5;220m"
	ansiGreen  = "\x1b[38;5;150m"
)

func usage() {
	fmt.Print(`halo: a personal search engine for your code, notes and docs

usage:
  halo                               start the server and open the UI
  halo serve [-port N] [-open] [-no-watch]
  halo add <folder> [-as label]      index a folder (kept in sync while serving)
  halo crawl <url> [-max 300] [-delay 250ms] [-workers 4] [-scope prefix]
  halo rm <folder|label|host|url>    forget a source
  halo reindex                       re-read every folder
  halo stats                         what is indexed
  halo <query...>                    search from the terminal  (-n 10, -kind code)

query syntax:
  "exact phrase"   -exclude   lang:go   ext:md   kind:code|note|web   path:src
  repo:name   site:host   sym:Name   newer:7d   /regex/   re:pattern
  !g !gh !so !mdn !py !go !npm !rs !yt !w !hn   jump to the web
`)
}

func main() {
	enableVT()
	if os.Getenv("NO_COLOR") != "" {
		ansiReset, ansiBold, ansiDim, ansiAccent, ansiPath, ansiMark, ansiGreen = "", "", "", "", "", "", ""
	}
	args := os.Args[1:]
	var err error
	if len(args) == 0 {
		err = cmdServe(nil, true)
	} else {
		switch cmd, rest := args[0], args[1:]; cmd {
		case "serve", "server", "up":
			err = cmdServe(rest, false)
		case "add", "rm", "remove", "crawl", "reindex":
			err = cmdAdmin(cmd, rest)
		case "search", "s", "q":
			err = cmdSearch(rest)
		case "stats", "status":
			err = cmdStats()
		case "help", "-h", "--help", "-help":
			usage()
		case "version", "--version":
			fmt.Println("halo", version)
		default:
			err = cmdSearch(args)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "halo:", err)
		os.Exit(1)
	}
}

func dataDir() string {
	if d := os.Getenv("HALO_HOME"); d != "" {
		return d
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		l := strings.ToLower(dir)
		if !strings.Contains(l, "go-build") && !strings.HasPrefix(l, strings.ToLower(os.TempDir())) {
			return filepath.Join(dir, "data")
		}
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".halo")
}

func port() int {
	if p, err := strconv.Atoi(os.Getenv("HALO_PORT")); err == nil && p > 0 {
		return p
	}
	return 4242
}

func serverBase() string { return fmt.Sprintf("http://127.0.0.1:%d", port()) }

func serverUpAt(base string) bool {
	c := http.Client{Timeout: 400 * time.Millisecond}
	r, err := c.Get(base + "/api/ping")
	if err != nil {
		return false
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode == 200 && string(b) == "halo"
}

// parseInterspersed lets flags come after positional arguments.
func parseInterspersed(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		fs.Parse(args)
		args = fs.Args()
		if len(args) == 0 {
			return pos
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func cmdAdmin(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	req := adminReq{Cmd: cmd}
	var delay time.Duration
	switch cmd {
	case "add":
		fs.StringVar(&req.Label, "as", "", "label shown for this folder")
	case "crawl":
		fs.IntVar(&req.Max, "max", 300, "most pages to fetch")
		fs.DurationVar(&delay, "delay", 250*time.Millisecond, "time between requests")
		fs.IntVar(&req.Workers, "workers", 4, "parallel requests")
		fs.StringVar(&req.Scope, "scope", "", "only follow links starting with this URL")
	}
	req.Args = parseInterspersed(fs, args)
	req.Delay = delay.String()
	if cmd == "add" {
		for i, a := range req.Args {
			abs, err := filepath.Abs(a)
			if err != nil {
				return err
			}
			req.Args[i] = abs
		}
	}
	if base := serverBase(); serverUpAt(base) {
		body, _ := json.Marshal(req)
		hr, _ := http.NewRequest("POST", base+"/api/admin", bytes.NewReader(body))
		hr.Header.Set("X-Halo", "1")
		hr.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(hr)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			b, _ := io.ReadAll(resp.Body)
			return errors.New(strings.TrimSpace(string(b)))
		}
		_, err = io.Copy(os.Stdout, resp.Body)
		return err
	}
	e, err := openEngine(dataDir())
	if err != nil {
		return err
	}
	if err := e.admin(context.Background(), req, os.Stdout); err != nil {
		return err
	}
	return e.save()
}

func fetchJSON(u string, v any) error {
	resp, err := http.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("server said %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func cmdStats() error {
	var st Stats
	if base := serverBase(); serverUpAt(base) {
		if err := fetchJSON(base+"/api/stats", &st); err != nil {
			return err
		}
	} else {
		e, err := openEngine(dataDir())
		if err != nil {
			return err
		}
		st = e.stats()
	}
	fmt.Printf("\n  %s◯ halo%s %s   %s%s%s\n\n", ansiAccent, ansiReset, st.Version, ansiDim, st.DataDir, ansiReset)
	fmt.Printf("  %s docs  (%s code · %s notes · %s web)\n", comma(st.Docs), comma(st.Code), comma(st.Notes), comma(st.Web))
	fmt.Printf("  %s terms · %s postings · %s of text\n\n", comma(st.Terms), comma(st.Postings), bytesHuman(st.Bytes))
	for _, r := range st.Roots {
		fmt.Printf("  %s▸%s %-14s %6s  %s%s%s\n", ansiGreen, ansiReset, r.Label, comma(r.Docs), ansiDim, r.Path, ansiReset)
	}
	for _, s := range st.Sites {
		fmt.Printf("  %s◆%s %-14s %6s  %s%s%s\n", ansiPath, ansiReset, s.Host, comma(s.Docs), ansiDim, s.Seed, ansiReset)
	}
	fmt.Println()
	return nil
}

func cmdSearch(args []string) error {
	per, kind, asJSON := 10, "", false
	var words []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case (a == "-n" || a == "--n") && i+1 < len(args):
			per, _ = strconv.Atoi(args[i+1])
			i++
		case (a == "-kind" || a == "--kind") && i+1 < len(args):
			kind = args[i+1]
			i++
		case a == "-json" || a == "--json":
			asJSON = true
		default:
			words = append(words, a)
		}
	}
	q := strings.Join(words, " ")
	if strings.TrimSpace(q) == "" {
		usage()
		return nil
	}
	var res SearchResult
	local := false
	if base := serverBase(); serverUpAt(base) {
		v := url.Values{"q": {q}, "per": {strconv.Itoa(per)}, "kind": {kind}}
		if err := fetchJSON(base+"/api/search?"+v.Encode(), &res); err != nil {
			return err
		}
	} else {
		e, err := openEngine(dataDir())
		if err != nil {
			return err
		}
		res = *e.Search(parseQuery(q, false), SearchOpts{Per: per, Kind: kind})
		local = true
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	printResults(&res, q)
	if local {
		fmt.Printf("  %s(searched without a server; run `halo` for instant results)%s\n\n", ansiDim, ansiReset)
	}
	return nil
}

func link(target, text string) string {
	if os.Getenv("WT_SESSION") == "" && os.Getenv("TERM_PROGRAM") != "vscode" {
		return text
	}
	return "\x1b]8;;" + target + "\x1b\\" + text + "\x1b]8;;\x1b\\"
}

func printResults(res *SearchResult, q string) {
	fmt.Printf("\n  %s◯%s %s%s%s   %s%s results · %s%s\n", ansiAccent, ansiReset, ansiBold, q, ansiReset, ansiDim,
		comma(res.Total), tookHuman(res.TookUS), ansiReset)
	if res.Bang != "" {
		fmt.Printf("  → %s\n", link(res.Bang, res.Bang))
	}
	if res.Error != "" {
		fmt.Printf("  %s\n", res.Error)
	}
	if res.Corrected != "" {
		fmt.Printf("  %sshowing results for%s %s%s%s\n", ansiDim, ansiReset, ansiBold, res.Corrected, ansiReset)
	}
	if res.Partial {
		fmt.Printf("  %s(no doc has every word; showing partial matches)%s\n", ansiDim, ansiReset)
	}
	var re *regexp.Regexp
	if res.Regex {
		src := res.Pattern
		if !hasUpper(src) {
			src = "(?i)" + src
		}
		re, _ = regexp.Compile(src)
	}
	hl := func(s string) string {
		var rs [][2]int
		if re != nil {
			for _, m := range re.FindAllStringIndex(s, -1) {
				rs = append(rs, [2]int{m[0], m[1]})
			}
		} else {
			rs = markRanges(s, res.Terms)
		}
		var b strings.Builder
		last := 0
		for _, r := range rs {
			b.WriteString(s[last:r[0]])
			b.WriteString(ansiMark + s[r[0]:r[1]] + ansiReset)
			last = r[1]
		}
		b.WriteString(s[last:])
		return b.String()
	}
	fmt.Println()
	if f := res.Featured; f != nil {
		where := f.Rel
		if !f.Prose {
			where += ":" + strconv.Itoa(f.Line)
		}
		fmt.Printf("  %s★ %s%s %s%s%s  %s\n", ansiAccent, f.SymKind, ansiReset, ansiBold, f.Name, ansiReset, link(f.URL, ansiPath+where+ansiReset))
		for i, l := range f.Lines {
			if i >= 12 {
				fmt.Printf("  %s     ┆ …%s\n", ansiDim, ansiReset)
				break
			}
			n := ""
			if !f.Prose {
				n = strconv.Itoa(f.Start + i)
			}
			fmt.Printf("  %s%5s ┆%s %s\n", ansiDim, n, ansiReset, hl(clipRunes(strings.ReplaceAll(l, "\t", "  "), 110)))
		}
		fmt.Println()
	}
	for i, h := range res.Hits {
		loc := h.Rel
		if h.Kind == "web" {
			loc = h.Path
		} else if h.Line > 0 {
			loc += ":" + strconv.Itoa(h.Line)
		}
		extra := h.Lang
		if h.Kind == "web" {
			extra = clipRunes(h.Title, 50)
		}
		if h.Count > 0 {
			extra += fmt.Sprintf(" · %d matches", h.Count)
		}
		fmt.Printf("  %s%2d%s  %s  %s%s%s\n", ansiDim, i+1, ansiReset, link(h.URL, ansiPath+loc+ansiReset), ansiDim, extra, ansiReset)
		for _, s := range h.Snippet {
			n := strconv.Itoa(s.N)
			if h.Kind == "web" {
				n = ""
			}
			fmt.Printf("      %s%5s │%s %s\n", ansiDim, n, ansiReset, hl(clipRunes(strings.ReplaceAll(s.Text, "\t", "  "), 110)))
		}
		fmt.Println()
	}
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

func comma(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func tookHuman(us int64) string {
	if us < 1000 {
		return fmt.Sprintf("%d µs", us)
	}
	return fmt.Sprintf("%.2f ms", float64(us)/1000)
}

func bytesHuman(b int64) string {
	switch {
	case b > 1<<30:
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	case b > 1<<20:
		return fmt.Sprintf("%.1f MB", float64(b)/(1<<20))
	case b > 1<<10:
		return fmt.Sprintf("%.1f KB", float64(b)/(1<<10))
	}
	return fmt.Sprintf("%d B", b)
}

func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	cmd.Start()
}
