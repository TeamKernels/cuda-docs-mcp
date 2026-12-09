package index

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cuda-docs-mcp/internal/parse"
)

// InvEntry is one objects.inv row kept for symbol/alias resolution at finalize time.
type InvEntry struct{ Name, Role, Page, Anchor string }

// Parsed is one page ready for the writer.
type Parsed struct {
	Path          string
	Page          *parse.Page // nil when Status == "error"
	Raw           []byte      // remote sources only (stored gzip-compressed)
	ETag, LastMod string
	Status, Err   string
	Inv           []InvEntry
}

// DocOf returns the doc id of a page path ("_root" for pages directly in the base).
func DocOf(p string) string {
	if i := strings.Index(p, "/"); i > 0 {
		return p[:i]
	}
	return "_root"
}

// Builder writes pages into an index database. It is safe for concurrent use (on-demand reads add pages while a build runs).
type Builder struct {
	mu      sync.Mutex
	db      *sql.DB
	tx      *sql.Tx
	pending int
	Path    string
	st      map[string]*sql.Stmt
	invSeen map[string]bool
}

func NewBuilder(file string, wal bool) (*Builder, error) {
	db, err := openDB(file, false, wal)
	if err != nil {
		return nil, err
	}
	if file != ":memory:" {
		db.SetMaxOpenConns(2)
	}
	if err := initSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Builder{db: db, Path: file, st: map[string]*sql.Stmt{}, invSeen: map[string]bool{}}, nil
}

// DB exposes the underlying handle (used by Finalize and tests).
func (b *Builder) DB() *sql.DB { return b.db }

func (b *Builder) stmt(q string) (*sql.Stmt, error) {
	if s, ok := b.st[q]; ok {
		return s, nil
	}
	s, err := b.db.Prepare(q)
	if err != nil {
		return nil, err
	}
	b.st[q] = s
	return s, nil
}

func (b *Builder) ex(q string, args ...any) (sql.Result, error) {
	s, err := b.stmt(q)
	if err != nil {
		return nil, err
	}
	return b.tx.Stmt(s).Exec(args...)
}

func (b *Builder) begin() error {
	if b.tx == nil {
		tx, err := b.db.Begin()
		if err != nil {
			return err
		}
		b.tx = tx
	}
	return nil
}

// Flush commits the current batch.
func (b *Builder) Flush() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.flush()
}

func (b *Builder) flush() error {
	if b.tx == nil {
		return nil
	}
	err := b.tx.Commit()
	b.tx, b.pending = nil, 0
	return err
}

// HasPage reports whether path is stored with status ok.
func (b *Builder) HasPage(p string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	var n int
	b.db.QueryRow(`SELECT count(*) FROM pages WHERE path=? AND status='ok'`, p).Scan(&n)
	return n > 0
}

func gz(b []byte) []byte {
	var buf bytes.Buffer
	w, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

// Gunzip decompresses stored raw HTML.
func Gunzip(b []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// AddPage inserts (or replaces) one page with its nodes, FTS rows, symbols, aliases and links. flushNow commits immediately.
func (b *Builder) AddPage(p *Parsed, flushNow bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.begin(); err != nil {
		return err
	}
	doc := DocOf(p.Path)
	// replace an existing page (on-demand re-add, refresh)
	if err := b.deletePage(p.Path); err != nil {
		return err
	}
	title, family, isIdx, nav := "", "", 0, ""
	if p.Page != nil {
		title, family = p.Page.Title, p.Page.Family
		if p.Page.IsIndex {
			isIdx = 1
		}
		nav = strings.Join(p.Page.Nav, "\n")
	}
	var raw []byte
	if len(p.Raw) > 0 {
		raw = gz(p.Raw)
	}
	if _, err := b.ex(`INSERT OR REPLACE INTO pages(path,doc,title,family,is_index,etag,last_modified,fetched_at,raw_gz,status,nav,parser_version,err) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.Path, doc, title, family, isIdx, p.ETag, p.LastMod, time.Now().Unix(), raw, p.Status, nav, parse.ParserVersion, p.Err); err != nil {
		return err
	}
	for _, e := range p.Inv {
		if _, err := b.ex(`INSERT INTO inv(doc,name,role,page,anchor) VALUES(?,?,?,?,?)`, doc, e.Name, e.Role, e.Page, e.Anchor); err != nil {
			return err
		}
	}
	if p.Page != nil {
		if err := b.addNodes(p, doc, isIdx); err != nil {
			return fmt.Errorf("%s: %w", p.Path, err)
		}
	}
	if b.pending++; flushNow || b.pending >= 200 {
		return b.flush()
	}
	return nil
}

func (b *Builder) deletePage(p string) error {
	var n int
	b.tx.QueryRow(`SELECT count(*) FROM pages WHERE path=?`, p).Scan(&n)
	if n == 0 {
		return nil
	}
	for _, q := range []string{
		`DELETE FROM nodes_fts WHERE rowid IN (SELECT id FROM nodes WHERE page_path=?)`,
		`DELETE FROM symbols WHERE node_id IN (SELECT id FROM nodes WHERE page_path=?)`,
		`DELETE FROM links WHERE from_node IN (SELECT id FROM nodes WHERE page_path=?)`,
		`DELETE FROM anchor_alias WHERE page_path=?`,
		`DELETE FROM nodes WHERE page_path=?`,
		`DELETE FROM pages WHERE path=?`,
	} {
		if _, err := b.ex(q, p); err != nil {
			return err
		}
	}
	return nil
}

func (b *Builder) addNodes(p *Parsed, doc string, isIdx int) error {
	pg := p.Page
	ids := make([]int64, len(pg.Nodes))
	crumbs := make([]string, len(pg.Nodes))
	for i, n := range pg.Nodes {
		parent := int64(0)
		crumb := ""
		if n.Parent >= 0 {
			parent = ids[n.Parent]
			crumb = crumbs[n.Parent]
		}
		if n.Title != "" && !strings.HasSuffix(crumb, n.Title) {
			if crumb != "" {
				crumb += " › "
			}
			crumb += n.Title
		}
		crumbs[i] = crumb
		parentCrumb := ""
		if n.Parent >= 0 {
			parentCrumb = crumbs[n.Parent]
		}
		own := parentCrumb // breadcrumb of a node = its ancestors (without itself)
		dep := 0
		if n.Deprecated {
			dep = 1
		}
		res, err := b.ex(`INSERT INTO nodes(doc,page_path,anchor,kind,api_kind,title,number,breadcrumb,level,parent_id,ord,markdown,tokens_own,tokens_subtree,signature,brief,deprecated,is_index)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			doc, p.Path, n.Anchor, n.Kind, n.APIKind, n.Title, n.Number, own, n.Level, parent, i, n.Markdown, n.TokOwn, n.TokSub, n.Signature, n.Brief, dep, isIdx)
		if err != nil {
			return fmt.Errorf("node %q#%s: %w", n.Title, n.Anchor, err)
		}
		id, _ := res.LastInsertId()
		ids[i] = id
		if _, err := b.ex(`INSERT INTO nodes_fts(rowid,title,breadcrumb,idents,body) VALUES(?,?,?,?,?)`,
			id, strings.TrimSpace(n.Number+" "+n.Title), doc+" "+own, Idents(n.Title, n.Signature, n.Markdown), StripLinks(n.Markdown)); err != nil {
			return err
		}
		for _, a := range n.Aliases {
			if a == n.Anchor || a == "" {
				continue
			}
			if _, err := b.ex(`INSERT OR IGNORE INTO anchor_alias(page_path,alias,node_id) VALUES(?,?,?)`, p.Path, a, id); err != nil {
				return err
			}
		}
		seen := map[string]bool{}
		for _, s := range n.Syms {
			if seen[s.Name] {
				continue
			}
			seen[s.Name] = true
			if err := b.addSym(s.Name, s.Kind, id, doc, 0); err != nil {
				return err
			}
			if strings.Contains(s.Name, "::") { // Struct::member ↔ Struct.member
				if err := b.addSym(strings.ReplaceAll(s.Name, "::", "."), s.Kind, id, doc, 1); err != nil {
					return err
				}
			}
		}
		for _, l := range n.Links {
			page, frag := "", ""
			if l.Internal {
				page, frag, _ = strings.Cut(l.Target, "#")
			}
			if _, err := b.ex(`INSERT INTO links(from_node,to_node,to_url,text,to_page,to_frag) VALUES(?,NULL,?,?,?,?)`, ids[i], l.Target, l.Text, page, frag); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *Builder) addSym(name, kind string, node int64, doc string, alias int) error {
	_, err := b.ex(`INSERT INTO symbols(name,name_lower,node_id,api_kind,doc,is_alias) VALUES(?,?,?,?,?,?)`, name, strings.ToLower(name), node, kind, doc, alias)
	return err
}

// FinalizeInfo carries values stored in meta at the end of a build.
type FinalizeInfo struct{ Version, BuildID string }

// Finalize runs the post-processing passes (§7.7, §6.2, §7.4 inventory symbols, link resolution) and records meta.
func (b *Builder) Finalize(info FinalizeInfo) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.flush(); err != nil {
		return err
	}
	db := b.db
	run := func(q string, args ...any) error {
		if _, err := db.Exec(q, args...); err != nil {
			return fmt.Errorf("finalize: %w (%s)", err, q[:min(len(q), 60)])
		}
		return nil
	}
	// docs: titles/order from the landing page links, kinds from node mix
	if err := b.buildDocs(); err != nil {
		return err
	}
	// page order within docs and global node order
	if err := b.orderPages(); err != nil {
		return err
	}
	if err := run(`UPDATE nodes SET ord = (SELECT ord FROM pages WHERE path = nodes.page_path)*1000000 + ord`); err != nil {
		return err
	}
	if err := run(`UPDATE nodes SET breadcrumb = (SELECT title FROM docs WHERE docs.id = nodes.doc) || CASE WHEN breadcrumb='' THEN '' ELSE ' › ' || breadcrumb END`); err != nil {
		return err
	}
	if err := b.invSymbols(); err != nil {
		return err
	}
	// link resolution
	for _, q := range []string{
		`UPDATE links SET to_node=(SELECT id FROM nodes WHERE page_path=links.to_page AND anchor=links.to_frag) WHERE to_page!='' AND to_node IS NULL`,
		`UPDATE links SET to_node=(SELECT node_id FROM anchor_alias a WHERE a.page_path=links.to_page AND a.alias=links.to_frag) WHERE to_page!='' AND to_frag!='' AND to_node IS NULL`,
	} {
		if err := run(q); err != nil {
			return err
		}
	}
	if err := b.resolveEnumLinks(); err != nil {
		return err
	}
	if err := run(`UPDATE links SET to_node=(SELECT id FROM nodes WHERE page_path=links.to_page AND anchor='') WHERE to_page!='' AND to_node IS NULL AND EXISTS(SELECT 1 FROM pages WHERE path=links.to_page)`); err != nil {
		return err
	}
	if err := run(`UPDATE docs SET pages=(SELECT count(*) FROM pages WHERE pages.doc=docs.id AND status='ok'),
		nodes=(SELECT count(*) FROM nodes WHERE nodes.doc=docs.id),
		symbols=(SELECT count(*) FROM symbols WHERE symbols.doc=docs.id AND is_alias=0),
		tokens=(SELECT coalesce(sum(tokens_own),0) FROM nodes WHERE nodes.doc=docs.id)`); err != nil {
		return err
	}
	return b.setMeta(map[string]string{"version": info.Version, "build_id": info.BuildID, "built_at": strconv.FormatInt(time.Now().Unix(), 10),
		"schema_version": strconv.Itoa(SchemaVersion), "parser_version": strconv.Itoa(parse.ParserVersion), "complete": "1"})
}

func (b *Builder) setMeta(kv map[string]string) error {
	for k, v := range kv {
		if _, err := b.db.Exec(`INSERT OR REPLACE INTO meta(k,v) VALUES(?,?)`, k, v); err != nil {
			return err
		}
	}
	return nil
}

func (b *Builder) buildDocs() error {
	db := b.db
	rows, err := db.Query(`SELECT DISTINCT doc FROM pages`)
	if err != nil {
		return err
	}
	var docs []string
	for rows.Next() {
		var d string
		rows.Scan(&d)
		docs = append(docs, d)
	}
	rows.Close()
	// landing-page order/titles: first link per doc on the root index page
	titles, order := map[string]string{}, []string{}
	lr, err := db.Query(`SELECT l.to_page, l.text FROM links l JOIN nodes n ON n.id=l.from_node WHERE n.page_path='index.html' AND l.to_page LIKE '%/%' ORDER BY n.ord, l.rowid`)
	if err != nil {
		return err
	}
	for lr.Next() {
		var pg, text string
		lr.Scan(&pg, &text)
		d := DocOf(pg)
		if _, ok := titles[d]; !ok {
			if path.Base(pg) == "index.html" || titles[d] == "" {
				titles[d] = text
			}
			order = append(order, d)
		} else if path.Base(pg) == "index.html" && path.Dir(pg) == d {
			titles[d] = text
		}
	}
	lr.Close()
	have := map[string]bool{}
	for _, d := range docs {
		have[d] = true
	}
	var ordered []string
	seen := map[string]bool{}
	for _, d := range order {
		if have[d] && !seen[d] {
			ordered = append(ordered, d)
			seen[d] = true
		}
	}
	rest := []string{}
	for _, d := range docs {
		if !seen[d] {
			rest = append(rest, d)
		}
	}
	sort.Strings(rest)
	ordered = append(ordered, rest...)
	for i, d := range ordered {
		t := titles[d]
		if t == "" {
			var pt string
			db.QueryRow(`SELECT title FROM nodes WHERE page_path=? AND anchor=''`, d+"/index.html").Scan(&pt)
			t = strings.TrimSpace(pt)
		}
		if d == "_root" {
			t = "CUDA Toolkit Documentation"
		}
		if t == "" {
			t = d
		}
		var apiN, total int
		db.QueryRow(`SELECT count(*), coalesce(sum(kind='api'),0) FROM nodes WHERE doc=?`, d).Scan(&total, &apiN)
		kind := "guide"
		if total > 0 && apiN*2 > total {
			kind = "api-reference"
		}
		if _, err := db.Exec(`INSERT OR REPLACE INTO docs(id,title,kind,ord) VALUES(?,?,?,?)`, d, t, kind, i); err != nil {
			return err
		}
	}
	return nil
}

func (b *Builder) orderPages() error {
	db := b.db
	rows, err := db.Query(`SELECT id FROM docs ORDER BY ord`)
	if err != nil {
		return err
	}
	var docs []string
	for rows.Next() {
		var d string
		rows.Scan(&d)
		docs = append(docs, d)
	}
	rows.Close()
	rank := 0
	for _, d := range docs {
		pr, err := db.Query(`SELECT path FROM pages WHERE doc=? ORDER BY path`, d)
		if err != nil {
			return err
		}
		var paths []string
		for pr.Next() {
			var p string
			pr.Scan(&p)
			paths = append(paths, p)
		}
		pr.Close()
		pos := map[string]int{}
		for _, nav := range []string{d + "/index.html", d + "/contents.html", "index.html"} {
			var s string
			db.QueryRow(`SELECT nav FROM pages WHERE path=?`, nav).Scan(&s)
			for _, p := range strings.Split(s, "\n") {
				if _, ok := pos[p]; !ok && p != "" {
					pos[p] = len(pos)
				}
			}
		}
		idx := d + "/index.html"
		sort.SliceStable(paths, func(i, j int) bool {
			pi, oki := pos[paths[i]]
			pj, okj := pos[paths[j]]
			switch {
			case paths[i] == idx:
				return paths[j] != idx
			case paths[j] == idx:
				return false
			case oki && okj:
				return pi < pj
			case oki != okj:
				return oki
			}
			return paths[i] < paths[j]
		})
		for _, p := range paths {
			rank++
			if _, err := db.Exec(`UPDATE pages SET ord=? WHERE path=?`, rank, p); err != nil {
				return err
			}
		}
	}
	return nil
}

// invSymbols turns objects.inv c:/cpp: entries into symbols and std:label entries into anchor aliases (§7.4).
func (b *Builder) invSymbols() error {
	db := b.db
	rows, err := db.Query(`SELECT doc,name,role,page,anchor FROM inv`)
	if err != nil {
		return err
	}
	type ent struct{ doc, name, role, page, anchor string }
	var ents []ent
	for rows.Next() {
		var e ent
		rows.Scan(&e.doc, &e.name, &e.role, &e.page, &e.anchor)
		ents = append(ents, e)
	}
	rows.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	find := func(page, anchor string) (int64, string) {
		var id int64
		var k string
		if tx.QueryRow(`SELECT id, api_kind FROM nodes WHERE page_path=? AND anchor=?`, page, anchor).Scan(&id, &k) == nil {
			return id, k
		}
		if tx.QueryRow(`SELECT n.id, n.api_kind FROM anchor_alias a JOIN nodes n ON n.id=a.node_id WHERE a.page_path=? AND a.alias=?`, page, anchor).Scan(&id, &k) == nil {
			return id, k
		}
		return 0, ""
	}
	for _, e := range ents {
		domain, role, _ := strings.Cut(e.role, ":")
		switch {
		case (domain == "c" || domain == "cpp") && role != "functionParam" && role != "templateParam" && role != "":
			if e.anchor == "" {
				continue
			}
			id, k := find(e.page, e.anchor)
			if id == 0 {
				continue
			}
			var n int
			tx.QueryRow(`SELECT count(*) FROM symbols WHERE node_id=? AND name=?`, id, e.name).Scan(&n)
			if n > 0 {
				continue
			}
			kind := k
			if kind == "" {
				kind = map[string]string{"function": "function", "type": "typedef", "enum": "enum", "enumerator": "enumerator", "macro": "macro", "var": "variable", "member": "member", "struct": "struct", "class": "struct"}[role]
			}
			tx.Exec(`INSERT INTO symbols(name,name_lower,node_id,api_kind,doc,is_alias) VALUES(?,?,?,?,?,0)`, e.name, strings.ToLower(e.name), id, kind, e.doc)
		case domain == "std" && role == "label" && e.anchor != "":
			if id, _ := find(e.page, e.anchor); id != 0 && e.name != e.anchor {
				tx.Exec(`INSERT OR IGNORE INTO anchor_alias(page_path,alias,node_id) VALUES(?,?,?)`, e.page, e.name, id)
			}
		}
	}
	return tx.Commit()
}

// Close flushes and closes the builder; when keepWAL is false the WAL is checkpointed into the main file first.
func (b *Builder) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.flush()
	for _, s := range b.st {
		s.Close()
	}
	b.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	b.db.Exec(`PRAGMA journal_mode=DELETE`)
	return b.db.Close()
}

// resolveEnumLinks points dangling enumerator anchors at their enum node.
func (b *Builder) resolveEnumLinks() error {
	rows, err := b.db.Query(`SELECT DISTINCT to_page, to_frag FROM links WHERE to_node IS NULL AND to_frag LIKE '%\_1gg%' ESCAPE '\'`)
	if err != nil {
		return err
	}
	type pf struct{ p, f string }
	var todo []pf
	for rows.Next() {
		var x pf
		rows.Scan(&x.p, &x.f)
		todo = append(todo, x)
	}
	rows.Close()
	for _, x := range todo {
		ea := EnumAnchor(x.f)
		if ea == "" {
			continue
		}
		if _, err := b.db.Exec(`UPDATE links SET to_node=(SELECT id FROM nodes WHERE page_path=?1 AND anchor=?2) WHERE to_page=?1 AND to_frag=?3 AND to_node IS NULL`, x.p, ea, x.f); err != nil {
			return err
		}
	}
	return nil
}
