package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"cuda-docs-mcp/internal/index"
	"cuda-docs-mcp/internal/refs"
)

type readIn struct {
	Ref       string `json:"ref,omitempty" jsonschema:"node ref: canonical ref, api:<name>, docs URL or relative path (required unless cursor is given)"`
	Source    string `json:"source,omitempty" jsonschema:"source name when the ref has no source prefix"`
	Mode      string `json:"mode,omitempty" jsonschema:"auto | full | own | outline (default auto)"`
	MaxTokens int    `json:"max_tokens,omitempty" jsonschema:"output budget (default 6000, max 20000)"`
	Cursor    string `json:"cursor,omitempty" jsonschema:"continue a previous read; other params are ignored except max_tokens"`
	Links     string `json:"links,omitempty" jsonschema:"compact | none (default compact)"`
}

type cursor struct {
	S string `json:"s"` // source
	N int64  `json:"n"` // node id
	O int    `json:"o"` // byte offset in the rendered subtree
	M string `json:"m"` // mode: full | own
	B string `json:"b"` // build id
	P string `json:"p"` // page path (re-resolution after a rebuild)
	A string `json:"a"` // anchor
	L string `json:"l"` // links mode
}

func encodeCursor(c cursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (cursor, error) {
	var c cursor
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || json.Unmarshal(b, &c) != nil || c.S == "" {
		return c, fmt.Errorf("invalid cursor; pass the cursor string from a previous read exactly as given")
	}
	return c, nil
}

func read(ctx context.Context, e *Env, in readIn) (string, error) {
	maxTok := clamp(in.MaxTokens, 6000, 200, 20000)
	if in.Cursor != "" {
		return readCursor(ctx, e, in, maxTok)
	}
	if strings.TrimSpace(in.Ref) == "" {
		return "", fmt.Errorf("ref is required unless cursor is given (e.g. ref=\"api:cudaMemcpyAsync\" or \"12.6:cuda-c-programming-guide/index.html#shared-memory\")")
	}
	mode := in.Mode
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" && mode != "full" && mode != "own" && mode != "outline" {
		return "", fmt.Errorf("mode must be auto, full, own or outline (got %q)", in.Mode)
	}
	links := in.Links
	if links == "" {
		links = "compact"
	}
	if links != "compact" && links != "none" {
		return "", fmt.Errorf("links must be compact or none (got %q)", in.Links)
	}
	res, err := refs.Resolve(ctx, e.M, in.Ref, in.Source)
	if err != nil {
		return "", err
	}
	defer res.Release()
	f := refs.NewFmt(e.M, res.Src, res.DB)
	if len(res.Nodes) == 1 {
		return readNode(e, res.Src, res.DB, f, res.Nodes[0], mode, maxTok, 0, links)
	}
	// several nodes share the name
	total := 0
	for _, n := range res.Nodes {
		total += n.TokOwn
	}
	if total <= maxTok {
		var parts []string
		for _, n := range res.Nodes {
			s, err := readNode(e, res.Src, res.DB, f, n, "own", maxTok/len(res.Nodes), 0, links)
			if err != nil {
				return "", err
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, "\n---\n\n"), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%q matches %d entries (~%d tok together, over the %d budget). Pick one and read its ref:\n", in.Ref, len(res.Nodes), total, maxTok)
	for _, n := range res.Nodes {
		sig := oneLine(n.Signature, 160)
		if sig == "" {
			sig = n.Title
		}
		fmt.Fprintf(&sb, "- [%s] %s — %s\n", n.Doc, sig, f.Canonical(n))
	}
	return sb.String(), nil
}

func readCursor(ctx context.Context, e *Env, in readIn, maxTok int) (string, error) {
	c, err := decodeCursor(in.Cursor)
	if err != nil {
		return "", err
	}
	src, err := e.M.Get(c.S)
	if err != nil {
		return "", err
	}
	db, release, err := src.Acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	n, err := db.Node(c.N, false)
	if err != nil || c.B != db.Meta("build_id") {
		// index was rebuilt: re-resolve by (page, anchor); the offset falls back to the nearest block boundary
		if n, err = db.NodeAt(c.P, c.A, false); err != nil {
			return "", fmt.Errorf("the index was rebuilt and the node %s#%s no longer exists; read it again from its ref", c.P, c.A)
		}
	}
	f := refs.NewFmt(e.M, src, db)
	links := c.L
	if links == "" {
		links = "compact"
	}
	return readNode(e, src, db, f, n, c.M, maxTok, c.O, links)
}

func renderHeader(e *Env, s *index.Source, db *index.DB, f refs.Fmt, n *index.Node) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n", titleOf(n))
	crumb := refs.Crumb(n.Breadcrumb, 120)
	fmt.Fprintf(&sb, "%s  ·  ref: %s  ·  ~%d tok  ·  source %s (%s)\n", crumb, f.Canonical(n), n.TokSub, s.Name, s.VersionString())
	prev, next := db.Siblings(n)
	var nav []string
	if prev != nil {
		nav = append(nav, "[prev: "+f.Ref(prev)+"]")
	}
	if next != nil {
		nav = append(nav, "[next: "+f.Ref(next)+"]")
	}
	if n.Parent != 0 {
		if p, err := db.Node(n.Parent, false); err == nil {
			nav = append(nav, "[parent: "+f.Ref(p)+"]")
		}
	}
	if len(nav) > 0 {
		sb.WriteString(strings.Join(nav, " ") + "\n")
	}
	return sb.String()
}

// ---- rendering and pagination ----

type blk struct {
	text       string
	start, end int
}

// splitBlocks splits Markdown at blank lines outside code fences.
func splitBlocks(md string) []string {
	var out []string
	var cur []string
	fence := ""
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.Join(cur, "\n"))
			cur = nil
		}
	}
	for _, l := range strings.Split(md, "\n") {
		t := strings.TrimSpace(l)
		if fence != "" {
			cur = append(cur, l)
			if strings.HasPrefix(t, fence) && strings.Trim(t, "`") == "" {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(t, "```") {
			flush()
			fence = "```"
			for strings.HasPrefix(t, fence+"`") {
				fence += "`"
			}
			cur = append(cur, l)
			continue
		}
		if t == "" {
			flush()
			continue
		}
		cur = append(cur, l)
	}
	flush()
	return out
}

// renderBlocks renders n (own) or n with its subtree (full) as blocks. The requested node has no heading (the header carries it).
func renderBlocks(db *index.DB, f refs.Fmt, n *index.Node, mode, links string) ([]blk, string, error) {
	nodes := []*index.Node{n}
	if mode == "full" {
		d, err := db.Descendants(n, true)
		if err != nil {
			return nil, "", err
		}
		nodes = append(nodes, d...)
	}
	var texts []string
	for i, x := range nodes {
		if i == 0 {
			if x.Markdown == "" {
				x2, err := db.Node(x.ID, true)
				if err != nil {
					return nil, "", err
				}
				x = x2
			}
		} else {
			rel := x.Level - n.Level
			texts = append(texts, strings.Repeat("#", min(rel+2, 6))+" "+titleOf(x))
		}
		md := f.Rewrite(x.Markdown, x, links)
		texts = append(texts, splitBlocks(md)...)
	}
	var out []blk
	var sb strings.Builder
	for i, t := range texts {
		if i > 0 {
			sb.WriteString("\n\n")
		}
		out = append(out, blk{text: t, start: sb.Len(), end: sb.Len() + len(t)})
		sb.WriteString(t)
	}
	return out, sb.String(), nil
}

// ownEnd returns the offset just past the requested node's own blocks in a full rendering.
func ownEnd(blocks []blk) int {
	for _, b := range blocks {
		if strings.HasPrefix(b.text, "###") && !strings.HasPrefix(b.text, "####") || strings.HasPrefix(b.text, "## ") {
			return b.start
		}
	}
	return -1
}

func readNode(e *Env, s *index.Source, db *index.DB, f refs.Fmt, n *index.Node, mode string, maxTok, offset int, links string) (string, error) {
	header := renderHeader(e, s, db, f, n)
	if note := s.BuildingNote(); note != "" {
		header = strings.TrimSpace(note) + "\n\n" + header
	}
	budget := max(maxTok-tokens(header)-40, 100)
	if mode == "outline" {
		return header + "\n" + outline(db, f, n), nil
	}
	renderMode := mode
	autoOutline := false
	if mode == "auto" {
		renderMode = "full"
		if n.TokSub > maxTok {
			autoOutline = true
		}
	}
	blocks, text, err := renderBlocks(db, f, n, renderMode, links)
	if err != nil {
		return "", err
	}
	if len(blocks) == 0 {
		body := "(no own content)"
		if kids, _ := db.Children(n.ID, false); len(kids) > 0 {
			body += "; children:\n" + contents(db, f, kids, budget)
		}
		return header + "\n" + body + "\n", nil
	}
	cm := renderMode
	if offset >= len(text) {
		return header + "\n(end of content)\n", nil
	}
	if autoOutline && offset == 0 {
		if kids, _ := db.Children(n.ID, false); len(kids) == 0 {
			autoOutline = false // nothing to outline: plain truncated read below
		}
	}
	if autoOutline && offset == 0 {
		oe := ownEnd(blocks)
		if oe < 0 {
			oe = len(text)
		}
		kids, _ := db.Children(n.ID, false)
		contentsText := contents(db, f, kids, budget/4)
		own := blocks
		if oe < len(text) {
			own = blocksBefore(blocks, oe)
		}
		ownBudget := budget - tokens(contentsText) - 30
		body, end, done := chunk(own, 0, max(ownBudget, 100))
		var sb strings.Builder
		sb.WriteString(header + "\n" + body + "\n")
		if len(kids) > 0 {
			sb.WriteString("\n### Contents\n" + contentsText)
		}
		next := end
		if done && oe < len(text) {
			next = oe
		}
		if next < len(text) {
			fmt.Fprintf(&sb, "\n--- own content shown; the whole subtree is ~%d tok. Continue linearly: read(cursor=\"%s\") or read a child ref above\n",
				tokens(text), encodeCursor(cursor{S: s.Name, N: n.ID, O: next, M: "full", B: db.Meta("build_id"), P: n.PagePath, A: n.Anchor, L: links}))
		}
		return sb.String(), nil
	}
	body, end, done := chunk(blocks, offset, budget)
	var sb strings.Builder
	sb.WriteString(header + "\n" + body + "\n")
	if !done {
		fmt.Fprintf(&sb, "\n--- truncated: %d/%d tok. Continue: read(cursor=\"%s\")\n", tokens(text[:min(end, len(text))]), tokens(text),
			encodeCursor(cursor{S: s.Name, N: n.ID, O: end, M: cm, B: db.Meta("build_id"), P: n.PagePath, A: n.Anchor, L: links}))
	}
	return sb.String(), nil
}

func blocksBefore(b []blk, off int) []blk {
	for i, x := range b {
		if x.start >= off {
			return b[:i]
		}
	}
	return b
}

func contents(db *index.DB, f refs.Fmt, kids []*index.Node, budget int) string {
	var sb strings.Builder
	for i, k := range kids {
		line := fmt.Sprintf("- %s — %s (~%s tok)\n", titleOf(k), f.Ref(k), tokFmt(k.TokSub))
		if tokens(sb.String())+tokens(line) > budget && i > 0 {
			fmt.Fprintf(&sb, "- … %d more children (use get_toc ref=%s)\n", len(kids)-i, f.Ref(kids[0]))
			break
		}
		sb.WriteString(line)
	}
	return sb.String()
}

func outline(db *index.DB, f refs.Fmt, n *index.Node) string {
	var sb strings.Builder
	kids, _ := db.Children(n.ID, false)
	if len(kids) == 0 {
		return "(no child nodes)\n"
	}
	for _, k := range kids {
		fmt.Fprintf(&sb, "- %s — %s (~%s tok)\n", titleOf(k), f.Ref(k), tokFmt(k.TokSub))
		gk, _ := db.Children(k.ID, false)
		for i, g := range gk {
			if i >= 40 {
				fmt.Fprintf(&sb, "  - … %d more\n", len(gk)-i)
				break
			}
			fmt.Fprintf(&sb, "  - %s — %s (~%s tok)\n", titleOf(g), f.Ref(g), tokFmt(g.TokSub))
		}
	}
	return sb.String()
}

// chunk returns the text of whole blocks (or an oversize block split at line boundaries) starting at offset within budget tokens.
// It reports the offset to continue from and whether everything has been shown.
func chunk(blocks []blk, offset, budget int) (string, int, bool) {
	total := blocks[len(blocks)-1].end
	i := 0
	for i < len(blocks) && blocks[i].end <= offset {
		i++
	}
	var out []string
	used := 0
	end := offset
	for ; i < len(blocks); i++ {
		b := blocks[i]
		text, prefix := b.text, ""
		inside := offset > b.start && offset < b.end && len(out) == 0
		if inside {
			text = b.text[offset-b.start:]
			prefix = reopen(b.text)
		}
		cost := tokens(text) + tokens(prefix) + 1
		if used+cost <= budget {
			out = append(out, prefix+text)
			used += cost
			end = b.end + 2
			continue
		}
		if len(out) > 0 {
			break
		}
		// a single block over budget: split at line boundaries (reopening the fence on continuation)
		piece, consumed := splitBlock(text, prefix, budget)
		out = append(out, piece)
		base := b.start
		if inside {
			base = offset
		}
		return strings.Join(out, "\n\n"), base + consumed, false
	}
	return strings.Join(out, "\n\n"), min(end, total), end >= total
}

// reopen returns the prefix that restores context when continuing in the middle of a block.
func reopen(block string) string {
	lines := strings.SplitN(block, "\n", 3)
	switch {
	case strings.HasPrefix(block, "```"):
		return lines[0] + "\n"
	case strings.HasPrefix(block, "|") && len(lines) >= 2:
		return lines[0] + "\n" + lines[1] + "\n"
	}
	return ""
}

// splitBlock cuts text so that prefix+piece fits in budget tokens; it returns the piece and the bytes of text consumed.
func splitBlock(text, prefix string, budget int) (string, int) {
	isCode := strings.HasPrefix(prefix, "```") || strings.HasPrefix(text, "```")
	lines := strings.SplitAfter(text, "\n")
	var sb strings.Builder
	sb.WriteString(prefix)
	consumed := 0
	closing := ""
	if isCode {
		closing = "\n```"
	}
	for i, l := range lines {
		if isCode && i == len(lines)-1 && strings.HasPrefix(strings.TrimSpace(l), "```") { // the closing fence itself
			sb.WriteString(l)
			consumed += len(l)
			return strings.TrimRight(sb.String(), "\n"), consumed
		}
		if tokens(sb.String())+tokens(l)+tokens(closing) > budget && consumed > 0 {
			return strings.TrimRight(sb.String(), "\n") + closing, consumed
		}
		if tokens(sb.String())+tokens(l) > budget { // one line over budget: hard cut on a rune boundary
			room := max((budget-tokens(sb.String()))*4, 16)
			cut := min(room, len(l))
			for cut > 0 && l[cut]&0xC0 == 0x80 && cut < len(l) {
				cut--
			}
			sb.WriteString(l[:cut])
			consumed += cut
			return sb.String() + closing, consumed
		}
		sb.WriteString(l)
		consumed += len(l)
	}
	return strings.TrimRight(sb.String(), "\n"), consumed
}
