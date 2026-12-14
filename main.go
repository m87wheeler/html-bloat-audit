// Command html-bloat-audit shows what a page's HTML is actually made of.
//
// Usage:
//
//	html-bloat-audit https://example.com/driving
//	html-bloat-audit https://example.com/driving -o driving.md -budget-kb 150
//	html-bloat-audit saved_page.html            (local file also works)
//
// Install with:
//
//	go install github.com/m87wheeler/html-bloat-audit@latest
//
// or run from a checkout with "go run . <url>".
//
// Standard library only. Flags may come before or after the target, with one
// or two leading dashes (-o and --o are the same).
//
// Reports (all sizes are bytes of the raw HTML source): overall size and gzip
// size, page regions, largest subtrees, tag and attribute breakdowns,
// class/Tailwind analysis, inline SVG duplication, exact duplicate subtrees,
// repeated templates, every <nav>, links, inline scripts/styles and
// auto-generated recommendations.
//
// It analyses the HTML the server SENDS, not the DOM after JavaScript runs.
package main

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"crypto/md5"
	"encoding/binary"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const defaultUA = "Mozilla/5.0 (compatible; HTMLBloatAudit/1.0)"

var voidTags = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true,
	"img": true, "input": true, "link": true, "meta": true, "param": true,
	"source": true, "track": true, "wbr": true,
}

// Elements whose content is raw text (no child tags are parsed inside).
var rawTextTags = map[string]bool{"script": true, "style": true, "textarea": true, "title": true}

// Heuristic for Tailwind-style utility classes (final segment after any variants).
var twRE = regexp.MustCompile(`^-?(?:p|m|px|py|pt|pb|pl|pr|ps|pe|mx|my|mt|mb|ml|mr|ms|me|w|h|size|min-w|max-w|min-h|max-h|` +
	`text|bg|border|rounded|flex|grid|gap|space|items|justify|font|leading|tracking|shadow|` +
	`opacity|z|top|left|right|bottom|inset|overflow|hidden|block|inline|absolute|relative|` +
	`fixed|sticky|cursor|transition|duration|ease|delay|col|row|order|self|place|object|aspect|` +
	`ring|fill|stroke|sr-only|truncate|underline|uppercase|lowercase|capitalize|container|` +
	`group|peer|divide|outline|backdrop|blur|transform|scale|rotate|translate|origin|list|` +
	`whitespace|break|align|float|clear|pointer-events|select|resize|appearance|content|` +
	`line-clamp|grow|shrink|basis|from|via|to|brightness|contrast|grayscale|animate|` +
	`visible|invisible|static|isolate|flow-root|table|contents|antialiased|italic|` +
	`no-underline|decoration|underline-offset|indent|columns|snap|touch|will-change|accent|caret|` +
	`scroll|mix-blend|bg-blend|sr|not-sr-only)(?:-|$)`)

var (
	wsRE      = regexp.MustCompile(`\s+`)
	wasteRE   = regexp.MustCompile(`[ \t]*\n[ \t]*|[ \t]{2,}`)
	dataURIRE = regexp.MustCompile(`data:[a-z]+/[a-z0-9.+-]+;base64,[A-Za-z0-9+/=]+`)
)

// ---------------------------------------------------------------- DOM tree

type Attr struct {
	Key    string
	Val    string
	HasVal bool
}

type Node struct {
	Tag       string
	Attrs     []Attr
	Start     int // offset of '<' of the start tag
	BodyStart int // just after the start tag
	BodyEnd   int // start of the end tag (or implied end)
	End       int // just after the end tag
	Parent    *Node
	Children  []*Node
	Depth     int
	Count     int // elements in this subtree, including itself
	MaxD      int // deepest descendant depth
	Skel      uint64
	Exact     [16]byte
	HasExact  bool
	Dup       bool
}

func (n *Node) Size() int      { return n.End - n.Start }
func (n *Node) OwnMarkup() int { return (n.BodyStart - n.Start) + (n.End - n.BodyEnd) }

func (n *Node) Attr(name string) (string, bool) {
	for _, a := range n.Attrs {
		if a.Key == name {
			return a.Val, true
		}
	}
	return "", false
}

func (n *Node) AttrOr(name string) string {
	v, _ := n.Attr(name)
	return v
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }
func isAlpha(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

func lowerASCII(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			c += 32
		}
		out[i] = c
	}
	return out
}

// parseStartTag parses a start tag beginning at raw[i] == '<'.
func parseStartTag(raw []byte, i int) (tag string, attrs []Attr, end int, selfClose bool) {
	n := len(raw)
	j := i + 1
	for j < n && !isSpace(raw[j]) && raw[j] != '>' && raw[j] != '/' {
		j++
	}
	tag = string(lowerASCII(raw[i+1 : j]))
	for j < n {
		for j < n && isSpace(raw[j]) {
			j++
		}
		if j >= n {
			break
		}
		if raw[j] == '>' {
			return tag, attrs, j + 1, false
		}
		if raw[j] == '/' {
			if j+1 < n && raw[j+1] == '>' {
				return tag, attrs, j + 2, true
			}
			j++
			continue
		}
		ks := j
		for j < n && !isSpace(raw[j]) && raw[j] != '=' && raw[j] != '>' &&
			!(raw[j] == '/' && j+1 < n && raw[j+1] == '>') {
			j++
		}
		key := string(lowerASCII(raw[ks:j]))
		k := j
		for k < n && isSpace(raw[k]) {
			k++
		}
		if k < n && raw[k] == '=' {
			k++
			for k < n && isSpace(raw[k]) {
				k++
			}
			var val []byte
			if k < n && (raw[k] == '"' || raw[k] == '\'') {
				q := raw[k]
				vs := k + 1
				ve := bytes.IndexByte(raw[vs:], q)
				if ve < 0 {
					ve = n - vs
					val = raw[vs : vs+ve]
					j = n
				} else {
					val = raw[vs : vs+ve]
					j = vs + ve + 1
				}
			} else {
				vs := k
				for k < n && !isSpace(raw[k]) && raw[k] != '>' {
					k++
				}
				val = raw[vs:k]
				j = k
			}
			attrs = append(attrs, Attr{key, string(val), true})
		} else {
			attrs = append(attrs, Attr{Key: key})
		}
	}
	return tag, attrs, n, false
}

// parseHTML builds a lenient element tree with exact byte offsets.
func parseHTML(raw []byte) (nodes []*Node, commentBytes int) {
	n := len(raw)
	lowered := lowerASCII(raw)
	root := &Node{Tag: "#root", Depth: -1}
	stack := []*Node{root}
	i := 0
	for i < n {
		if raw[i] != '<' {
			next := bytes.IndexByte(raw[i:], '<')
			if next < 0 {
				break
			}
			i += next
			continue
		}
		// comment
		if bytes.HasPrefix(raw[i:], []byte("<!--")) {
			e := bytes.Index(raw[i+4:], []byte("-->"))
			if e < 0 {
				commentBytes += n - i
				i = n
			} else {
				commentBytes += e + 7
				i = i + 4 + e + 3
			}
			continue
		}
		// doctype, CDATA, processing instruction
		if i+1 < n && (raw[i+1] == '!' || raw[i+1] == '?') {
			gt := bytes.IndexByte(raw[i:], '>')
			if gt < 0 {
				i = n
			} else {
				i += gt + 1
			}
			continue
		}
		// end tag
		if i+2 < n && raw[i+1] == '/' && isAlpha(raw[i+2]) {
			j := i + 2
			for j < n && !isSpace(raw[j]) && raw[j] != '>' && raw[j] != '/' {
				j++
			}
			tag := string(lowerASCII(raw[i+2 : j]))
			end := n
			if gt := bytes.IndexByte(raw[i:], '>'); gt >= 0 {
				end = i + gt + 1
			}
			idx := -1
			for s := len(stack) - 1; s > 0; s-- {
				if stack[s].Tag == tag {
					idx = s
					break
				}
			}
			if idx >= 0 {
				for len(stack) > idx+1 { // implied closes
					top := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					top.BodyEnd, top.End = i, i
				}
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				top.BodyEnd, top.End = i, end
			}
			i = end
			continue
		}
		// start tag
		if i+1 < n && isAlpha(raw[i+1]) {
			tag, attrs, end, selfClose := parseStartTag(raw, i)
			parent := stack[len(stack)-1]
			nd := &Node{Tag: tag, Attrs: attrs, Start: i, Parent: parent, Depth: parent.Depth + 1}
			nd.BodyStart = end
			parent.Children = append(parent.Children, nd)
			nodes = append(nodes, nd)
			i = end
			if selfClose || voidTags[tag] {
				nd.BodyEnd, nd.End = end, end
				continue
			}
			stack = append(stack, nd)
			if rawTextTags[tag] {
				close := bytes.Index(lowered[end:], []byte("</"+tag))
				if close < 0 {
					i = n
				} else {
					i = end + close
				}
			}
			continue
		}
		i++ // a lone '<' in text
	}
	for len(stack) > 1 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		top.BodyEnd, top.End = n, n
	}
	return nodes, commentBytes
}

// ---------------------------------------------------------------- helpers

func comma(n int) string {
	s := strconv.Itoa(n)
	neg := false
	if n < 0 {
		neg = true
		s = s[1:]
	}
	var out []byte
	for i := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

func kb(b float64) string {
	if b >= 1024 {
		return fmt.Sprintf("%.1f KB", b/1024)
	}
	return fmt.Sprintf("%d B", int(b))
}
func kbi(b int) string { return kb(float64(b)) }

func pct(part, whole float64) string {
	if whole == 0 {
		return "0.0%"
	}
	return fmt.Sprintf("%.1f%%", 100*part/whole)
}
func pcti(part, whole int) string { return pct(float64(part), float64(whole)) }

func esc(s string, limit int) string {
	s = strings.TrimSpace(wsRE.ReplaceAllString(s, " "))
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	s = strings.ToValidUTF8(s, "")
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.ReplaceAll(s, "`", "'")
}

func row(cells ...any) []string {
	out := make([]string, len(cells))
	for i, c := range cells {
		out[i] = fmt.Sprint(c)
	}
	return out
}

func mdTable(headers []string, rows [][]string) string {
	var sb strings.Builder
	sb.WriteString("| " + strings.Join(headers, " | ") + " |\n")
	sb.WriteString("|" + strings.Repeat("---|", len(headers)))
	for _, r := range rows {
		sb.WriteString("\n| " + strings.Join(r, " | ") + " |")
	}
	return sb.String()
}

func gzSize(b []byte) int {
	var buf bytes.Buffer
	w, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	w.Write(b)
	w.Close()
	return buf.Len()
}

func label(n *Node) string {
	s := n.Tag
	if id := n.AttrOr("id"); id != "" {
		if len(id) > 30 {
			id = id[:30]
		}
		s += "#" + id
	}
	if f := strings.Fields(n.AttrOr("class")); len(f) > 0 {
		c := f[0]
		if len(c) > 30 {
			c = c[:30]
		}
		s += "." + c
	}
	return s
}

// nth returns "[3]" when n is the 3rd of several same-tag siblings.
func nth(n *Node) string {
	if n.Parent == nil {
		return ""
	}
	count, pos := 0, 0
	for _, c := range n.Parent.Children {
		if c.Tag == n.Tag {
			count++
			if c == n {
				pos = count
			}
		}
	}
	if count > 1 {
		return fmt.Sprintf("[%d]", pos)
	}
	return ""
}

func pathOf(n *Node, levels int) string {
	var parts []string
	for cur := n; cur != nil && cur.Tag != "#root" && len(parts) < levels; cur = cur.Parent {
		p := label(cur)
		if len(parts) == 0 {
			p += nth(cur)
		}
		parts = append(parts, p)
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, " > ")
}

func hasAncestor(n *Node, pred func(*Node) bool) bool {
	for cur := n.Parent; cur != nil; cur = cur.Parent {
		if pred(cur) {
			return true
		}
	}
	return false
}

func outermost(nodes []*Node, tag string) []*Node {
	var out []*Node
	for _, n := range nodes {
		if n.Tag == tag && !hasAncestor(n, func(a *Node) bool { return a.Tag == tag }) {
			out = append(out, n)
		}
	}
	return out
}

func sumSize(ns []*Node) int {
	t := 0
	for _, n := range ns {
		t += n.Size()
	}
	return t
}

func slugOf(target string) string {
	var base string
	if u, err := url.Parse(target); err == nil && u.Host != "" {
		base = u.Host + u.Path
	} else {
		base = strings.TrimSuffix(filepath.Base(target), filepath.Ext(target))
	}
	s := strings.Trim(regexp.MustCompile(`[^A-Za-z0-9]+`).ReplaceAllString(base, "-"), "-")
	if s == "" {
		return "page"
	}
	return strings.ToLower(s)
}

func fetch(target, ua string) (data []byte, wire int, final, enc string, err error) {
	if regexp.MustCompile(`(?i)^https?://`).MatchString(target) {
		req, e := http.NewRequest("GET", target, nil)
		if e != nil {
			return nil, 0, "", "", e
		}
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8")
		// Setting this ourselves stops Go decompressing, so we can see the wire size.
		req.Header.Set("Accept-Encoding", "gzip")
		client := &http.Client{Timeout: 30 * time.Second}
		resp, e := client.Do(req)
		if e != nil {
			return nil, 0, "", "", e
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return nil, 0, "", "", fmt.Errorf("HTTP %s", resp.Status)
		}
		body, e := io.ReadAll(io.LimitReader(resp.Body, 200<<20))
		if e != nil {
			return nil, 0, "", "", e
		}
		wire = len(body)
		enc = strings.ToLower(resp.Header.Get("Content-Encoding"))
		switch {
		case strings.Contains(enc, "gzip"):
			zr, e := gzip.NewReader(bytes.NewReader(body))
			if e != nil {
				return nil, 0, "", "", e
			}
			if body, e = io.ReadAll(zr); e != nil {
				return nil, 0, "", "", e
			}
		case strings.Contains(enc, "deflate"):
			zr, e := zlib.NewReader(bytes.NewReader(body))
			if e != nil {
				return nil, 0, "", "", e
			}
			if body, e = io.ReadAll(zr); e != nil {
				return nil, 0, "", "", e
			}
		}
		if enc == "" {
			enc = "none"
		}
		return body, wire, resp.Request.URL.String(), enc, nil
	}
	data, err = os.ReadFile(target)
	return data, -1, target, "n/a (local file)", err
}

// ---------------------------------------------------------------- analysis

type options struct {
	budgetKB       float64
	top            int
	minRepeatBytes int
}

type kv struct {
	k string
	v int
}

func sortedKV(m map[string]int) []kv {
	out := make([]kv, 0, len(m))
	for k, v := range m {
		out = append(out, kv{k, v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].v != out[j].v {
			return out[i].v > out[j].v
		}
		return out[i].k < out[j].k
	})
	return out
}

func analyse(raw []byte, wire int, finalURL, enc string, o options) string {
	total := len(raw)
	nodes, commentBytes := parseHTML(raw)
	var md []string
	add := func(s string) { md = append(md, s) }

	// bottom-up pass: counts, max depth, structure hashes, exact-content hashes
	for _, n := range nodes {
		n.Count = 1
		n.MaxD = n.Depth
	}
	for i := len(nodes) - 1; i >= 0; i-- {
		n := nodes[i]
		h := fnv.New64a()
		h.Write([]byte(n.Tag))
		h.Write([]byte{0})
		h.Write([]byte(strings.Join(strings.Fields(n.AttrOr("class")), " ")))
		h.Write([]byte{0})
		var buf [8]byte
		for _, c := range n.Children {
			n.Count += c.Count
			if c.MaxD > n.MaxD {
				n.MaxD = c.MaxD
			}
			binary.LittleEndian.PutUint64(buf[:], c.Skel)
			h.Write(buf[:])
		}
		n.Skel = h.Sum64()
		if n.Size() >= o.minRepeatBytes {
			n.Exact = md5.Sum(raw[n.Start:n.End])
			n.HasExact = true
		}
	}

	nEl := len(nodes)
	tagMarkup := map[string]int{}
	tagCount := map[string]int{}
	markupTotal, scriptStyleInner := 0, 0
	var deepest *Node
	depthSum := 0
	for _, n := range nodes {
		tagMarkup[n.Tag] += n.OwnMarkup()
		tagCount[n.Tag]++
		markupTotal += n.OwnMarkup()
		depthSum += n.Depth
		if n.Tag == "script" || n.Tag == "style" {
			scriptStyleInner += n.BodyEnd - n.BodyStart
		}
		if deepest == nil || n.Depth > deepest.Depth {
			deepest = n
		}
	}
	textBytes := total - markupTotal - scriptStyleInner - commentBytes
	if textBytes < 0 {
		textBytes = 0
	}
	ws := 0
	for _, m := range wasteRE.FindAll(raw, -1) {
		ws += len(m) - 1
	}
	avgDepth := 0.0
	if nEl > 0 {
		avgDepth = float64(depthSum) / float64(nEl)
	}
	maxDepth := 0
	if deepest != nil {
		maxDepth = deepest.Depth
	}

	// ------------------------------------------------------------ summary
	add("# HTML bloat report\n")
	add("- **Source:** " + finalURL)
	add("- **Parsed:** HTML as delivered by the server (not post-JavaScript DOM)\n")
	add("## 1. Summary\n")
	rows := [][]string{
		row("HTML size (decoded)", kbi(total)),
		row("HTML size (gzip -9, estimated)", kbi(gzSize(raw))),
	}
	if wire >= 0 {
		rows = append(rows, row(fmt.Sprintf("Transferred (Content-Encoding: %s)", enc), kbi(wire)))
	}
	rows = append(rows,
		row("Elements", comma(nEl)),
		row("Max / average DOM depth", fmt.Sprintf("%d / %.1f", maxDepth, avgDepth)),
		row("Tag markup (start/end tags incl. attributes)", fmt.Sprintf("%s (%s)", kbi(markupTotal), pcti(markupTotal, total))),
		row("Visible-ish text content", fmt.Sprintf("%s (%s)", kbi(textBytes), pcti(textBytes, total))),
		row("Inline script + style contents", fmt.Sprintf("%s (%s)", kbi(scriptStyleInner), pcti(scriptStyleInner, total))),
		row("Comments", fmt.Sprintf("%s (%s)", kbi(commentBytes), pcti(commentBytes, total))),
		row("Whitespace removable by minifying (approx.)", fmt.Sprintf("%s (%s)", kbi(ws), pcti(ws, total))),
	)
	if o.budgetKB > 0 {
		over := float64(total)/1024 - o.budgetKB
		status := fmt.Sprintf("under by %.1f KB", -over)
		if over > 0 {
			status = fmt.Sprintf("**OVER by %.1f KB**", over)
		}
		rows = append(rows, row(fmt.Sprintf("Budget (%.1f KB decoded)", o.budgetKB), status))
	}
	add(mdTable([]string{"Metric", "Value"}, rows))
	if deepest != nil {
		add(fmt.Sprintf("\nDeepest element: `%s`", esc(pathOf(deepest, 8), 200)))
	}

	// ------------------------------------------------------------ regions
	add("\n## 2. Where the bytes live (page regions)\n")
	add("Outermost instances of each region type. Gzip column shows what each region " +
		"costs on the wire when compressed on its own (repeated markup compresses well, " +
		"so a big raw region can be cheap to transfer but still expensive to parse).\n")
	type regionRow struct {
		size  int
		cells []string
	}
	var regionRows []regionRow
	for _, tag := range []string{"header", "nav", "main", "footer", "aside", "form", "svg", "script", "style"} {
		grp := outermost(nodes, tag)
		if len(grp) == 0 {
			continue
		}
		size, els, gzs := 0, 0, 0
		for i, n := range grp {
			size += n.Size()
			els += n.Count
			if i < 50 {
				gzs += gzSize(raw[n.Start:n.End])
			}
		}
		regionRows = append(regionRows, regionRow{size, row("`<"+tag+">`", len(grp), comma(els), kbi(size),
			pcti(size, total), pcti(els, nEl), kbi(gzs))})
	}
	sort.SliceStable(regionRows, func(i, j int) bool { return regionRows[i].size > regionRows[j].size })
	var cells [][]string
	for _, r := range regionRows {
		cells = append(cells, r.cells)
	}
	add(mdTable([]string{"Region", "Count", "Elements", "Bytes", "% of HTML", "% of elements", "Gzip"}, cells))

	add("\n### Largest subtrees\n")
	var cands []*Node
	for _, n := range nodes {
		if n.Tag == "html" || n.Tag == "body" || n.Tag == "head" {
			continue
		}
		if p := n.Parent; p != nil && p.Tag != "body" && p.Tag != "html" && float64(n.Size()) >= 0.9*float64(p.Size()) {
			continue // near-identical wrapper; the parent already shows it
		}
		cands = append(cands, n)
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].Size() > cands[j].Size() })
	rows = nil
	for i, n := range cands {
		if i >= o.top {
			break
		}
		rows = append(rows, row("`"+esc(pathOf(n, 4), 90)+"`", comma(n.Count), kbi(n.Size()), pcti(n.Size(), total)))
	}
	add(mdTable([]string{"Path", "Elements", "Bytes", "% of HTML"}, rows))

	// ------------------------------------------------------------ tags
	add("\n## 3. Tag breakdown\n")
	add("Own markup = the start and end tags themselves, excluding children and text. " +
		"This is the pure structural overhead each tag type adds.\n")
	rows = nil
	for i, e := range sortedKV(tagMarkup) {
		if i >= o.top {
			break
		}
		rows = append(rows, row("`<"+e.k+">`", comma(tagCount[e.k]), kbi(e.v), pcti(e.v, total),
			fmt.Sprintf("%.0f B", float64(e.v)/float64(tagCount[e.k]))))
	}
	add(mdTable([]string{"Tag", "Count", "Markup bytes", "% of HTML", "Avg per element"}, rows))

	wrapCount, wrapBytes, bareCount, bareBytes := 0, 0, 0, 0
	for _, n := range nodes {
		if n.Tag != "div" && n.Tag != "span" {
			continue
		}
		if len(n.Children) == 1 && (n.BodyEnd-n.BodyStart)-n.Children[0].Size() <= 6 {
			wrapCount++
			wrapBytes += n.OwnMarkup()
		}
		if len(n.Attrs) == 0 {
			bareCount++
			bareBytes += n.OwnMarkup()
		}
	}
	elDen := nEl
	if elDen == 0 {
		elDen = 1
	}
	add(fmt.Sprintf("\n- **Single-child wrapper `div`/`span`s** (contain only one element, no text): "+
		"%s elements, %s of tag markup, %.1f%% of all elements. Often removable.",
		comma(wrapCount), kbi(wrapBytes), float64(wrapCount)/float64(elDen)*100))
	add(fmt.Sprintf("- **Attribute-less `div`/`span`s:** %s elements, %s.", comma(bareCount), kbi(bareBytes)))

	// ------------------------------------------------------------ attributes
	add("\n## 4. Attribute breakdown\n")
	attrBytes, attrCount := map[string]int{}, map[string]int{}
	for _, n := range nodes {
		for _, a := range n.Attrs {
			sz := len(a.Key) + 1
			if a.HasVal {
				sz += len(a.Val) + 3
			}
			key := a.Key
			if strings.HasPrefix(key, "data-") {
				key = "data-*"
			} else if strings.HasPrefix(key, "aria-") {
				key = "aria-*"
			}
			attrBytes[key] += sz
			attrCount[key]++
		}
	}
	rows = nil
	for i, e := range sortedKV(attrBytes) {
		if i >= o.top {
			break
		}
		rows = append(rows, row("`"+e.k+"`", comma(attrCount[e.k]), kbi(e.v), pcti(e.v, total)))
	}
	add(mdTable([]string{"Attribute", "Occurrences", "Bytes", "% of HTML"}, rows))

	// ------------------------------------------------------------ classes
	add("\n## 5. Classes / Tailwind\n")
	tokenCount, stringCount := map[string]int{}, map[string]int{}
	classAttrBytes, elsWithClass, tokenTotal := 0, 0, 0
	for _, n := range nodes {
		c, ok := n.Attr("class")
		if !ok {
			continue
		}
		toks := strings.Fields(c)
		if len(toks) == 0 {
			continue
		}
		elsWithClass++
		classAttrBytes += len(c) + 9
		tokenTotal += len(toks)
		stringCount[strings.Join(toks, " ")]++
		for _, t := range toks {
			tokenCount[t]++
		}
	}
	twBytes, twTokens, arbitrary, arbitraryBytes := 0, 0, 0, 0
	variants := map[string]int{}
	for t, c := range tokenCount {
		parts := strings.Split(t, ":")
		base := strings.TrimLeft(parts[len(parts)-1], "!")
		if twRE.MatchString(base) {
			twBytes += c * (len(t) + 1)
			twTokens += c
			for _, v := range parts[:len(parts)-1] {
				variants[v] += c * (len(v) + 1)
			}
		}
		if strings.Contains(t, "[") && strings.Contains(t, "]") {
			arbitrary += c
			arbitraryBytes += c * (len(t) + 1)
		}
	}
	avgTok := "0"
	if elsWithClass > 0 {
		avgTok = fmt.Sprintf("%.1f", float64(tokenTotal)/float64(elsWithClass))
	}
	add(mdTable([]string{"Metric", "Value"}, [][]string{
		row("`class` attributes total", fmt.Sprintf("%s (%s of HTML)", kbi(classAttrBytes), pcti(classAttrBytes, total))),
		row("Elements with a class", fmt.Sprintf("%s (%s of elements)", comma(elsWithClass), pcti(elsWithClass, nEl))),
		row("Class tokens (total / unique)", fmt.Sprintf("%s / %s", comma(tokenTotal), comma(len(tokenCount)))),
		row("Average tokens per classed element", avgTok),
		row("Tokens that look like Tailwind utilities (heuristic)",
			fmt.Sprintf("%s (%s), ~%s", comma(twTokens), pcti(twTokens, tokenTotal), kbi(twBytes))),
		row("Arbitrary-value classes (`w-[...]`)", fmt.Sprintf("%s, ~%s", comma(arbitrary), kbi(arbitraryBytes))),
	}))

	add("\n### Most expensive class tokens (count x length)\n")
	tokCost := map[string]int{}
	for t, c := range tokenCount {
		tokCost[t] = c * (len(t) + 1)
	}
	rows = nil
	for i, e := range sortedKV(tokCost) {
		if i >= o.top {
			break
		}
		rows = append(rows, row("`"+esc(e.k, 60)+"`", comma(tokenCount[e.k]), kbi(e.v)))
	}
	add(mdTable([]string{"Token", "Uses", "Bytes"}, rows))

	add("\n### Repeated full class strings\n")
	add("If the same combination appears many times, extracting it to one named class " +
		"(`@apply`, a component, or a semantic class) saves roughly " +
		"`uses x (length - ~8 chars)`.\n")
	saving := map[string]int{}
	for s, c := range stringCount {
		if c >= 2 && len(s) > 8 {
			saving[s] = c * (len(s) - 8)
		}
	}
	rows = nil
	for i, e := range sortedKV(saving) {
		if i >= o.top {
			break
		}
		rows = append(rows, row("`"+esc(e.k, 90)+"`", comma(stringCount[e.k]), len(e.k), kbi(e.v)))
	}
	if len(rows) > 0 {
		add(mdTable([]string{"Class string", "Uses", "Length", "Approx. saving"}, rows))
	} else {
		add("_No class string is repeated._")
	}

	if len(variants) > 0 {
		add("\n### Variant prefixes (`md:`, `hover:`, `dark:` ...)\n")
		rows = nil
		for i, e := range sortedKV(variants) {
			if i >= 12 {
				break
			}
			rows = append(rows, row("`"+e.k+":`", kbi(e.v)))
		}
		add(mdTable([]string{"Prefix", "Bytes spent on prefix alone"}, rows))
	}

	// ------------------------------------------------------------ svg
	add("\n## 6. Inline SVG\n")
	svgs := outermost(nodes, "svg")
	svgDupWaste := 0
	if len(svgs) == 0 {
		add("_No inline SVG found._")
	} else {
		svgTotal, svgEls := 0, 0
		for _, n := range svgs {
			svgTotal += n.Size()
			svgEls += n.Count
		}
		add(fmt.Sprintf("%s inline SVGs, **%s** (%s of HTML), %s elements.\n",
			comma(len(svgs)), kbi(svgTotal), pcti(svgTotal, total), comma(svgEls)))
		groups := map[[16]byte][]*Node{}
		for _, n := range svgs {
			norm := wsRE.ReplaceAll(raw[n.Start:n.End], []byte(" "))
			k := md5.Sum(norm)
			groups[k] = append(groups[k], n)
		}
		var dups [][]*Node
		for _, g := range groups {
			if len(g) > 1 {
				dups = append(dups, g)
			}
		}
		waste := func(g []*Node) int { return (len(g) - 1) * g[0].Size() }
		sort.Slice(dups, func(i, j int) bool {
			if waste(dups[i]) != waste(dups[j]) {
				return waste(dups[i]) > waste(dups[j])
			}
			return dups[i][0].Start < dups[j][0].Start
		})
		for _, g := range dups {
			svgDupWaste += waste(g)
		}
		if len(dups) > 0 {
			add(fmt.Sprintf("**Identical SVGs repeated:** %d distinct icon(s) duplicated, wasting "+
				"**%s**. Define each once as `<symbol>` and reference it with `<use href=\"#id\"/>`.\n",
				len(dups), kbi(svgDupWaste)))
			rows = nil
			for i, g := range dups {
				if i >= o.top {
					break
				}
				rows = append(rows, row("`"+esc(pathOf(g[0], 3), 70)+"`", len(g), kbi(g[0].Size()), kbi(waste(g))))
			}
			add(mdTable([]string{"First occurrence", "Copies", "Size each", "Recoverable"}, rows))
		}
		add("\n### Largest SVGs\n")
		sorted := append([]*Node(nil), svgs...)
		sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Size() > sorted[j].Size() })
		rows = nil
		for i, n := range sorted {
			if i >= 10 {
				break
			}
			rows = append(rows, row("`"+esc(pathOf(n, 3), 70)+"`", comma(n.Count), kbi(n.Size())))
		}
		add(mdTable([]string{"Where", "Elements", "Size"}, rows))
	}

	// ------------------------------------------------------------ repeats
	add("\n## 7. Repeated markup\n")
	add("### Exact duplicate subtrees\n")
	add("Byte-for-byte identical blocks. Everything beyond the first copy is pure repetition " +
		"(typical for the same menu or card rendered twice, e.g. desktop + mobile nav).\n")
	exactGroups := map[[16]byte][]*Node{}
	for _, n := range nodes {
		if n.HasExact {
			exactGroups[n.Exact] = append(exactGroups[n.Exact], n)
		}
	}
	var eg [][]*Node
	for _, g := range exactGroups {
		if len(g) > 1 {
			eg = append(eg, g)
		}
	}
	isDup := func(a *Node) bool { return a.Dup }
	// pickGroups keeps outer groups and drops groups already covered by a kept outer one.
	pickGroups := func(gs [][]*Node) [][]*Node {
		sort.Slice(gs, func(i, j int) bool {
			if gs[i][0].Size() != gs[j][0].Size() {
				return gs[i][0].Size() > gs[j][0].Size()
			}
			return gs[i][0].Start < gs[j][0].Start
		})
		var kept [][]*Node
		for _, g := range gs {
			covered := true
			for _, m := range g {
				if !hasAncestor(m, isDup) {
					covered = false
					break
				}
			}
			if covered {
				continue
			}
			for _, m := range g {
				m.Dup = true
			}
			kept = append(kept, g)
		}
		return kept
	}
	accepted := pickGroups(eg)
	exactWaste := func(g []*Node) int { return (len(g) - 1) * g[0].Size() }
	sort.SliceStable(accepted, func(i, j int) bool { return exactWaste(accepted[i]) > exactWaste(accepted[j]) })
	exactWasteTotal := 0
	for _, g := range accepted {
		exactWasteTotal += exactWaste(g)
	}
	if len(accepted) > 0 {
		rows = nil
		for i, g := range accepted {
			if i >= o.top {
				break
			}
			rows = append(rows, row("`"+esc(string(raw[g[0].Start:g[0].End]), 80)+"`", len(g), kbi(g[0].Size()), kbi(exactWaste(g))))
		}
		add(mdTable([]string{"Snippet", "Copies", "Size each", "Redundant bytes"}, rows))
	} else {
		add("_None found above the size threshold._")
	}

	add("\n### Repeated templates (same structure and classes, different text/links)\n")
	add("This is where list-heavy markup like mega menus and card grids shows up: the same " +
		"tag/class skeleton repeated hundreds of times. Total bytes is the cost of the whole group; " +
		"most of it is structure and classes that could be generated client-side or lazy loaded.\n")
	for _, n := range nodes {
		n.Dup = false
	}
	skelMap := map[uint64][]*Node{}
	for _, n := range nodes {
		if n.Size() >= o.minRepeatBytes && n.Tag != "html" && n.Tag != "body" {
			skelMap[n.Skel] = append(skelMap[n.Skel], n)
		}
	}
	var sg [][]*Node
	for _, g := range skelMap {
		if len(g) >= 3 {
			sg = append(sg, g)
		}
	}
	// inner-level view first (needs untouched groups), ranked by instance count
	inner := append([][]*Node(nil), sg...)
	sort.Slice(inner, func(i, j int) bool {
		if len(inner[i]) != len(inner[j]) {
			return len(inner[i]) > len(inner[j])
		}
		if inner[i][0].Size() != inner[j][0].Size() {
			return inner[i][0].Size() > inner[j][0].Size()
		}
		return inner[i][0].Start < inner[j][0].Start
	})
	acc := pickGroups(sg)
	sort.SliceStable(acc, func(i, j int) bool { return sumSize(acc[i]) > sumSize(acc[j]) })
	tplRow := func(g []*Node) []string {
		tot := sumSize(g)
		return row("`"+esc(pathOf(g[0], 3), 60)+"`", comma(len(g)), g[0].Count,
			kb(float64(tot)/float64(len(g))), kbi(tot), pcti(tot, total))
	}
	tplHead := []string{"Template (first instance)", "Instances", "Elements each", "Avg size", "Group total", "% of HTML"}
	if len(acc) > 0 {
		rows = nil
		for i, g := range acc {
			if i >= o.top {
				break
			}
			rows = append(rows, tplRow(g))
		}
		add(mdTable(tplHead, rows))
	} else {
		add("_No repeated templates above the threshold._")
	}
	if len(inner) > 0 {
		add("\n### Most-repeated templates (inner level)\n")
		add("Ranked by instance count. Totals overlap with the table above (an inner item is " +
			"also part of its outer group), so don't add them together. Per-item size is what " +
			"to shrink here: it is multiplied by the instance count.\n")
		rows = nil
		for i, g := range inner {
			if i >= o.top {
				break
			}
			rows = append(rows, tplRow(g))
		}
		add(mdTable(tplHead, rows))
	}

	// ------------------------------------------------------------ navs
	add("\n## 8. Navigation and links\n")
	navs := outermost(nodes, "nav")
	sort.SliceStable(navs, func(i, j int) bool { return navs[i].Size() > navs[j].Size() })
	if len(navs) > 0 {
		rows = nil
		for i, n := range navs {
			if i >= 8 {
				break
			}
			links, lis, uls := 0, 0, 0
			stack := []*Node{n}
			for len(stack) > 0 {
				x := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				switch x.Tag {
				case "a":
					links++
				case "li":
					lis++
				case "ul", "ol":
					uls++
				}
				stack = append(stack, x.Children...)
			}
			ident := n.AttrOr("aria-label")
			if ident == "" {
				ident = n.AttrOr("id")
			}
			if ident == "" {
				ident = n.AttrOr("class")
				if len(ident) > 30 {
					ident = ident[:30]
				}
			}
			if ident == "" {
				ident = "-"
			}
			rows = append(rows, row("`"+esc(ident, 40)+"`", comma(n.Count), comma(links), comma(lis), comma(uls),
				n.MaxD-n.Depth, kbi(n.Size()), pcti(n.Size(), total), kbi(gzSize(raw[n.Start:n.End]))))
		}
		add(mdTable([]string{"`<nav>`", "Elements", "Links", "`li`", "`ul`", "Nesting", "Bytes", "% of HTML", "Gzip"}, rows))
	} else {
		add("_No `<nav>` elements. Menus using plain `div`/`ul` will show up under " +
			"'Largest subtrees' and 'Repeated templates'._")
	}

	var anchors []*Node
	var hrefs []string
	uniq := map[string]bool{}
	hrefBytes := 0
	for _, n := range nodes {
		if h, ok := n.Attr("href"); n.Tag == "a" && ok {
			anchors = append(anchors, n)
			hrefs = append(hrefs, h)
			uniq[h] = true
			hrefBytes += len(h)
		}
	}
	origin := ""
	if u, err := url.Parse(finalURL); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		origin = u.Scheme + "://" + u.Host
	}
	absSame := 0
	if origin != "" {
		for _, h := range hrefs {
			if strings.HasPrefix(h, origin) {
				absSame++
			}
		}
	}
	add(fmt.Sprintf("\n- **Links:** %s `<a href>` (%s unique), `href` values total %s.",
		comma(len(anchors)), comma(len(uniq)), kbi(hrefBytes)))
	if origin != "" {
		add(fmt.Sprintf("- **Absolute same-origin hrefs:** %s, repeating `%s` costs %s. "+
			"Root-relative (`/path`) links avoid it.", comma(absSame), origin, kbi(absSame*len(origin))))
	}
	if len(anchors) > 0 {
		sum := 0
		for _, n := range anchors {
			sum += n.OwnMarkup()
		}
		add(fmt.Sprintf("- **Average `<a>` tag overhead** (tags + attributes, no text): %.0f B.", float64(sum)/float64(len(anchors))))
	}

	// ------------------------------------------------------------ inline
	add("\n## 9. Inline scripts, styles and data\n")
	var scripts, inlineScripts, styles []*Node
	styleAttr := 0
	for _, n := range nodes {
		switch n.Tag {
		case "script":
			scripts = append(scripts, n)
			if _, ok := n.Attr("src"); !ok {
				inlineScripts = append(inlineScripts, n)
			}
		case "style":
			styles = append(styles, n)
		}
		if s := n.AttrOr("style"); s != "" {
			styleAttr += len(s) + 9
		}
	}
	sort.SliceStable(inlineScripts, func(i, j int) bool {
		return inlineScripts[i].BodyEnd-inlineScripts[i].BodyStart > inlineScripts[j].BodyEnd-inlineScripts[j].BodyStart
	})
	rows = nil
	for i, n := range inlineScripts {
		if i >= 8 {
			break
		}
		kind := n.AttrOr("type")
		if kind == "" {
			kind = "text/javascript"
		}
		inn := n.BodyEnd - n.BodyStart
		rows = append(rows, row("`"+esc(kind, 30)+"`", "`"+esc(n.AttrOr("id"), 30)+"`", kbi(inn), pcti(inn, total)))
	}
	add(fmt.Sprintf("%s `<script>` tags (%s external, %s inline). Largest inline scripts:\n",
		comma(len(scripts)), comma(len(scripts)-len(inlineScripts)), comma(len(inlineScripts))))
	if len(rows) > 0 {
		add(mdTable([]string{"Type", "id", "Size", "% of HTML"}, rows))
	} else {
		add("_No inline scripts._")
	}
	styleBytes := 0
	for _, n := range styles {
		styleBytes += n.BodyEnd - n.BodyStart
	}
	uris := dataURIRE.FindAll(raw, -1)
	uriBytes := 0
	for _, u := range uris {
		uriBytes += len(u)
	}
	add(fmt.Sprintf("\n- `<style>` blocks: %d, %s", len(styles), kbi(styleBytes)))
	add(fmt.Sprintf("- Inline `style=\"\"` attributes: %s", kbi(styleAttr)))
	add(fmt.Sprintf("- Base64 data URIs: %d, %s", len(uris), kbi(uriBytes)))

	// ------------------------------------------------------------ recs
	add("\n## 10. Suggested next steps (auto-generated)\n")
	var recs []string
	navSize := sumSize(navs)
	if len(navs) > 0 && float64(navSize) > 0.10*float64(total) {
		recs = append(recs, fmt.Sprintf("`<nav>` is %s of the HTML. Keep top-level links in the initial HTML and "+
			"fetch deeper levels on interaction, or render only one level deep and rely on listing pages for discovery.",
			pcti(navSize, total)))
	}
	if len(acc) > 0 {
		g := acc[0]
		tot := sumSize(g)
		if float64(tot) > 0.05*float64(total) {
			recs = append(recs, fmt.Sprintf("The top repeated template (`%s`) appears %s times and totals %s (%s). "+
				"Slimming the per-item markup (fewer wrappers, shorter classes) multiplies out.",
				esc(pathOf(g[0], 3), 50), comma(len(g)), kbi(tot), pcti(tot, total)))
		}
	}
	if float64(classAttrBytes) > 0.10*float64(total) {
		recs = append(recs, fmt.Sprintf("`class` attributes are %s of the HTML. Extract the repeated class strings in section 5 into component classes.",
			pcti(classAttrBytes, total)))
	}
	if svgDupWaste > 2048 {
		recs = append(recs, fmt.Sprintf("Duplicate inline SVGs waste %s. Use `<symbol>` + `<use>`.", kbi(svgDupWaste)))
	}
	if exactWasteTotal > 2048 {
		recs = append(recs, fmt.Sprintf("Exact duplicate blocks waste %s (e.g. mobile + desktop copies of the same menu). "+
			"Render once and restyle with CSS.", kbi(exactWasteTotal)))
	}
	if float64(wrapCount) > 0.05*float64(nEl) {
		recs = append(recs, fmt.Sprintf("%s single-child wrapper elements (%s of all elements). Merge their classes onto the child or drop them.",
			comma(wrapCount), pcti(wrapCount, nEl)))
	}
	if origin != "" && absSame*len(origin) > 1024 {
		recs = append(recs, "Switch same-origin absolute links to root-relative URLs.")
	}
	if float64(ws) > 0.03*float64(total) {
		recs = append(recs, fmt.Sprintf("Minifying whitespace saves ~%s (gzip will recover some of this on the wire, but not DOM parse cost).", kbi(ws)))
	}
	if float64(scriptStyleInner) > 0.10*float64(total) {
		recs = append(recs, fmt.Sprintf("Inline script/style content is %s of the HTML. Check for large JSON state blobs (e.g. `__NEXT_DATA__`) in section 9.",
			pcti(scriptStyleInner, total)))
	}
	if commentBytes > 1024 {
		recs = append(recs, fmt.Sprintf("Comments cost %s. Strip them in production builds.", kbi(commentBytes)))
	}
	if len(recs) == 0 {
		recs = append(recs, "Nothing stands out above the built-in thresholds.")
	}
	for _, r := range recs {
		add("- " + r)
	}

	add("\n---\n_Generated by [html-bloat-audit](https://github.com/m87wheeler/html-bloat-audit). Class/Tailwind detection is heuristic. " +
		"Parsing uses a lenient built-in tokenizer; unclosed tags (e.g. `<li>`) are closed by their parent._")
	return strings.Join(md, "\n") + "\n"
}

func main() {
	fs := flag.NewFlagSet("html-bloat-audit", flag.ExitOnError)
	var out, ua string
	var budget float64
	var top, minRepeat int
	fs.StringVar(&out, "o", "", "output markdown path (default bloat-report-<slug>.md)")
	fs.StringVar(&out, "output", "", "same as -o")
	fs.Float64Var(&budget, "budget-kb", 0, "HTML size budget in KB (decoded) to flag against")
	fs.IntVar(&top, "top", 15, "rows per table")
	fs.IntVar(&minRepeat, "min-repeat-bytes", 120, "smallest subtree considered for repetition analysis")
	fs.StringVar(&ua, "user-agent", defaultUA, "User-Agent header")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: html-bloat-audit <url-or-file.html> [-o report.md] [-budget-kb N] [-top N] [-min-repeat-bytes N] [-user-agent UA]")
		fs.PrintDefaults()
	}

	// Allow flags before or after the target.
	var pos []string
	args := os.Args[1:]
	for len(args) > 0 {
		fs.Parse(args)
		rest := fs.Args()
		if len(rest) == 0 {
			break
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
	if len(pos) != 1 {
		fs.Usage()
		os.Exit(2)
	}
	target := pos[0]

	data, wire, final, enc, err := fetch(target, ua)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not fetch %s: %v\n", target, err)
		os.Exit(1)
	}
	report := analyse(data, wire, final, enc, options{budgetKB: budget, top: top, minRepeatBytes: minRepeat})
	if out == "" {
		out = "bloat-report-" + slugOf(target) + ".md"
	}
	if err := os.WriteFile(out, []byte(report), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "Could not write %s: %v\n", out, err)
		os.Exit(1)
	}
	fmt.Printf("Wrote %s  (%.1f KB HTML analysed)\n", out, float64(len(data))/1024)
}
