// Package parse turns an HTML page into a tree of nodes plus symbols and links (spec §7.2–§7.4).
package parse

import (
	"bytes"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"

	"cuda-docs-mcp/internal/markdown"
	"cuda-docs-mcp/internal/util"
)

// ParserVersion must be bumped whenever extraction or conversion output changes.
const ParserVersion = 1

type Sym struct{ Name, Kind string }

// Node is one retrievable unit (page, section or API entry).
type Node struct {
	Kind, APIKind string // kind: page|section|api
	Title, Number string
	Anchor        string // "" for the page node
	Level         int
	Parent        int // index into Page.Nodes, -1 for the page node
	Markdown      string
	Signature     string
	Brief         string
	Deprecated    bool
	Synthetic     bool
	Aliases       []string // alternative anchors
	Syms          []Sym
	Links         []markdown.RawLink
	TokOwn        int
	TokSub        int

	parts []*html.Node
	pre   string // markdown prefix (signature fence)
	post  string // markdown suffix
}

// Page is the result of parsing one HTML file.
type Page struct {
	Path      string
	Title     string // <title> text
	Family    string // A|B|C|D
	IsIndex   bool
	Nodes     []*Node
	Hrefs     []string // in-scope internal page paths linked from the page (crawl)
	Nav       []string // navigation order (toctree/sidebar), index pages only
	Canonical string
}

var (
	numTitleRe  = regexp.MustCompile(`^((?:[A-Z]\.)?\d+(?:\.\d+)*)\.?\s+(\S.*)$`)
	indexNameRe = regexp.MustCompile(`^(functions(_.*)?|annotated|modules|notices-header|genindex|contents|hierarchy|classes|files|globals(_.*)?)\.html$`)
	slugRe      = regexp.MustCompile(`[^a-z0-9]+`)
	identRe     = regexp.MustCompile(`^[A-Za-z_]\w*$`)
)

// Parse parses one page. It never panics: a panic is returned as an error.
func Parse(pagePath string, body []byte) (pg *Page, err error) {
	defer func() {
		if r := recover(); r != nil {
			pg, err = nil, fmt.Errorf("parse %s: panic: %v", pagePath, r)
		}
	}()
	rd, err := charset.NewReader(bytes.NewReader(body), "")
	if err != nil {
		rd = bytes.NewReader(body)
	}
	doc, err := html.Parse(rd)
	if err != nil {
		return nil, err
	}
	b := &builder{pg: &Page{Path: pagePath}, hasStruct: map[*html.Node]bool{}, slugs: map[string]int{}}
	b.pg.Title = markdown.Text(findFirst(doc, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "title" }))
	b.collectHrefs(doc)
	if l := findFirst(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "link" && attrOf(n, "rel") == "canonical"
	}); l != nil {
		b.pg.Canonical = attrOf(l, "href")
	}
	clean(doc)
	b.build(doc)
	b.finish()
	return b.pg, nil
}

type builder struct {
	pg        *Page
	hasStruct map[*html.Node]bool
	slugs     map[string]int
	anchors   map[string]bool
}

// ---- DOM helpers ----

func attrOf(n *html.Node, k string) string {
	for _, a := range n.Attr {
		if a.Key == k {
			return a.Val
		}
	}
	return ""
}

func findFirst(n *html.Node, f func(*html.Node) bool) *html.Node {
	if n == nil {
		return nil
	}
	if f(n) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if r := findFirst(c, f); r != nil {
			return r
		}
	}
	return nil
}

func findAll(n *html.Node, f func(*html.Node) bool) []*html.Node {
	var out []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if f(n) {
			out = append(out, n)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return out
}

func isEl(n *html.Node, tags ...string) bool {
	if n == nil || n.Type != html.ElementNode {
		return false
	}
	for _, t := range tags {
		if n.Data == t {
			return true
		}
	}
	return false
}

func hasClass(n *html.Node, c string) bool { return markdown.HasClass(n, c) }

func isHeading(n *html.Node) bool {
	return n.Type == html.ElementNode && len(n.Data) == 2 && n.Data[0] == 'h' && n.Data[1] >= '1' && n.Data[1] <= '6'
}

func headingLevel(n *html.Node) int { return int(n.Data[1] - '0') }

var removeTags = map[string]bool{"script": true, "style": true, "noscript": true, "nav": true, "header": true, "footer": true, "form": true}
var removeClasses = []string{"headerlink", "wy-breadcrumbs", "rst-footer-buttons", "related", "sphinxsidebar", "toc-backref", "copybtn", "feedback"}

// clean removes chrome (§7.3) in place.
func clean(root *html.Node) {
	var rm []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			drop := removeTags[n.Data]
			if !drop {
				id := attrOf(n, "id")
				drop = strings.HasPrefix(id, "breadcrumbs") || id == "release-info" || id == "resize-nav" || id == "site-nav"
			}
			if !drop {
				for _, c := range removeClasses {
					if hasClass(n, c) {
						drop = true
						break
					}
				}
			}
			if !drop {
				st := strings.ReplaceAll(strings.ToLower(attrOf(n, "style")), " ", "")
				drop = strings.Contains(st, "display:none") || attrOf(n, "hidden") != ""
			}
			if drop {
				rm = append(rm, n)
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	for _, n := range rm {
		if n.Parent != nil {
			n.Parent.RemoveChild(n)
		}
	}
}

// collectHrefs gathers crawlable internal pages and navigation order before cleaning removes nav chrome.
func (b *builder) collectHrefs(doc *html.Node) {
	page := b.pg.Path
	if bn := findFirst(doc, func(n *html.Node) bool { return isEl(n, "base") && attrOf(n, "href") != "" }); bn != nil {
		if bu, err := url.Parse(attrOf(bn, "href")); err == nil && !bu.IsAbs() && bu.Path != "" {
			page = path.Join(path.Dir(page), bu.Path) + "/x.html"
			if !strings.HasSuffix(bu.Path, "/") {
				page = path.Join(path.Dir(b.pg.Path), bu.Path)
			}
		}
	}
	seen := map[string]bool{}
	for _, a := range findAll(doc, func(n *html.Node) bool { return isEl(n, "a", "area") && attrOf(n, "href") != "" }) {
		t, internal, ok := markdown.ResolveHref(page, attrOf(a, "href"))
		if !ok || !internal {
			continue
		}
		p, _, _ := strings.Cut(t, "#")
		if !seen[p] {
			seen[p] = true
			b.pg.Hrefs = append(b.pg.Hrefs, p)
		}
	}
	base := path.Base(b.pg.Path)
	if base == "index.html" || base == "contents.html" {
		seenN := map[string]bool{}
		for _, nav := range findAll(doc, func(n *html.Node) bool {
			return isEl(n, "nav") || hasClass(n, "wy-menu") || hasClass(n, "toctree-wrapper") || attrOf(n, "role") == "navigation"
		}) {
			for _, a := range findAll(nav, func(n *html.Node) bool { return isEl(n, "a") && attrOf(n, "href") != "" }) {
				t, internal, ok := markdown.ResolveHref(page, attrOf(a, "href"))
				if !ok || !internal {
					continue
				}
				p, _, _ := strings.Cut(t, "#")
				if !seenN[p] {
					seenN[p] = true
					b.pg.Nav = append(b.pg.Nav, p)
				}
			}
		}
	}
}

// ---- building ----

func (b *builder) newNode(n *Node) int {
	b.pg.Nodes = append(b.pg.Nodes, n)
	return len(b.pg.Nodes) - 1
}

func (b *builder) uniqueAnchor(a string) string {
	if b.anchors == nil {
		b.anchors = map[string]bool{}
	}
	base, i := a, 1
	for b.anchors[a] {
		i++
		a = fmt.Sprintf("%s~%d", base, i)
	}
	b.anchors[a] = true
	return a
}

func (b *builder) build(doc *html.Node) {
	if art := findFirst(doc, func(n *html.Node) bool { return isEl(n, "article") && attrOf(n, "id") == "contents" }); art != nil &&
		findFirst(art, func(n *html.Node) bool {
			return n.Type == html.ElementNode && (n.Data == "dt" && hasClass(n, "description") || hasClass(n, "member_name") || n.Data == "h2" && hasClass(n, "topictitle2"))
		}) != nil {
		b.pg.Family = "A"
		b.legacy(art)
		return
	}
	body := findFirst(doc, func(n *html.Node) bool { return isEl(n, "body") })
	if body == nil {
		body = doc
	}
	sph := findFirst(doc, func(n *html.Node) bool { return isEl(n, "div") && attrOf(n, "itemprop") == "articleBody" })
	if sph == nil {
		sph = findFirst(doc, func(n *html.Node) bool { return isEl(n, "div") && attrOf(n, "role") == "main" })
	}
	if sph != nil {
		if len(findAll(sph, func(n *html.Node) bool { return isAPIdl(n) })) > 0 {
			b.pg.Family = "B"
		} else {
			b.pg.Family = "C"
		}
		b.sphinx(sph)
		return
	}
	if gen := findFirst(doc, func(n *html.Node) bool {
		return isEl(n, "meta") && attrOf(n, "name") == "generator" && strings.HasPrefix(attrOf(n, "content"), "Docutils")
	}); gen != nil {
		b.pg.Family = "C"
		b.sphinx(body)
		return
	}
	b.pg.Family = "D"
	b.generic(genericContainer(doc, body))
}

func genericContainer(doc, body *html.Node) *html.Node {
	for _, f := range []func(*html.Node) bool{
		func(n *html.Node) bool { return isEl(n, "main") },
		func(n *html.Node) bool { return isEl(n, "article") },
		func(n *html.Node) bool { return isEl(n, "div") && attrOf(n, "role") == "main" },
		func(n *html.Node) bool { return attrOf(n, "id") == "content" },
		func(n *html.Node) bool { return hasClass(n, "content") },
		func(n *html.Node) bool { return hasClass(n, "body") },
	} {
		if c := findFirst(doc, f); c != nil {
			return c
		}
	}
	// the body child with the most non-link text
	var best *html.Node
	bestLen := -1
	for c := body.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			if l := nonLinkLen(c); l > bestLen {
				best, bestLen = c, l
			}
		}
	}
	if best == nil {
		return body
	}
	return best
}

func nonLinkLen(n *html.Node) int {
	if n.Type == html.TextNode {
		return len(strings.TrimSpace(n.Data))
	}
	if isEl(n, "a", "script", "style") {
		return 0
	}
	t := 0
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		t += nonLinkLen(c)
	}
	return t
}

// headingInfo returns (number, title) of a heading element.
func headingInfo(h *html.Node, legacyNumbers bool) (num, title string) {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			sb.WriteString(n.Data)
			return
		}
		if n.Type == html.ElementNode {
			if hasClass(n, "section-number") {
				if num == "" {
					num = strings.TrimRight(strings.TrimSpace(markdown.Text(n)), ".")
				}
				return
			}
			if hasClass(n, "headerlink") {
				return
			}
			if n.Data == "br" {
				sb.WriteByte(' ')
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(h)
	title = strings.Join(strings.Fields(strings.NewReplacer("¶", "", "", "", "​", "").Replace(sb.String())), " ")
	if num == "" && legacyNumbers {
		if m := numTitleRe.FindStringSubmatch(title); m != nil {
			num, title = m[1], m[2]
		}
	}
	return
}

func slug(s string) string {
	s = strings.Trim(slugRe.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if s == "" {
		s = "section"
	}
	return s
}

func (b *builder) synthAnchor(title string) string {
	s := slug(title)
	b.slugs[s]++
	if b.slugs[s] > 1 {
		return fmt.Sprintf("%s-%d", s, b.slugs[s])
	}
	return s
}

func isSection(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	if n.Data == "section" {
		return true
	}
	return n.Data == "div" && hasClass(n, "section") && attrOf(n, "id") != "" && firstHeading(n) != nil
}

func firstHeading(sec *html.Node) *html.Node {
	for c := sec.FirstChild; c != nil; c = c.NextSibling {
		if isHeading(c) {
			return c
		}
	}
	return nil
}

func isAPIdl(n *html.Node) bool {
	if !isEl(n, "dl") || !(hasClass(n, "cpp") || hasClass(n, "c")) {
		return false
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if isEl(c, "dt") && hasClass(c, "sig") {
			return true
		}
	}
	return false
}

// structural reports whether n contains a section or an API dl (memoised).
func (b *builder) structural(n *html.Node) bool {
	if v, ok := b.hasStruct[n]; ok {
		return v
	}
	r := false
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && (isSection(c) || isAPIdl(c) || b.structural(c)) {
			r = true
		}
	}
	b.hasStruct[n] = r
	return r
}

var apiKinds = map[string]string{"function": "function", "struct": "struct", "class": "struct", "union": "struct", "enum": "enum", "enum-class": "enum", "enum-struct": "enum",
	"enumerator": "enumerator", "type": "typedef", "member": "member", "macro": "macro", "var": "variable", "concept": "typedef"}

// sphinx builds nodes for Sphinx pages (families B and C).
func (b *builder) sphinx(container *html.Node) {
	var tops []*html.Node
	var find func(*html.Node)
	find = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			if isSection(c) {
				tops = append(tops, c)
			} else if b.structural(c) {
				find(c)
			}
		}
	}
	find(container)
	pageIdx := b.newNode(&Node{Kind: "page", Parent: -1})
	pn := b.pg.Nodes[pageIdx]
	if len(tops) == 1 && firstHeading(tops[0]) != nil {
		sec := tops[0]
		pn.Number, pn.Title = headingInfo(firstHeading(sec), false)
		if id := attrOf(sec, "id"); id != "" {
			pn.Aliases = append(pn.Aliases, id)
			b.anchors = map[string]bool{"": true, id: true}
		}
		b.walk(sec, pageIdx, sec, firstHeading(sec))
	} else {
		pn.Title = pageTitle(b.pg, container)
		for _, s := range tops {
			b.section(s, pageIdx)
		}
		// own content outside sections
		b.walkOutside(container, pageIdx)
	}
	if pn.Title == "" {
		pn.Title = pageTitle(b.pg, container)
	}
}

func pageTitle(pg *Page, container *html.Node) string {
	t := strings.TrimSpace(pg.Title)
	for _, sep := range []string{" :: ", " — ", " | "} {
		if i := strings.Index(t, sep); i > 0 {
			t = t[:i]
		}
	}
	if t == "" {
		if h := findFirst(container, isHeading); h != nil {
			_, t = headingInfo(h, false)
		}
	}
	if t == "" {
		t = path.Base(pg.Path)
	}
	return t
}

// walkOutside collects content that is not inside any section (page-level own content, plus API dls).
func (b *builder) walkOutside(n *html.Node, idx int) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch {
		case c.Type != html.ElementNode:
			if c.Type == html.TextNode && strings.TrimSpace(c.Data) != "" {
				b.pg.Nodes[idx].parts = append(b.pg.Nodes[idx].parts, c)
			}
		case isSection(c):
		case isAPIdl(c):
			b.apiDL(c, idx)
		case b.structural(c):
			b.walkOutside(c, idx)
		default:
			b.pg.Nodes[idx].parts = append(b.pg.Nodes[idx].parts, c)
		}
	}
}

// section creates a section node under parent.
func (b *builder) section(sec *html.Node, parent int) {
	h := firstHeading(sec)
	num, title := "", ""
	if h != nil {
		num, title = headingInfo(h, false)
	}
	anchor, synth := attrOf(sec, "id"), false
	if anchor == "" {
		anchor, synth = b.synthAnchor(title), true
	}
	n := &Node{Kind: "section", Title: title, Number: num, Anchor: b.uniqueAnchor(anchor), Level: b.pg.Nodes[parent].Level + 1, Parent: parent, Synthetic: synth}
	idx := b.newNode(n)
	b.walk(sec, idx, sec, h)
}

// walk fills node idx from the children of n, creating child sections and API nodes.
func (b *builder) walk(n *html.Node, idx int, root, skip *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch {
		case c == skip:
		case c.Type != html.ElementNode:
			if c.Type == html.TextNode && strings.TrimSpace(c.Data) != "" {
				b.pg.Nodes[idx].parts = append(b.pg.Nodes[idx].parts, c)
			}
		case isSection(c):
			b.section(c, idx)
		case isAPIdl(c):
			b.apiDL(c, idx)
		case b.structural(c):
			b.walk(c, idx, root, skip)
		default:
			b.pg.Nodes[idx].parts = append(b.pg.Nodes[idx].parts, c)
		}
	}
}

func apiClass(dl *html.Node) string {
	for _, c := range strings.Fields(attrOf(dl, "class")) {
		if k, ok := apiKinds[c]; ok {
			return k
		}
	}
	return "function"
}

// apiDL creates API nodes for a Sphinx C/C++ domain dl.
func (b *builder) apiDL(dl *html.Node, parent int) {
	kind := apiClass(dl)
	for dt := dl.FirstChild; dt != nil; dt = dt.NextSibling {
		if !isEl(dt, "dt") || !hasClass(dt, "sig") {
			continue
		}
		var dd *html.Node
		for s := dt.NextSibling; s != nil; s = s.NextSibling {
			if isEl(s, "dd") {
				dd = s
				break
			}
			if isEl(s, "dt") {
				break
			}
		}
		nameNode := findFirst(dt, func(n *html.Node) bool { return hasClass(n, "descname") })
		name := ""
		if nameNode != nil {
			name = markdown.Text(nameNode)
		}
		sig := strings.Join(strings.Fields(strings.NewReplacer("¶", "", "​", "").Replace(markdown.Text(dt))), " ")
		if name == "" {
			name = lastIdent(sig)
		}
		id := attrOf(dt, "id")
		pn := b.pg.Nodes[parent]
		qual := name
		if pn.Kind == "api" && (pn.APIKind == "struct" || pn.APIKind == "enum") && pn.Title != "" {
			if kind == "member" || kind == "function" || kind == "variable" || kind == "enumerator" || kind == "typedef" {
				qual = pn.Title + "::" + name
			}
		}
		if kind == "member" && qual == name {
			// members outside a known struct keep the plain name
		}
		anchor, synth := id, false
		if anchor == "" {
			anchor, synth = b.synthAnchor(qual), true
		}
		n := &Node{Kind: "api", APIKind: kind, Title: qual, Anchor: b.uniqueAnchor(anchor), Level: pn.Level + 1, Parent: parent, Signature: sig, Synthetic: synth}
		n.pre = "```cpp\n" + sig + "\n```"
		n.Syms = append(n.Syms, Sym{qual, kind})
		if qual != name && kind == "enumerator" {
			n.Syms = append(n.Syms, Sym{name, kind})
		}
		for _, e := range findAll(dt, func(x *html.Node) bool { return attrOf(x, "id") != "" && x != dt }) {
			n.Aliases = append(n.Aliases, attrOf(e, "id"))
		}
		idx := b.newNode(n)
		if dd != nil {
			b.walk(dd, idx, dd, nil)
		}
	}
}

func lastIdent(s string) string {
	if i := strings.Index(s, "("); i > 0 {
		s = s[:i]
	}
	ids := regexp.MustCompile(`[A-Za-z_]\w*`).FindAllString(s, -1)
	if len(ids) == 0 {
		return strings.TrimSpace(s)
	}
	return ids[len(ids)-1]
}

// generic splits by headings (family D and legacy pages without API entries).
func (b *builder) generic(container *html.Node) {
	items := b.flatten(container, nil)
	pageIdx := b.newNode(&Node{Kind: "page", Parent: -1})
	pn := b.pg.Nodes[pageIdx]
	b.anchors = map[string]bool{"": true}
	stack := []int{pageIdx}
	levels := map[int]int{pageIdx: 0}
	first := true
	pageLevel := 0
	for _, it := range items {
		if isHeading(it) {
			num, title := headingInfo(it, true)
			if title == "" {
				continue
			}
			if first && len(pn.parts) == 0 {
				first = false
				pn.Number, pn.Title = num, title
				pageLevel = headingLevel(it)
				if a := headingAnchor(it); a != "" {
					pn.Aliases = append(pn.Aliases, a)
					b.anchors[a] = true
				}
				continue
			}
			first = false
			lvl := headingLevel(it)
			for len(stack) > 1 && levels[stack[len(stack)-1]] >= lvl {
				stack = stack[:len(stack)-1]
			}
			parent := stack[len(stack)-1]
			anchor, synth := headingAnchor(it), false
			if anchor == "" {
				anchor, synth = b.synthAnchor(title), true
			}
			idx := b.newNode(&Node{Kind: "section", Title: title, Number: num, Anchor: b.uniqueAnchor(anchor), Level: b.pg.Nodes[parent].Level + 1, Parent: parent, Synthetic: synth})
			levels[idx] = lvl
			stack = append(stack, idx)
			continue
		}
		if isBlank(it) {
			continue // whitespace and empty anchors do not end the "title comes first" window
		}
		first = false
		cur := b.pg.Nodes[stack[len(stack)-1]]
		cur.parts = append(cur.parts, it)
	}
	_ = pageLevel
	if pn.Title == "" {
		pn.Title = pageTitle(b.pg, container)
	}
}

// isBlank reports whitespace text and elements without text, images, code or tables.
func isBlank(n *html.Node) bool {
	if n.Type == html.TextNode {
		return strings.TrimSpace(n.Data) == ""
	}
	if n.Type != html.ElementNode {
		return true
	}
	if findFirst(n, func(x *html.Node) bool { return isEl(x, "img", "pre", "table", "svg") }) != nil {
		return false
	}
	return markdown.Text(n) == ""
}

func headingAnchor(h *html.Node) string {
	if id := attrOf(h, "id"); id != "" {
		return id
	}
	for p := h.PrevSibling; p != nil; p = p.PrevSibling {
		if p.Type == html.TextNode && strings.TrimSpace(p.Data) == "" {
			continue
		}
		if isEl(p, "a", "span") && strings.TrimSpace(markdown.Text(p)) == "" {
			if v := attrOf(p, "id"); v != "" {
				return v
			}
			return attrOf(p, "name")
		}
		break
	}
	if a := findFirst(h, func(n *html.Node) bool {
		return isEl(n, "a", "span") && (attrOf(n, "id") != "" || attrOf(n, "name") != "")
	}); a != nil {
		if v := attrOf(a, "id"); v != "" {
			return v
		}
		return attrOf(a, "name")
	}
	return ""
}

// flatten expands wrappers that contain headings so headings become siblings of content.
func (b *builder) flatten(n *html.Node, out []*html.Node) []*html.Node {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch {
		case isHeading(c):
			out = append(out, c)
		case c.Type == html.ElementNode && findFirst(c, func(x *html.Node) bool { return x != c && isHeading(x) }) != nil:
			out = b.flatten(c, out)
		default:
			out = append(out, c)
		}
	}
	return out
}

// ---- finishing ----

func (b *builder) finish() {
	pg := b.pg
	base := path.Base(pg.Path)
	for i := range pg.Nodes {
		if pg.Family != "A" {
			b.nodeSymbols(i)
		}
	}
	for i, n := range pg.Nodes {
		c := &markdown.Conv{PagePath: pg.Path}
		body := c.Blocks(n.parts)
		md := body
		if n.pre != "" {
			md = n.pre
			if body != "" {
				md += "\n\n" + body
			}
		}
		if n.post != "" {
			md += n.post
		}
		n.Markdown = strings.TrimSpace(md)
		n.Links = c.Links
		n.Deprecated = n.Deprecated || c.Deprecated
		n.Brief = brief(body)
		n.parts = nil
		n.TokOwn = util.Tokens(n.Markdown)
		n.TokSub = n.TokOwn
		_ = i
	}
	for i := len(pg.Nodes) - 1; i > 0; i-- {
		if p := pg.Nodes[i].Parent; p >= 0 {
			pg.Nodes[p].TokSub += pg.Nodes[i].TokSub
		}
	}
	if len(pg.Nodes) == 0 {
		return
	}
	pn := pg.Nodes[0]
	// index pages
	total, link := 0, 0
	_ = total
	_ = link
	if indexNameRe.MatchString(base) || linkRatio(pn.Markdown) > 0.6 && pn.TokOwn > 50 {
		pg.IsIndex = true
	}
	if pg.IsIndex && len(pg.Nodes) > 1 && indexNameRe.MatchString(base) {
		// page node only: fold children's content in
		var parts []string
		for _, n := range pg.Nodes {
			if n.Title != "" && n != pn {
				parts = append(parts, "**"+n.Title+"**")
			}
			if n.Markdown != "" {
				parts = append(parts, n.Markdown)
			}
		}
		pn.Markdown = strings.Join(parts, "\n\n")
		pn.TokOwn = util.Tokens(pn.Markdown)
		pn.TokSub = pn.TokOwn
		pg.Nodes = pg.Nodes[:1]
	}
}

var linkMdRe = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)

// linkRatio is the share of text characters that sit inside Markdown links.
func linkRatio(md string) float64 {
	if len(md) == 0 {
		return 0
	}
	linked := 0
	for _, m := range linkMdRe.FindAllStringSubmatch(md, -1) {
		linked += len(m[1])
	}
	plain := len(linkMdRe.ReplaceAllString(md, ""))
	if linked+plain == 0 {
		return 0
	}
	return float64(linked) / float64(linked+plain)
}

var (
	fenceRe  = regexp.MustCompile("(?s)```.*?```")
	imgTxtRe = regexp.MustCompile(`\[(?:image|figure):[^\]]*\]`)
)

// brief returns the first sentence (or ≤200 chars) of the first prose paragraph.
func brief(md string) string {
	md = fenceRe.ReplaceAllString(md, "")
	for _, p := range strings.Split(md, "\n\n") {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "**") && strings.HasSuffix(p, "**") || strings.HasPrefix(p, "|") || strings.HasPrefix(p, "- ") || strings.HasPrefix(p, "$$") {
			continue
		}
		p = strings.TrimSpace(strings.TrimPrefix(p, "> "))
		p = linkMdRe.ReplaceAllString(p, "$1")
		p = strings.ReplaceAll(strings.ReplaceAll(p, "`", ""), "\n", " ")
		p = imgTxtRe.ReplaceAllString(p, "")
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if i := strings.Index(p, ". "); i >= 15 && i < 200 {
			return p[:i+1]
		}
		if len(p) > 200 {
			cut := 200
			for cut > 0 && !utf8Start(p[cut]) {
				cut--
			}
			return p[:cut] + "…"
		}
		return p
	}
	return ""
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
