package parse

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"

	"cuda-docs-mcp/internal/markdown"
)

var structSuffixRe = regexp.MustCompile(`\s+(Struct|Union|Class)\s+Reference$`)
var memberRe = regexp.MustCompile(`::\s*(\w+)\s*(?:\[.*)?$`)

func normSig(s string) string {
	return strings.Join(strings.Fields(strings.NewReplacer("​", "", "¶", "").Replace(s)), " ")
}

func entryAnchor(dt *html.Node) string {
	a := findFirst(dt, func(n *html.Node) bool { return isEl(n, "a") && (attrOf(n, "name") != "" || attrOf(n, "id") != "") })
	if a == nil {
		return ""
	}
	if v := attrOf(a, "name"); v != "" {
		return v
	}
	return attrOf(a, "id")
}

func groupKind(title string, isStruct bool) string {
	switch strings.ToLower(strings.TrimSpace(title)) {
	case "functions", "public functions", "public member functions", "static public member functions":
		return "function"
	case "typedefs":
		return "typedef"
	case "enumerations", "enums":
		return "enum"
	case "defines", "macros":
		return "macro"
	case "variables", "public variables", "data fields", "public static variables", "data members":
		if isStruct {
			return "member"
		}
		return "variable"
	}
	return ""
}

type entry struct {
	dt    *html.Node
	parts []*html.Node
}

// legacy builds family A (DITA/Doxygen) pages.
func (b *builder) legacy(art *html.Node) {
	titleH := findFirst(art, func(n *html.Node) bool { return isEl(n, "h2") && hasClass(n, "topictitle2") })
	if titleH == nil {
		titleH = findFirst(art, isHeading)
	}
	num, title := "", ""
	if titleH != nil {
		num, title = headingInfo(titleH, true)
	}
	topic := art
	if t := findFirst(art, func(n *html.Node) bool { return isEl(n, "div") && hasClass(n, "topic") }); t != nil {
		topic = t
	}
	entries := findAll(art, func(n *html.Node) bool { return isEl(n, "dt") && hasClass(n, "description") })
	if len(entries) == 0 {
		if identRe.MatchString(title) { // one-entity-per-page (libdevice)
			idx := b.newNode(&Node{Kind: "api", APIKind: "function", Title: title, Number: num, Parent: -1})
			n := b.pg.Nodes[idx]
			b.anchors = map[string]bool{"": true}
			n.Syms = append(n.Syms, Sym{title, "function"})
			if pre := findFirst(art, func(x *html.Node) bool { return isEl(x, "pre") }); pre != nil {
				n.Signature = normSig(rawPre(pre))
			}
			if id := attrOf(topic, "id"); id != "" {
				n.Aliases = append(n.Aliases, id)
				b.anchors[id] = true
			}
			b.walk(topic, idx, topic, titleH)
			return
		}
		b.generic(art)
		return
	}
	isStruct := false
	base := b.pg.Path[strings.LastIndex(b.pg.Path, "/")+1:]
	if strings.HasPrefix(base, "struct") || strings.HasPrefix(base, "union") || structSuffixRe.MatchString(title) {
		isStruct = true
	}
	names := map[string]string{}
	for _, a := range findAll(art, func(n *html.Node) bool {
		return isEl(n, "a") && strings.HasPrefix(attrOf(n, "href"), "#") && n.Parent != nil && n.Parent.Type == html.ElementNode && (hasClass(n.Parent, "member_name") || hasClass(n.Parent, "member_name_long_type"))
	}) {
		names[strings.TrimPrefix(attrOf(a, "href"), "#")] = markdown.Text(a)
	}
	structName := title
	page := &Node{Kind: "page", Title: title, Number: num, Parent: -1}
	if isStruct {
		structName = structSuffixRe.ReplaceAllString(title, "")
		page.Kind, page.APIKind, page.Title = "api", "struct", structName
		page.Syms = append(page.Syms, Sym{structName, "struct"})
	}
	pageIdx := b.newNode(page)
	b.anchors = map[string]bool{"": true}
	if id := attrOf(topic, "id"); id != "" {
		page.Aliases = append(page.Aliases, id)
		b.anchors[id] = true
	}
	// intro: content before the member summary / description
	for c := topic.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		if isHeading(c) && (hasClass(c, "fake_sectiontitle") || hasClass(c, "sectiontitle")) || isEl(c, "dl") && hasClass(c, "members") || hasClass(c, "description") {
			break
		}
		if c == titleH || isEl(c, "h2") || isEl(c, "a") {
			continue
		}
		page.parts = append(page.parts, c)
	}
	for _, desc := range findAll(art, func(n *html.Node) bool { return isEl(n, "div") && hasClass(n, "description") }) {
		parent := pageIdx
		kind := ""
		for c := desc.FirstChild; c != nil; c = c.NextSibling {
			switch {
			case isHeading(c):
				t := markdown.Text(c)
				kind = groupKind(t, isStruct)
				parent = b.newNode(&Node{Kind: "section", Title: t, Anchor: b.uniqueAnchor(b.synthAnchor(t)), Level: page.Level + 1, Parent: pageIdx, Synthetic: true})
			case isEl(c, "dl") && hasClass(c, "description"):
				var cur *entry
				var list []*entry
				for e := c.FirstChild; e != nil; e = e.NextSibling {
					if isEl(e, "dt") && hasClass(e, "description") {
						cur = &entry{dt: e}
						list = append(list, cur)
					} else if cur != nil && e.Type == html.ElementNode {
						cur.parts = append(cur.parts, e)
					}
				}
				for _, en := range list {
					b.legacyEntry(en, parent, kind, isStruct, structName, names)
				}
			}
		}
	}
}

func rawPre(pre *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			sb.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(pre)
	return sb.String()
}

func (b *builder) legacyEntry(en *entry, parent int, kind string, isStruct bool, structName string, names map[string]string) {
	anchor := entryAnchor(en.dt)
	sig := normSig(markdown.Text(en.dt))
	sig = strings.TrimSpace(strings.TrimSuffix(sig, "[inherited]"))
	if strings.HasPrefix(sig, "enum ") && kind != "member" {
		kind = "enum"
	}
	if kind == "" {
		switch {
		case strings.HasPrefix(sig, "typedef"):
			kind = "typedef"
		case strings.HasPrefix(sig, "#define"):
			kind = "macro"
		case strings.Contains(sig, "("):
			kind = "function"
		default:
			kind = "variable"
		}
	}
	name := names[anchor]
	if name == "" {
		if m := memberRe.FindStringSubmatch(sig); m != nil {
			name = m[1]
		} else if kind == "function" || kind == "typedef" && strings.Contains(sig, "(") {
			name = lastIdent(sig)
		} else {
			name = lastIdentNoParen(sig)
		}
	}
	qual := name
	if isStruct && (kind == "member" || kind == "function" || kind == "variable") {
		qual = structName + "::" + name
		if kind == "variable" {
			kind = "member"
		}
	}
	synth := false
	if anchor == "" {
		anchor, synth = b.synthAnchor(qual), true
	}
	n := &Node{Kind: "api", APIKind: kind, Title: qual, Anchor: b.uniqueAnchor(anchor), Level: b.pg.Nodes[parent].Level + 1, Parent: parent, Signature: sig, Synthetic: synth}
	n.pre = "```c\n" + sig + "\n```"
	n.Syms = append(n.Syms, Sym{qual, kind})
	// enumerators
	var enums []*html.Node
	if kind == "enum" {
		for _, dl := range findAllIn(en.parts, func(x *html.Node) bool { return isEl(x, "dl") && hasClass(x, "enumerator") }) {
			enums = append(enums, dl)
		}
	}
	type ev struct {
		name, sig string
		dd        *html.Node
	}
	var evs []ev
	for _, dl := range enums {
		for c := dl.FirstChild; c != nil; c = c.NextSibling {
			if !isEl(c, "dt") {
				continue
			}
			def := findFirst(c, func(x *html.Node) bool { return hasClass(x, "enum-member-name-def") })
			if def == nil {
				continue
			}
			s := normSig(markdown.Text(def))
			var dd *html.Node
			for s2 := c.NextSibling; s2 != nil; s2 = s2.NextSibling {
				if isEl(s2, "dd") {
					dd = s2
					break
				}
				if isEl(s2, "dt") {
					break
				}
			}
			nm := s
			if i := strings.Index(nm, " ="); i > 0 {
				nm = nm[:i]
			}
			evs = append(evs, ev{strings.TrimSpace(nm), s, dd})
		}
		// detach the values block from the enum's own content
		rm := dl
		if p := dl.Parent; p != nil && hasClass(p, "enum-members") {
			rm = p
		}
		if rm.Parent != nil {
			rm.Parent.RemoveChild(rm)
		}
	}
	n.parts = en.parts
	if len(evs) > 0 {
		var ns []string
		for _, e := range evs {
			ns = append(ns, "`"+e.name+"`")
		}
		n.post = "\n\n**Values**: " + strings.Join(ns, ", ")
	}
	idx := b.newNode(n)
	for _, e := range evs {
		c := &Node{Kind: "api", APIKind: "enumerator", Title: e.name, Anchor: b.uniqueAnchor(n.Anchor + "~" + e.name), Level: n.Level + 1, Parent: idx, Signature: e.sig}
		c.pre = "`" + e.sig + "`"
		c.Syms = append(c.Syms, Sym{e.name, "enumerator"})
		if e.dd != nil {
			c.parts = kidsOf(e.dd)
		}
		b.newNode(c)
	}
}

func lastIdentNoParen(s string) string {
	ids := regexp.MustCompile(`[A-Za-z_]\w*`).FindAllString(s, -1)
	if len(ids) == 0 {
		return s
	}
	return ids[len(ids)-1]
}

func kidsOf(n *html.Node) []*html.Node {
	var out []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		out = append(out, c)
	}
	return out
}

func findAllIn(nodes []*html.Node, f func(*html.Node) bool) []*html.Node {
	var out []*html.Node
	for _, n := range nodes {
		out = append(out, findAll(n, f)...)
	}
	return out
}
