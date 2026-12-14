# html-bloat-audit

[![CI](https://github.com/m87wheeler/html-bloat-audit/actions/workflows/ci.yml/badge.svg)](https://github.com/m87wheeler/html-bloat-audit/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**See what a page's HTML is actually made of.**

`html-bloat-audit` fetches a page (or reads a saved `.html` file) and writes a
Markdown report that breaks the raw HTML down byte by byte: which regions are
heaviest, which tags, attributes and class strings cost the most, how much is
duplicated SVG or repeated markup, and what to fix first.

It's a single Go file using only the standard library, with no dependencies.

> It analyses the HTML the **server sends**, not the DOM after JavaScript runs.
> That's the payload that drives TTFB, transfer size and HTML parse time, and
> it's what search engines see first.

## Why

Server-rendered and hydrated frameworks (Next.js, Nuxt, Astro, etc.) combined
with utility CSS can quietly turn a simple page into hundreds of kilobytes of
HTML. Lighthouse will tell you the document is large; this tool tells you
*why*, for example "the mega-nav is 38% of the page" or "this card template
repeats 48 times with the same 600-byte class strings".

## Install

With Go installed (1.21 or newer; the right toolchain is fetched automatically):

```sh
go install github.com/m87wheeler/html-bloat-audit@latest
```

This puts `html-bloat-audit` in `$(go env GOPATH)/bin`, which should be on
your `PATH`.

**No Go?** Download a pre-built binary for your OS from the
[Releases](https://github.com/m87wheeler/html-bloat-audit/releases) page.
On macOS, clear the download quarantine flag before first run:

```sh
xattr -d com.apple.quarantine ./html-bloat-audit-darwin-arm64
chmod +x ./html-bloat-audit-darwin-arm64
```

**From source:**

```sh
git clone https://github.com/m87wheeler/html-bloat-audit.git
cd html-bloat-audit
make build        # produces ./html-bloat-audit
```

## Usage

```sh
html-bloat-audit <url-or-file.html> [flags]
```

```sh
# Audit a live page; writes bloat-report-example-com-driving.md
html-bloat-audit https://example.com/driving

# Choose the output file and flag pages over a 150 KB HTML budget
html-bloat-audit https://example.com/driving -o driving.md -budget-kb 150

# Audit a saved file (e.g. "View source" → save, or curl output)
html-bloat-audit saved_page.html
```

Flags may go before or after the target, and `-flag` / `--flag` are equivalent.

| Flag | Default | Description |
|---|---|---|
| `-o`, `-output` | `bloat-report-<slug>.md` | Path of the Markdown report to write |
| `-budget-kb` | off | HTML size budget in KB (decoded); the summary shows over/under |
| `-top` | `15` | Rows per table |
| `-min-repeat-bytes` | `120` | Smallest subtree (in bytes) considered for duplicate/repetition analysis |
| `-user-agent` | `Mozilla/5.0 (compatible; HTMLBloatAudit/1.0)` | `User-Agent` header sent when fetching |

Some sites serve different HTML to bots and browsers. If the report looks
wrong, try a real browser user agent with `-user-agent`.

## What's in the report

All sizes are bytes of the raw HTML source.

1. **Summary**: decoded size, estimated gzip size, bytes on the wire,
   element count, DOM depth, and the split between markup, text, inline
   script/style, comments and removable whitespace. Optionally checked
   against your budget.
2. **Where the bytes live**: page regions (`<header>`, `<nav>`, `<main>`,
   `<footer>`, `<svg>`, …) with raw and gzip cost, plus the largest subtrees.
3. **Tag breakdown**: bytes and counts per tag.
4. **Attribute breakdown**: which attributes (`class`, `style`, `data-*`,
   `aria-*`, …) carry the most weight.
5. **Classes / Tailwind**: most expensive class tokens, repeated full
   class strings and variant prefixes (`md:`, `hover:`, `dark:`).
6. **Inline SVG**: total cost, duplicates and the largest icons.
7. **Repeated markup**: exact duplicate subtrees and repeated templates
   (same structure and classes, different text/links).
8. **Navigation and links**: every `<nav>` and link stats.
9. **Inline scripts, styles and data**: the largest inline scripts
   (hydration/JSON payloads show up here), `<style>` blocks, `style=""`
   attributes and base64 `data:` URIs.
10. **Suggested next steps**: auto-generated recommendations ranked by
    impact.

Example excerpt:

```markdown
## 1. Summary

| Metric | Value |
|---|---|
| HTML size (decoded) | 1.3 KB |
| HTML size (gzip -9, estimated) | 561 B |
| Elements | 28 |
| Max / average DOM depth | 6 / 3.4 |
| Tag markup (start/end tags incl. attributes) | 1.1 KB (82.1%) |
...

## 10. Suggested next steps (auto-generated)

- `<nav>` is 26.5% of the HTML. Keep top-level links in the initial HTML and fetch deeper levels on interaction, ...
- The top repeated template (`main.container > ul.grid > li.rounded-lg[1]`) appears 3 times and totals 561 B (41.4%). ...
- `class` attributes are 31.0% of the HTML. Extract the repeated class strings in section 5 into component classes.
```

## Limitations

- **No JavaScript execution.** Content injected client-side is not analysed.
  To audit the rendered DOM, save it from DevTools (`copy(document.documentElement.outerHTML)`)
  and pass the file.
- **Lenient built-in tokenizer**, not a full HTML5 parser. Unclosed tags
  (e.g. `<li>`) are closed by their parent. Good enough for size
  attribution, but not a validator.
- **Tailwind detection is heuristic.** It matches common utility prefixes.
- Fetching requests `gzip` only (so the wire size can be measured). Responses
  over 200 MB, HTTP status ≥ 400 and requests taking more than 30 s are
  treated as errors.

## Development

Run `make` to list all targets:

```text
help     Show this help
run      Run the audit via 'go run' (needs URL=...)
build    Build the binary (see BIN)
audit    Build (if needed) and run the binary (needs URL=...)
test     Run the tests
fmt      Format Go source
vet      Run go vet
check    Check formatting, vet and test (what CI runs)
dist     Cross-compile release binaries into dist/
clean    Remove the binary, dist/ and generated reports
```

```sh
make run URL=https://example.com/driving OUT=driving.md BUDGET=150
make check
```

### Releasing

Pushing a version tag builds binaries for macOS (arm64/amd64), Linux
(amd64/arm64) and Windows (amd64) and attaches them to a GitHub Release:

```sh
git tag v1.0.0
git push origin v1.0.0
```

## License

[MIT](LICENSE)
