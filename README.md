# halo

A personal search engine for your code, notes and docs. One Go binary, standard library only. The inverted index, ranking, crawler and HTML parser are all written from scratch.

```
halo                                  # start + open http://127.0.0.1:4242
halo add D:\Coding                    # index a folder (kept in sync while running)
halo crawl https://docs.python.org/3/library/ -max 300
halo ListenAndServe                   # search from the terminal
halo rm go                            # forget a source (label, folder, host or URL)
```

## What's inside

- **Inverted index** with BM25F over four fields: file name/title, path, symbols, body
- **Code-aware tokenizer**: `parseConfig`, `parse_config` and `PARSE_CONFIG` all match each other and the words `parse config`
- **Definition cards**: search a function name and its source appears at the top, like Google's answer box. Doc headings give prose answers.
- **Spelling correction** (trigram index + edit distance), **instant search** with prefix expansion, **ghost completion** (Tab)
- **Phrases** `"exact words"`, **filters** `lang:go ext:md kind:web path:src repo:x site:host sym:Name newer:7d`, **exclusion** `-word`
- **Regex grep** across everything: `/TODO\(\w+\)/`, smart case
- **Bangs**: `!g !gh !so !mdn !py !go !npm !rs !hn` jump to the web
- **Crawler**: obeys robots.txt and Crawl-delay, rate-limited, dedupes by content, strips navigation chrome; **PageRank** over the link graph
- **Live sync**: honours `.gitignore`, skips binaries, secrets, lockfiles and minified files; changed files are reindexed within seconds
- **UI**: instant results, highlighted snippets, code preview with a match minimap, `vscode://` links that open at the exact line, keyboard-driven (`?` lists the shortcuts)

The index lives in `data/store.gob` next to the binary (override with `HALO_HOME`; port with `HALO_PORT`).
Build with `go build -o halo.exe .`. Run the tests with `go test ./...`.
