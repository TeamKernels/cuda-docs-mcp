// Package refs parses, resolves and formats node references (spec §6.3).
package refs

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"

	"cuda-docs-mcp/internal/index"
)

// Result is a resolved reference. Call Release when done with DB.
type Result struct {
	Src     *index.Source
	DB      *index.DB
	Release func()
	Nodes   []*index.Node // several for api: names that map to multiple nodes
	Mode    string        // exact | case-insensitive for api: lookups
}

var officialRe = regexp.MustCompile(`^https?://docs\.nvidia\.com/cuda/(?:archive/(\d+\.\d+(?:\.\d+)?)/)?(.*)$`)

// Resolve resolves ref against the configured sources. sourceArg is the tool's `source` argument ("" = default).
func Resolve(ctx context.Context, m *index.Manager, ref, sourceArg string) (*Result, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("empty ref")
	}
	var src *index.Source
	rest := ref
	if i := strings.Index(ref, ":"); i > 0 {
		if s, err := m.Get(ref[:i]); err == nil && !strings.HasPrefix(ref[i:], "://") {
			src, rest = s, ref[i+1:]
		}
	}
	// URLs map onto a source by version or base path
	if strings.HasPrefix(rest, "http://") || strings.HasPrefix(rest, "https://") || strings.HasPrefix(rest, "file://") {
		s, p, err := mapURL(m, rest)
		if err != nil {
			return nil, err
		}
		src, rest = s, p
	}
	if src == nil {
		if sourceArg == "all" {
			sourceArg = ""
		}
		var err error
		if src, err = m.Get(sourceArg); err != nil {
			return nil, err
		}
	}
	db, release, err := src.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	res := &Result{Src: src, DB: db, Release: release}
	fail := func(e error) (*Result, error) { release(); return nil, e }

	switch {
	case strings.HasPrefix(rest, "api:"):
		name := strings.TrimPrefix(rest, "api:")
		lr, err := db.LookupSymbol(name, index.LookupOpts{Limit: 50})
		if err != nil {
			return fail(err)
		}
		if lr.Mode != "exact" && lr.Mode != "case-insensitive" {
			return fail(notFound(db, ref, name))
		}
		seen := map[int64]bool{}
		for _, h := range lr.Hits {
			if !seen[h.Node.ID] {
				seen[h.Node.ID] = true
				res.Nodes = append(res.Nodes, h.Node)
			}
		}
		res.Mode = lr.Mode
		return res, nil
	case !strings.Contains(rest, "/") && strings.Contains(rest, "#") && !isPageFile(strings.SplitN(rest, "#", 2)[0]):
		doc, anchor, _ := strings.Cut(rest, "#")
		if n := docAnchor(db, doc, anchor); n != nil {
			res.Nodes = []*index.Node{n}
			return res, nil
		}
		return fail(notFound(db, ref, anchor))
	}
	// relative path / canonical page path
	pagePath, anchor, _ := strings.Cut(rest, "#")
	pagePath = strings.TrimPrefix(strings.TrimPrefix(pagePath, "./"), "/")
	if pagePath == "" || strings.HasSuffix(pagePath, "/") {
		pagePath += "index.html"
	}
	if !isPageFile(pagePath) { // maybe a bare doc id ("cuda-runtime-api")
		if db.HasDoc(pagePath) {
			pagePath += "/index.html"
		}
	}
	pagePath = path.Clean(pagePath)
	if strings.HasPrefix(pagePath, "../") || pagePath == ".." {
		return fail(fmt.Errorf("ref %q escapes the source base", ref))
	}
	anchor, _ = url.PathUnescape(anchor)
	get := func() *index.Node {
		n, err := db.NodeAt(pagePath, anchor, false)
		if err != nil {
			return nil
		}
		return n
	}
	n := get()
	if n == nil && !db.HasPage(pagePath) {
		if err := src.EnsurePage(ctx, pagePath); err == nil {
			n = get()
		}
	}
	if n == nil {
		if anchor != "" && db.HasPage(pagePath) {
			return fail(notFound(db, ref, anchor))
		}
		return fail(notFound(db, ref, strings.TrimSuffix(path.Base(pagePath), ".html")))
	}
	res.Nodes = []*index.Node{n}
	return res, nil
}

func isPageFile(p string) bool {
	l := strings.ToLower(p)
	return strings.HasSuffix(l, ".html") || strings.HasSuffix(l, ".htm")
}

func docAnchor(db *index.DB, doc, anchor string) *index.Node {
	row := db.SQL.QueryRow(`SELECT id FROM nodes WHERE doc=? AND anchor=? ORDER BY ord LIMIT 1`, doc, anchor)
	var id int64
	if row.Scan(&id) != nil {
		if db.SQL.QueryRow(`SELECT a.node_id FROM anchor_alias a JOIN pages p ON p.path=a.page_path WHERE p.doc=? AND a.alias=? LIMIT 1`, doc, anchor).Scan(&id) != nil {
			return nil
		}
	}
	n, _ := db.Node(id, false)
	return n
}

func notFound(db *index.DB, ref, term string) error {
	msg := fmt.Sprintf("No node matches ref %q.", ref)
	if c := db.Closest(term, 5); len(c) > 0 {
		msg += " Closest matches: " + strings.Join(c, ", ") + "."
	}
	return errors.New(msg)
}

// mapURL maps a docs URL or file:// path onto a configured source and a base-relative path.
func mapURL(m *index.Manager, raw string) (*index.Source, string, error) {
	if mm := officialRe.FindStringSubmatch(raw); mm != nil {
		ver, rest := mm[1], mm[2]
		if ver != "" {
			for _, s := range m.Sources {
				v := s.VersionString()
				if v == ver || strings.HasPrefix(v, ver+".") || strings.HasPrefix(ver, v+".") && !strings.Contains(v, "?") {
					return s, rest, nil
				}
			}
		} else {
			for _, s := range m.Sources {
				if s.Latest {
					return s, rest, nil
				}
			}
		}
		// fall through to base-path match
	}
	for _, s := range m.Sources {
		b := s.Loc.URL
		if b != "" && (strings.HasPrefix(raw, b) || strings.HasPrefix(raw, "http://"+strings.TrimPrefix(b, "https://"))) {
			return s, raw[len(b):], nil
		}
		if s.Loc.Path != "" && strings.HasPrefix(raw, "file://") {
			if u, err := url.Parse(raw); err == nil && strings.HasPrefix(u.Path, strings.TrimSuffix(s.Loc.Path, "/")+"/") {
				return s, strings.TrimPrefix(u.Path, strings.TrimSuffix(s.Loc.Path, "/")+"/"), nil
			}
		}
	}
	if mm := officialRe.FindStringSubmatch(raw); mm != nil {
		if s, err := m.Get(""); err == nil {
			return s, mm[2], nil // last resort: default source
		}
	}
	return nil, "", fmt.Errorf("URL %q does not belong to any configured source (%s)", raw, strings.Join(m.Names(), ", "))
}

// Fmt formats compact refs for output.
type Fmt struct {
	Source     string
	ShowSource bool
	DB         *index.DB
}

// NewFmt decides whether refs carry a source prefix: omitted for the default source when it is the only one.
func NewFmt(m *index.Manager, s *index.Source, db *index.DB) Fmt {
	return Fmt{Source: s.Name, ShowSource: !(len(m.Sources) == 1 && s.Name == m.Default), DB: db}
}

// Ref returns the compact ref of a node: api:<name> when the symbol resolves uniquely, else canonical.
func (f Fmt) Ref(n *index.Node) string {
	r := n.Ref()
	if name, ok := f.DB.UniqueSymbol(n); ok {
		r = "api:" + name
	}
	if f.ShowSource {
		return f.Source + ":" + r
	}
	return r
}

// Canonical returns <source>:<page>[#anchor].
func (f Fmt) Canonical(n *index.Node) string { return f.Source + ":" + n.Ref() }

var linkRe = regexp.MustCompile(`\[([^\]]*)\]\(@([^)\s]*)\)`)

// Rewrite turns stored [text](@page#frag) links into compact refs, plain text (self-links, unresolved, links:"none").
func (f Fmt) Rewrite(md string, cur *index.Node, links string) string {
	if !strings.Contains(md, "](@") {
		return md
	}
	cache := map[string]string{}
	return linkRe.ReplaceAllStringFunc(md, func(m string) string {
		sm := linkRe.FindStringSubmatch(m)
		text, target := sm[1], sm[2]
		if links == "none" {
			return text
		}
		dest, ok := cache[target]
		if !ok {
			page, frag, _ := strings.Cut(target, "#")
			n, err := f.DB.NodeAt(page, frag, false)
			if err != nil && frag != "" {
				n, err = f.DB.NodeAt(page, "", false)
			}
			switch {
			case err != nil:
				dest = "\x00"
			case cur != nil && n.ID == cur.ID:
				dest = "\x01"
			default:
				dest = f.Ref(n)
			}
			cache[target] = dest
		}
		if dest == "\x00" || dest == "\x01" || text == dest || text == target {
			return text
		}
		return "[" + text + "](" + dest + ")"
	})
}

// Crumb truncates a breadcrumb in the middle to max chars (§9.2).
func Crumb(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	keep := (max - 1) / 2
	return string(r[:keep]) + "…" + string(r[len(r)-(max-1-keep):])
}
