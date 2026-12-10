package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

type fileEntry struct {
	path  string
	rel   string
	mtime int64 // unix ms
	size  int64
}

const (
	maxFileSize  = 1 << 20
	maxRootFiles = 250000
)

var skipDirs = set("node_modules", "__pycache__", "venv", "dist", "build", "target", "bin", "obj",
	"vendor", "coverage", "site-packages", "bower_components", "testdata", "Pods", "DerivedData")

var binExts = set("exe", "dll", "so", "dylib", "lib", "a", "o", "obj", "pdb", "exp", "ilk", "class", "jar",
	"pyc", "pyo", "wasm", "bin", "dat", "gguf", "ggml", "safetensors", "pt", "pth", "onnx", "ckpt", "h5",
	"npy", "npz", "pkl", "parquet", "arrow", "db", "sqlite", "sqlite3", "gob", "tmp",
	"zip", "gz", "tgz", "bz2", "xz", "zst", "7z", "rar", "tar", "iso", "dmg", "msi", "cab", "deb", "rpm",
	"png", "jpg", "jpeg", "gif", "webp", "bmp", "ico", "icns", "tif", "tiff", "psd", "svg", "avif", "heic",
	"mp3", "mp4", "wav", "flac", "ogg", "mov", "avi", "mkv", "webm", "m4a",
	"pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "odt",
	"woff", "woff2", "ttf", "otf", "eot", "map", "pem", "key", "p12", "pfx", "crt", "der", "lockb", "lnk")

var skipNames = set("package-lock.json", "yarn.lock", "pnpm-lock.yaml", "Cargo.lock", "go.sum",
	"poetry.lock", "composer.lock", "Gemfile.lock", "id_rsa", "id_ed25519", "id_ecdsa")

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func skipFile(name string) bool {
	if strings.HasPrefix(name, ".") || skipNames[name] {
		return true
	}
	l := strings.ToLower(name)
	if strings.HasSuffix(l, ".min.js") || strings.HasSuffix(l, ".min.css") {
		return true
	}
	if strings.Contains(l, "credential") || strings.Contains(l, "secret") {
		return true
	}
	return binExts[strings.TrimPrefix(filepath.Ext(l), ".")]
}

// ---- .gitignore ----

type ignoreRule struct {
	base    string // folder of the .gitignore, relative to the root ("" = root)
	re      *regexp.Regexp
	neg     bool
	dirOnly bool
}

func parseGitignore(data []byte, base string) []ignoreRule {
	var out []ignoreRule
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, " \r\t")
		if line == "" || line[0] == '#' {
			continue
		}
		r := ignoreRule{base: base}
		if line[0] == '!' {
			r.neg = true
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		if line == "" {
			continue
		}
		anchored := strings.Contains(line, "/")
		line = strings.TrimPrefix(line, "/")
		re, err := regexp.Compile(globToRegex(line, anchored))
		if err != nil {
			continue
		}
		r.re = re
		out = append(out, r)
	}
	return out
}

func globToRegex(p string, anchored bool) string {
	var b strings.Builder
	b.WriteString("^")
	if !anchored {
		b.WriteString("(?:.*/)?")
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				if i+2 < len(p) && p[i+2] == '/' {
					b.WriteString("(?:.*/)?")
					i += 2
				} else {
					b.WriteString(".*")
					i++
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[':
			if j := strings.IndexByte(p[i:], ']'); j > 1 {
				b.WriteString(strings.Replace(p[i:i+j+1], "[!", "[^", 1))
				i += j
			} else {
				b.WriteString(`\[`)
			}
		case '\\':
			if i+1 < len(p) {
				i++
				b.WriteString(regexp.QuoteMeta(string(p[i])))
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return b.String()
}

// ignored applies rules in order; the last matching rule wins, as in git.
func ignored(rules []ignoreRule, rel string, isDir bool) bool {
	res := false
	for _, r := range rules {
		sub := rel
		if r.base != "" {
			if !strings.HasPrefix(rel, r.base+"/") {
				continue
			}
			sub = rel[len(r.base)+1:]
		}
		if r.dirOnly && !isDir {
			continue
		}
		if r.re.MatchString(sub) {
			res = !r.neg
		}
	}
	return res
}

func scanRoot(r Root) ([]fileEntry, error) {
	st, err := os.Stat(r.Path)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", r.Path)
	}
	var out []fileEntry
	var rules []ignoreRule
	err = filepath.WalkDir(r.Path, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			if de != nil && de.IsDir() && p != r.Path {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(r.Path, p)
		rel = filepath.ToSlash(rel)
		name := de.Name()
		if de.IsDir() {
			if rel != "." {
				if skipDirs[name] || strings.HasPrefix(name, ".") && name != ".github" || ignored(rules, rel, true) {
					return filepath.SkipDir
				}
			}
			if data, err := os.ReadFile(filepath.Join(p, ".gitignore")); err == nil {
				base := rel
				if base == "." {
					base = ""
				}
				rules = append(rules, parseGitignore(data, base)...)
			}
			return nil
		}
		if !de.Type().IsRegular() || skipFile(name) || ignored(rules, rel, false) {
			return nil
		}
		info, err := de.Info()
		if err != nil || info.Size() == 0 || info.Size() > maxFileSize {
			return nil
		}
		out = append(out, fileEntry{p, rel, info.ModTime().UnixMilli(), info.Size()})
		if len(out) >= maxRootFiles {
			return filepath.SkipAll
		}
		return nil
	})
	return out, err
}

// ---- reading files ----

func decodeText(b []byte) (string, bool) {
	if len(b) >= 2 && (b[0] == 0xFF && b[1] == 0xFE || b[0] == 0xFE && b[1] == 0xFF) {
		le := b[0] == 0xFF
		u := make([]uint16, (len(b)-2)/2)
		for i := range u {
			lo, hi := b[2+2*i], b[3+2*i]
			if !le {
				lo, hi = hi, lo
			}
			u[i] = uint16(lo) | uint16(hi)<<8
		}
		b = []byte(string(utf16.Decode(u)))
	} else if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		b = b[3:]
	}
	head := b
	if len(head) > 8000 {
		head = head[:8000]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return "", false
	}
	s := string(b)
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	if strings.IndexByte(s, 0x1b) >= 0 {
		s = ansiRe.ReplaceAllString(s, "")
	}
	return strings.ReplaceAll(s, "\r\n", "\n"), true
}

func looksMinified(s string) bool {
	return len(s) > 30000 && strings.Count(s, "\n") < len(s)/1000
}

// ansiRe matches terminal color codes that end up in captured logs.
var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -\/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

var excalidrawTextRe = regexp.MustCompile(`"text"\s*:\s*"((?:[^"\\]|\\.)*)"`)

func excalidrawText(s string) string {
	var out []string
	for _, m := range excalidrawTextRe.FindAllStringSubmatch(s, -1) {
		if t, err := strconv.Unquote(`"` + m[1] + `"`); err == nil && strings.TrimSpace(t) != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n")
}

func loadFile(r Root, fe fileEntry) *Doc {
	data, err := os.ReadFile(fe.path)
	if err != nil {
		return nil
	}
	text, ok := decodeText(data)
	if !ok {
		return nil
	}
	name := filepath.Base(fe.path)
	lname := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lname, ".excalidraw.md"):
		if i := strings.Index(text, "## Drawing"); i >= 0 {
			text = text[:i]
		}
		text = strings.TrimRight(text, "% \n")
	case strings.HasSuffix(lname, ".excalidraw"):
		text = excalidrawText(text)
	case looksMinified(text):
		return nil
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	lang := detectLang(name)
	repo := r.Label
	if i := strings.IndexByte(fe.rel, '/'); i > 0 {
		repo = fe.rel[:i]
	}
	d := &Doc{
		Kind: kindOf(lang), Path: fe.path, Rel: r.Label + "/" + fe.rel, Root: r.Path, Repo: repo,
		Title: name, Lang: lang, Content: text, MTime: fe.mtime, Size: fe.size,
	}
	d.Symbols = extractSymbols(lang, text)
	return d
}

var extLang = map[string]string{
	"go": "go", "py": "py", "pyi": "py", "js": "js", "mjs": "js", "cjs": "js", "jsx": "js",
	"ts": "ts", "tsx": "ts", "mts": "ts", "cts": "ts", "rs": "rs", "c": "c", "h": "c",
	"cc": "cpp", "cpp": "cpp", "cxx": "cpp", "hpp": "cpp", "hh": "cpp", "hxx": "cpp", "cu": "cpp", "cuh": "cpp",
	"cs": "cs", "java": "java", "kt": "kt", "kts": "kt", "swift": "swift", "rb": "rb", "php": "php",
	"scala": "scala", "lua": "lua", "sh": "sh", "bash": "sh", "zsh": "sh", "fish": "sh",
	"ps1": "ps1", "psm1": "ps1", "psd1": "ps1", "bat": "bat", "cmd": "bat", "sql": "sql",
	"html": "html", "htm": "html", "xml": "xml", "xaml": "xml", "csproj": "xml", "css": "css", "scss": "css",
	"sass": "css", "less": "css", "json": "json", "jsonc": "json", "jsonl": "json", "ipynb": "json", "excalidraw": "json",
	"yaml": "yaml", "yml": "yaml", "toml": "toml", "ini": "ini", "cfg": "ini", "conf": "ini", "properties": "ini",
	"md": "md", "markdown": "md", "mdx": "md", "txt": "txt", "rst": "rst", "org": "org", "adoc": "adoc", "tex": "tex",
	"proto": "proto", "graphql": "graphql", "gql": "graphql", "vue": "vue", "svelte": "svelte", "dart": "dart",
	"r": "r", "jl": "jl", "zig": "zig", "nim": "nim", "ex": "ex", "exs": "ex", "erl": "erl", "hs": "hs",
	"ml": "ml", "clj": "clj", "tf": "tf", "gradle": "gradle", "cmake": "cmake", "mk": "make",
	"log": "log", "out": "log", "csv": "csv", "tsv": "csv", "s": "asm", "asm": "asm", "pl": "perl",
	"vim": "vim", "el": "lisp", "lisp": "lisp", "nix": "nix", "template": "txt", "verified": "txt",
}

func detectLang(name string) string {
	l := strings.ToLower(name)
	switch l {
	case "makefile", "gnumakefile":
		return "make"
	case "dockerfile", "containerfile":
		return "docker"
	case "cmakelists.txt":
		return "cmake"
	}
	if strings.HasPrefix(l, "dockerfile") {
		return "docker"
	}
	ext := strings.TrimPrefix(filepath.Ext(l), ".")
	if lang, ok := extLang[ext]; ok {
		return lang
	}
	if ext == "" {
		return "txt"
	}
	return ext
}

func kindOf(lang string) Kind {
	switch lang {
	case "md", "txt", "rst", "org", "adoc", "log", "tex":
		return KindNote
	}
	return KindCode
}
