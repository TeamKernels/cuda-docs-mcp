// Package markdown converts cleaned HTML subtrees to compact, deterministic Markdown (spec §7.5).
//
// Internal links are emitted as [text](@page/path.html#anchor); the tools layer rewrites them to
// compact refs at read time (it needs the symbol table to do so).
package markdown

import (
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// RawLink is one outgoing link. Target is "page#anchor" for internal links (already base-relative) or an absolute URL.
type RawLink struct {
	Text, Target string
	Internal     bool
}

// Conv converts HTML. One Conv per node being rendered; it collects links and the deprecated flag.
type Conv struct {
	PagePath   string // base-relative path of the page (for resolving relative hrefs)
	Links      []RawLink
	Deprecated bool
}

var (
	wsRe       = regexp.MustCompile(`[ \t\r\n\f\x{a0}]+`)
	schemeRe   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
	officialRe = regexp.MustCompile(`^https?://docs\.nvidia\.com/cuda/(archive/\d+\.\d+(\.\d+)?/)?`)
	hlRe       = regexp.MustCompile(`highlight-([A-Za-z0-9+_-]+)`)
	blankRe    = regexp.MustCompile(`\n{3,}`)
	mergeRe    = regexp.MustCompile("`([^`\n]*)`([ ]?)`([^`\n]*)`")
)

var inlineTags = map[string]bool{"a": true, "span": true, "code": true, "tt": true, "em": true, "i": true, "strong": true, "b": true,
	"kbd": true, "samp": true, "sub": true, "sup": true, "br": true, "img": true, "abbr": true, "cite": true, "var": true, "small": true,
	"u": true, "q": true, "s": true, "mark": true, "label": true, "dfn": true, "font": true, "wbr": true, "nobr": true, "time": true, "bdi": true}

var skipTags = map[string]bool{"script": true, "style": true, "noscript": true, "nav": true, "header": true, "footer": true, "form": true,
	"button": true, "head": true, "template": true, "svg": true, "iframe": true, "input": true, "select": true, "textarea": true}

var admonitions = map[string]string{"note": "Note", "warning": "Warning", "attention": "Attention", "caution": "Caution", "danger": "Danger",
	"important": "Important", "tip": "Tip", "hint": "Hint", "seealso": "See also", "error": "Error", "admonition": "Note"}

func attr(n *html.Node, k string) string {
	for _, a := range n.Attr {
		if a.Key == k {
			return a.Val
		}
	}
	return ""
}

// HasClass reports whether n has class cls.
func HasClass(n *html.Node, cls string) bool {
	if n.Type != html.ElementNode {
		return false
	}
	for _, c := range strings.Fields(attr(n, "class")) {
		if c == cls {
			return true
		}
	}
	return false
}

func isHidden(n *html.Node) bool {
	st := strings.ReplaceAll(strings.ToLower(attr(n, "style")), " ", "")
	return strings.Contains(st, "display:none") || attr(n, "hidden") != ""
}

// Text returns whitespace-normalised text content.
func Text(n *html.Node) string {
	if n == nil {
		return ""
	}
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			sb.WriteString(n.Data)
		} else if n.Type == html.ElementNode && (skipTags[n.Data] || isHidden(n)) {
			return
		} else if n.Type == html.ElementNode && n.Data == "br" {
			sb.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.TrimSpace(wsRe.ReplaceAllString(sb.String(), " "))
}

// Blocks renders sibling nodes as Markdown blocks.
func (c *Conv) Blocks(nodes []*html.Node) string {
	s := strings.Join(c.blocks(nodes), "\n\n")
	return strings.TrimSpace(blankRe.ReplaceAllString(s, "\n\n"))
}

// Children renders all child nodes of n.
func (c *Conv) Children(n *html.Node) string { return c.Blocks(kids(n)) }

func kids(n *html.Node) []*html.Node {
	var out []*html.Node
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		out = append(out, ch)
	}
	return out
}

func (c *Conv) blocks(nodes []*html.Node) []string {
	var out []string
	var run []*html.Node
	flush := func() {
		if s := strings.TrimSpace(c.inlines(run, false)); s != "" {
			c.depMark(&s)
			out = append(out, s)
		}
		run = nil
	}
	for _, n := range nodes {
		switch {
		case n.Type == html.TextNode:
			run = append(run, n)
		case n.Type != html.ElementNode:
		case skipTags[n.Data] || isHidden(n):
		case inlineTags[n.Data] && !HasClass(n, "math") || n.Data == "span" && HasClass(n, "math") && !strings.HasPrefix(strings.TrimSpace(Text(n)), `\[`):
			run = append(run, n)
		default:
			flush()
			out = append(out, c.block(n)...)
		}
	}
	flush()
	return out
}

// depMark rewrites a paragraph that starts with "Deprecated" into a quote and flags the node.
func (c *Conv) depMark(s *string) {
	if strings.HasPrefix(*s, "Deprecated") && len(*s) < 800 && !strings.HasPrefix(*s, "> ") {
		c.Deprecated = true
		rest := strings.TrimLeft(strings.TrimPrefix(*s, "Deprecated"), ": ")
		*s = "> **Deprecated:** " + rest
	}
}

func (c *Conv) block(n *html.Node) []string {
	switch n.Data {
	case "pre":
		return []string{c.code(n)}
	case "ul", "ol":
		return []string{c.list(n)}
	case "dl":
		if HasClass(n, "deprecated") {
			c.Deprecated = true
			return quote("Deprecated", []string{c.deflist(n)})
		}
		return []string{c.deflist(n)}
	case "table":
		return []string{c.table(n)}
	case "h1", "h2", "h3", "h4", "h5", "h6":
		if t := c.inlines(kids(n), false); strings.TrimSpace(t) != "" {
			return []string{"**" + strings.TrimSpace(t) + "**"}
		}
		return nil
	case "hr":
		return []string{"---"}
	case "blockquote":
		return quote("", c.blocks(kids(n)))
	case "figure":
		cap := ""
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			if ch.Type == html.ElementNode && ch.Data == "figcaption" {
				cap = Text(ch)
			}
		}
		if cap == "" {
			cap = firstImgAlt(n)
		}
		return []string{"[figure: " + cap + "]"}
	case "figcaption":
		return nil
	case "img":
		return []string{c.inlines([]*html.Node{n}, false)}
	}
	if HasClass(n, "math") {
		t := strings.TrimSpace(Text(n))
		return []string{texWrap(t, true)}
	}
	if HasClass(n, "deprecated") {
		c.Deprecated = true
		return quote("Deprecated", c.blocks(kids(n)))
	}
	if label, ok := admonitionLabel(n); ok {
		return c.admonition(n, label)
	}
	return c.blocks(kids(n))
}

func firstImgAlt(n *html.Node) string {
	var res string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if res != "" {
			return
		}
		if n.Type == html.ElementNode && n.Data == "img" {
			res = imgLabel(n)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return res
}

func imgLabel(n *html.Node) string {
	if a := strings.TrimSpace(attr(n, "alt")); a != "" {
		return a
	}
	if t := strings.TrimSpace(attr(n, "title")); t != "" {
		return t
	}
	return path.Base(strings.SplitN(attr(n, "src"), "?", 2)[0])
}

func admonitionLabel(n *html.Node) (string, bool) {
	if n.Data != "div" && n.Data != "p" && n.Data != "aside" {
		return "", false
	}
	cls := strings.Fields(attr(n, "class"))
	label := ""
	for _, c := range cls {
		if l, ok := admonitions[c]; ok && (label == "" || label == "Note" && c != "admonition") {
			label = l
		}
	}
	if label == "" {
		return "", false
	}
	if n.Data == "p" && !HasClass(n, "note") && !HasClass(n, "warning") {
		return "", false
	}
	return label, true
}

func (c *Conv) admonition(n *html.Node, label string) []string {
	var body []*html.Node
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type == html.ElementNode {
			cl := attr(ch, "class")
			if strings.Contains(cl, "admonition-title") || strings.Contains(cl, "notetitle") || strings.Contains(cl, "note_title") {
				if t := Text(ch); t != "" && HasClass(n, "admonition") && len(strings.Fields(attr(n, "class"))) == 1 {
					label = t // plain .admonition with a custom title
				}
				continue
			}
		}
		body = append(body, ch)
	}
	var bl []string
	if n.Data == "p" {
		bl = []string{strings.TrimSpace(c.inlines(body, false))}
	} else {
		bl = c.blocks(body)
	}
	return quote(label, bl)
}

// quote renders blocks as a blockquote, with an optional bold label on the first block.
func quote(label string, blocks []string) []string {
	if len(blocks) == 0 && label == "" {
		return nil
	}
	if label != "" {
		if len(blocks) == 0 {
			blocks = []string{""}
		}
		if strings.HasPrefix(blocks[0], "- ") || strings.HasPrefix(blocks[0], "```") || strings.HasPrefix(blocks[0], "|") {
			blocks[0] = "**" + label + ":**\n" + blocks[0]
		} else {
			blocks[0] = "**" + label + ":** " + blocks[0]
		}
	}
	var sb strings.Builder
	for i, b := range blocks {
		if i > 0 {
			sb.WriteString("\n>\n")
		}
		sb.WriteString("> " + strings.ReplaceAll(b, "\n", "\n> "))
	}
	return []string{strings.TrimSpace(sb.String())}
}

func texWrap(t string, display bool) string {
	switch {
	case strings.HasPrefix(t, `\(`) && strings.HasSuffix(t, `\)`):
		return "$" + strings.TrimSpace(t[2:len(t)-2]) + "$"
	case strings.HasPrefix(t, `\[`) && strings.HasSuffix(t, `\]`):
		return "$$" + strings.TrimSpace(t[2:len(t)-2]) + "$$"
	}
	if display {
		return "$$" + t + "$$"
	}
	return "$" + t + "$"
}

// ---- code ----

func (c *Conv) code(pre *html.Node) string {
	lang := ""
	copyBtn := false
	for a := pre.Parent; a != nil; a = a.Parent {
		if a.Type != html.ElementNode {
			continue
		}
		if m := hlRe.FindStringSubmatch(attr(a, "class")); m != nil {
			lang = m[1]
			copyBtn = hasDesc(a.Parent, "copybtn") || hasDesc(a, "copybtn")
			break
		}
	}
	if lang == "" {
		if HasClass(pre, "screen") {
			lang = "text"
		}
		for _, cl := range strings.Fields(attr(pre, "class")) {
			if strings.HasPrefix(cl, "language-") {
				lang = strings.TrimPrefix(cl, "language-")
			}
		}
	}
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		switch {
		case n.Type == html.TextNode:
			sb.WriteString(n.Data)
			return
		case n.Type != html.ElementNode:
			return
		case n.Data == "br":
			sb.WriteByte('\n')
			return
		case n.Data == "button" || HasClass(n, "copybtn") || HasClass(n, "linenos") || HasClass(n, "headerlink") || isHidden(n):
			return
		case copyBtn && HasClass(n, "gp"):
			return
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(pre)
	body := strings.TrimRight(strings.ReplaceAll(sb.String(), "\r\n", "\n"), "\n")
	body = strings.TrimLeft(body, "\n")
	fence := "```"
	for strings.Contains(body, fence) {
		fence += "`"
	}
	return fence + lang + "\n" + body + "\n" + fence
}

func hasDesc(n *html.Node, cls string) bool {
	if n == nil {
		return false
	}
	if HasClass(n, cls) {
		return true
	}
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if hasDesc(ch, cls) {
			return true
		}
	}
	return false
}

// ---- lists ----

func (c *Conv) list(n *html.Node) string {
	var items []string
	i := 0
	for li := n.FirstChild; li != nil; li = li.NextSibling {
		if li.Type != html.ElementNode || li.Data != "li" {
			continue
		}
		i++
		marker := "- "
		if n.Data == "ol" {
			marker = itoa(i) + ". "
		}
		bl := c.blocks(kids(li))
		if len(bl) == 0 {
			continue
		}
		body := strings.Join(bl, "\n")
		for _, b := range bl { // loose list when an item holds several non-list blocks
			if strings.Contains(b, "```") {
				body = strings.Join(bl, "\n\n")
				break
			}
		}
		items = append(items, marker+indent(body, strings.Repeat(" ", len(marker))))
	}
	return strings.Join(items, "\n")
}

func itoa(i int) string { return strconv.Itoa(i) }

func (c *Conv) deflist(n *html.Node) string {
	var out []string
	var terms []string
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type != html.ElementNode {
			continue
		}
		switch ch.Data {
		case "dt":
			if t := strings.TrimSpace(c.inlines(kids(ch), false)); t != "" {
				terms = append(terms, t)
			}
		case "dd":
			bl := c.blocks(kids(ch))
			term := strings.Join(terms, ", ")
			terms = nil
			if term == "" && len(bl) == 0 {
				continue
			}
			line := "- " + boldTerm(term)
			if len(bl) > 0 {
				if len(bl[0]) > 2 && strings.HasPrefix(bl[0], "- ") && !strings.Contains(bl[0], "\n") { // legacy "- description"
					bl[0] = bl[0][2:]
				}
				line += ": " + indent(strings.Join(bl, "\n\n"), "  ")
			}
			if term == "" {
				line = "- " + indent(strings.Join(bl, "\n\n"), "  ")
			}
			out = append(out, line)
		}
	}
	for _, t := range terms {
		out = append(out, "- "+boldTerm(t))
	}
	return strings.Join(out, "\n")
}

// ---- tables ----

type cell struct {
	text string
	hdr  bool
}

func (c *Conv) table(t *html.Node) string {
	var rows []*html.Node
	var headRows int
	caption := ""
	nested := false
	var collect func(*html.Node, bool)
	collect = func(n *html.Node, inHead bool) {
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			if ch.Type != html.ElementNode {
				continue
			}
			switch ch.Data {
			case "caption":
				caption = Text(ch)
			case "thead":
				collect(ch, true)
			case "tbody", "tfoot":
				collect(ch, false)
			case "tr":
				rows = append(rows, ch)
				if inHead {
					headRows++
				}
			}
		}
	}
	collect(t, false)
	grid := [][]cell{}
	for r, tr := range rows {
		for len(grid) <= r {
			grid = append(grid, nil)
		}
		col := 0
		for td := tr.FirstChild; td != nil; td = td.NextSibling {
			if td.Type != html.ElementNode || (td.Data != "td" && td.Data != "th") {
				continue
			}
			if findTag(td, "table") {
				nested = true
			}
			text := c.cellText(td)
			rs, cs := span(td, "rowspan"), span(td, "colspan")
			for len(grid[r]) > col && grid[r][col].text != "\x00" { // skip cells occupied by a rowspan above
				col++
			}
			for dr := 0; dr < rs && r+dr < len(rows); dr++ {
				for len(grid) <= r+dr {
					grid = append(grid, nil)
				}
				for dc := 0; dc < cs; dc++ {
					for len(grid[r+dr]) <= col+dc {
						grid[r+dr] = append(grid[r+dr], cell{text: "\x00"})
					}
					grid[r+dr][col+dc] = cell{text: text, hdr: td.Data == "th"}
				}
			}
			col += cs
		}
	}
	width := 0
	for _, r := range grid {
		width = max(width, len(r))
	}
	if width == 0 {
		return ""
	}
	for i := range grid {
		for len(grid[i]) < width {
			grid[i] = append(grid[i], cell{})
		}
		for j := range grid[i] {
			if grid[i][j].text == "\x00" {
				grid[i][j].text = ""
			}
		}
	}
	var sb strings.Builder
	if caption != "" {
		sb.WriteString("**" + caption + "**\n\n")
	}
	if nested {
		for _, r := range grid {
			parts := make([]string, len(r))
			for j, cl := range r {
				parts[j] = strings.ReplaceAll(cl.text, "<br>", " ")
			}
			sb.WriteString("    " + strings.Join(parts, " | ") + "\n")
		}
		return strings.TrimRight(sb.String(), "\n")
	}
	line := func(r []cell) {
		sb.WriteString("|")
		for _, cl := range r {
			sb.WriteString(" " + cl.text + " |")
		}
		sb.WriteString("\n")
	}
	line(grid[0])
	sb.WriteString("|" + strings.Repeat(" --- |", width) + "\n")
	for _, r := range grid[1:] {
		line(r)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func span(n *html.Node, k string) int {
	v := 0
	for _, ch := range attr(n, k) {
		if ch < '0' || ch > '9' {
			return 1
		}
		v = v*10 + int(ch-'0')
	}
	return min(max(v, 1), 100)
}

func findTag(n *html.Node, tag string) bool {
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type == html.ElementNode && (ch.Data == tag || findTag(ch, tag)) {
			return true
		}
	}
	return false
}

func (c *Conv) cellText(td *html.Node) string {
	bl := c.blocks(kids(td))
	s := strings.Join(bl, "<br>")
	s = strings.ReplaceAll(s, "\n", "<br>")
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.TrimSpace(s)
}

// ---- inline ----

func (c *Conv) inlines(nodes []*html.Node, inCode bool) string {
	var sb strings.Builder
	for _, n := range nodes {
		sb.WriteString(c.inline(n))
	}
	s := wsRe.ReplaceAllString(sb.String(), " ")
	for { // merge adjacent code spans (span.pre fragments)
		m := mergeRe.ReplaceAllString(s, "`$1$2$3`")
		if m == s {
			break
		}
		s = m
	}
	s = strings.ReplaceAll(s, "\x01", "\n")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return strings.Join(lines, "\n")
}

func codeSpan(s string) string {
	s = strings.TrimSpace(wsRe.ReplaceAllString(s, " "))
	if s == "" {
		return ""
	}
	if strings.Contains(s, "`") {
		return "`` " + s + " ``"
	}
	return "`" + s + "`"
}

func (c *Conv) inline(n *html.Node) string {
	switch n.Type {
	case html.TextNode:
		return n.Data
	case html.ElementNode:
	default:
		return ""
	}
	if skipTags[n.Data] || isHidden(n) || HasClass(n, "headerlink") || HasClass(n, "copybtn") {
		return ""
	}
	switch n.Data {
	case "br":
		return "\x01"
	case "wbr":
		return ""
	case "img":
		return "[image: " + imgLabel(n) + "]"
	case "code", "tt", "kbd", "samp":
		return codeSpan(rawText(n))
	case "em", "i", "cite", "var", "dfn":
		return wrap("*", c.inlines(kids(n), false))
	case "strong", "b":
		return wrap("**", c.inlines(kids(n), false))
	case "a":
		return c.link(n)
	}
	if HasClass(n, "math") {
		return texWrap(strings.TrimSpace(Text(n)), false)
	}
	if HasClass(n, "pre") || HasClass(n, "literal") {
		return codeSpan(rawText(n))
	}
	if n.Data == "span" && HasClass(n, "enum-member-name-def") {
		return codeSpan(rawText(n))
	}
	// A block element nested inside inline content (e.g. div in a): flatten to its text.
	return c.inlines(kids(n), false)
}

func rawText(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			sb.WriteString(n.Data)
		}
		if n.Type == html.ElementNode && (n.Data == "br" || skipTags[n.Data] || HasClass(n, "headerlink")) {
			if n.Data == "br" {
				sb.WriteByte(' ')
			}
			return
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(n)
	return sb.String()
}

func wrap(mark, s string) string {
	t := strings.TrimSpace(s)
	if t == "" {
		return s
	}
	if strings.Contains(t, mark) || strings.HasPrefix(t, "`") && strings.HasSuffix(t, "`") && mark == "*" {
		return s
	}
	lead, trail := "", ""
	if strings.HasPrefix(s, " ") {
		lead = " "
	}
	if strings.HasSuffix(s, " ") {
		trail = " "
	}
	return lead + mark + t + mark + trail
}

func (c *Conv) link(n *html.Node) string {
	text := c.inlines(kids(n), false)
	t := strings.TrimSpace(text)
	href := strings.TrimSpace(attr(n, "href"))
	if href == "" || t == "" {
		return text
	}
	target, internal, ok := c.ResolveHref(href)
	if !ok {
		return text
	}
	c.Links = append(c.Links, RawLink{Text: t, Target: target, Internal: internal})
	lead, trail := "", ""
	if strings.HasPrefix(text, " ") {
		lead = " "
	}
	if strings.HasSuffix(text, " ") {
		trail = " "
	}
	dest := target
	if internal {
		dest = "@" + target
	}
	t = strings.ReplaceAll(t, "\n", " ")
	return lead + "[" + t + "](" + strings.ReplaceAll(dest, " ", "%20") + ")" + trail
}

// ResolveHref maps an href to (target, internal, ok). Internal targets are base-relative "page#anchor".
func (c *Conv) ResolveHref(href string) (string, bool, bool) {
	return ResolveHref(c.PagePath, href)
}

// ResolveHref resolves href found on page (base-relative). Absolute official-docs URLs are remapped as internal (§7.1.3).
func ResolveHref(page, href string) (target string, internal, ok bool) {
	href = strings.TrimSpace(href)
	if href == "" || strings.HasPrefix(strings.ToLower(href), "javascript:") {
		return "", false, false
	}
	if schemeRe.MatchString(href) {
		if m := officialRe.FindString(href); m != "" {
			rest := href[len(m):]
			p, frag, _ := strings.Cut(rest, "#")
			p, _, _ = strings.Cut(p, "?")
			if isPagePath(p) {
				return normPage(p) + fragSuffix(frag), true, true
			}
		}
		return href, false, true
	}
	if strings.HasPrefix(href, "//") {
		return "https:" + href, false, true
	}
	p, frag, _ := strings.Cut(href, "#")
	p, _, _ = strings.Cut(p, "?")
	if dec, err := url.PathUnescape(p); err == nil {
		p = dec
	}
	frag, _ = url.PathUnescape(frag)
	if p == "" {
		return page + fragSuffix(frag), true, true
	}
	if strings.HasPrefix(p, "/") {
		p = strings.TrimLeft(p, "/")
	} else {
		p = path.Join(path.Dir(page), p)
		if strings.HasSuffix(href, "/") || strings.HasSuffix(strings.SplitN(href, "#", 2)[0], "/") {
			p += "/"
		}
	}
	if p == ".." || strings.HasPrefix(p, "../") || !isPagePath(p) {
		return "", false, false
	}
	return normPage(p) + fragSuffix(frag), true, true
}

func fragSuffix(f string) string {
	if f == "" {
		return ""
	}
	return "#" + f
}

func isPagePath(p string) bool {
	l := strings.ToLower(p)
	return p == "" || strings.HasSuffix(p, "/") || strings.HasSuffix(l, ".html") || strings.HasSuffix(l, ".htm")
}

func normPage(p string) string {
	if p == "" || p == "." {
		return "index.html"
	}
	if strings.HasSuffix(p, "/") {
		return p + "index.html"
	}
	return path.Clean(p)
}

func boldTerm(t string) string {
	if strings.HasPrefix(t, "`") && strings.HasSuffix(t, "`") {
		return t
	}
	return "**" + t + "**"
}

// indent prefixes every line after the first with pad (blank lines stay empty).
func indent(s, pad string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", "\n"+pad), "\n"+pad+"\n", "\n\n")
}
