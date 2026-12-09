package index

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Node mirrors a row of the nodes table.
type Node struct {
	ID                      int64
	Doc, PagePath, Anchor   string
	Kind, APIKind           string
	Title, Number           string
	Breadcrumb              string
	Level                   int
	Parent                  int64
	Ord                     int64
	Markdown                string
	TokOwn, TokSub          int
	Signature, Brief        string
	Deprecated, IsIndexPage bool
}

// Ref returns the canonical ref without the source prefix.
func (n *Node) Ref() string {
	if n.Anchor == "" {
		return n.PagePath
	}
	return n.PagePath + "#" + n.Anchor
}

const nodeColsLite = `id,doc,page_path,anchor,kind,api_kind,title,number,breadcrumb,level,parent_id,ord,'',tokens_own,tokens_subtree,signature,brief,deprecated,is_index`
const nodeColsFull = `id,doc,page_path,anchor,kind,api_kind,title,number,breadcrumb,level,parent_id,ord,markdown,tokens_own,tokens_subtree,signature,brief,deprecated,is_index`

type scanner interface{ Scan(...any) error }

func scanNode(r scanner) (*Node, error) {
	n := &Node{}
	var parent sql.NullInt64
	var dep, idx int
	var kind, ak, num, sig, brief, crumb sql.NullString
	if err := r.Scan(&n.ID, &n.Doc, &n.PagePath, &n.Anchor, &kind, &ak, &n.Title, &num, &crumb, &n.Level, &parent, &n.Ord, &n.Markdown, &n.TokOwn, &n.TokSub, &sig, &brief, &dep, &idx); err != nil {
		return nil, err
	}
	n.Kind, n.APIKind, n.Number, n.Signature, n.Brief, n.Breadcrumb = kind.String, ak.String, num.String, sig.String, brief.String, crumb.String
	n.Parent, n.Deprecated, n.IsIndexPage = parent.Int64, dep != 0, idx != 0
	return n, nil
}

// DB is a read handle on one index file.
type DB struct {
	SQL  *sql.DB
	Path string

	once     sync.Once
	names    []string
	tri      map[string][]int32
	refCache sync.Map // node id -> bool (symbol name resolves uniquely to it)
}

var ErrNoNode = errors.New("no such node")

// OpenRead opens an index file read-only.
func OpenRead(path string) (*DB, error) {
	db, err := openDB(path, true, false)
	if err != nil {
		return nil, err
	}
	return &DB{SQL: db, Path: path}, nil
}

// FromSQL wraps an existing handle (the builder's own, for in-memory and building databases).
func FromSQL(db *sql.DB, path string) *DB { return &DB{SQL: db, Path: path} }

func (d *DB) Close() error { return d.SQL.Close() }

func (d *DB) Meta(k string) string {
	var v string
	d.SQL.QueryRow(`SELECT v FROM meta WHERE k=?`, k).Scan(&v)
	return v
}

func (d *DB) Node(id int64, full bool) (*Node, error) {
	cols := nodeColsLite
	if full {
		cols = nodeColsFull
	}
	n, err := scanNode(d.SQL.QueryRow(`SELECT `+cols+` FROM nodes WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return nil, ErrNoNode
	}
	return n, err
}

// NodeAt finds a node by page path and anchor (also anchor aliases); an empty or unknown anchor falls back per fallbackPage.
func (d *DB) NodeAt(page, anchor string, full bool) (*Node, error) {
	cols := nodeColsLite
	if full {
		cols = nodeColsFull
	}
	n, err := scanNode(d.SQL.QueryRow(`SELECT `+cols+` FROM nodes WHERE page_path=? AND anchor=?`, page, anchor))
	if err == nil {
		return n, nil
	}
	if anchor != "" {
		n, err = scanNode(d.SQL.QueryRow(`SELECT `+prefixCols(cols, "n")+` FROM anchor_alias a JOIN nodes n ON n.id=a.node_id WHERE a.page_path=? AND a.alias=?`, page, anchor))
		if err == nil {
			return n, nil
		}
	}
	if ea := EnumAnchor(anchor); ea != "" { // dangling enumerator anchors point into their enum's entry
		if n, err := scanNode(d.SQL.QueryRow(`SELECT `+cols+` FROM nodes WHERE page_path=? AND anchor=?`, page, ea)); err == nil {
			return n, nil
		}
	}
	return nil, ErrNoNode
}

var enumAnchorRe = regexp.MustCompile(`^(.*_1g)g([0-9a-f]{32})[0-9a-f]{32}$`)

// EnumAnchor maps a Doxygen enumerator anchor (…_1gg<enum><value>) to its enum's anchor (…_1g<enum>), or "".
func EnumAnchor(a string) string {
	if m := enumAnchorRe.FindStringSubmatch(a); m != nil {
		return m[1] + m[2]
	}
	return ""
}

func prefixCols(cols, p string) string {
	parts := strings.Split(cols, ",")
	for i, c := range parts {
		if c != "''" {
			parts[i] = p + "." + c
		}
	}
	return strings.Join(parts, ",")
}

// HasPage reports whether the page was indexed with status ok.
func (d *DB) HasPage(page string) bool {
	var n int
	d.SQL.QueryRow(`SELECT count(*) FROM pages WHERE path=? AND status='ok'`, page).Scan(&n)
	return n > 0
}

func (d *DB) query(q string, args ...any) ([]*Node, error) {
	rows, err := d.SQL.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (d *DB) Children(id int64, full bool) ([]*Node, error) {
	cols := nodeColsLite
	if full {
		cols = nodeColsFull
	}
	return d.query(`SELECT `+cols+` FROM nodes WHERE parent_id=? ORDER BY ord`, id)
}

// Descendants returns the subtree below n in document order (excluding n).
func (d *DB) Descendants(n *Node, full bool) ([]*Node, error) {
	cols := nodeColsLite
	if full {
		cols = nodeColsFull
	}
	rows, err := d.SQL.Query(`SELECT `+cols+` FROM nodes WHERE page_path=? AND ord>? ORDER BY ord`, n.PagePath, n.Ord)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Node
	for rows.Next() {
		c, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		if c.Level <= n.Level {
			break
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Siblings returns the previous and next node among nodes with the same parent (page nodes: previous/next page in the doc).
func (d *DB) Siblings(n *Node) (prev, next *Node) {
	if n.Parent != 0 {
		prev, _ = scanNode(d.SQL.QueryRow(`SELECT `+nodeColsLite+` FROM nodes WHERE parent_id=? AND ord<? ORDER BY ord DESC LIMIT 1`, n.Parent, n.Ord))
		next, _ = scanNode(d.SQL.QueryRow(`SELECT `+nodeColsLite+` FROM nodes WHERE parent_id=? AND ord>? ORDER BY ord LIMIT 1`, n.Parent, n.Ord))
		return
	}
	prev, _ = scanNode(d.SQL.QueryRow(`SELECT `+nodeColsLite+` FROM nodes WHERE doc=? AND parent_id=0 AND ord<? ORDER BY ord DESC LIMIT 1`, n.Doc, n.Ord))
	next, _ = scanNode(d.SQL.QueryRow(`SELECT `+nodeColsLite+` FROM nodes WHERE doc=? AND parent_id=0 AND ord>? ORDER BY ord LIMIT 1`, n.Doc, n.Ord))
	return
}

// DocPages returns the page nodes of a doc in order.
func (d *DB) DocPages(doc string) ([]*Node, error) {
	return d.query(`SELECT `+nodeColsLite+` FROM nodes WHERE doc=? AND parent_id=0 ORDER BY ord`, doc)
}

type DocInfo struct {
	ID, Title, Kind               string
	Pages, Nodes, Symbols, Tokens int
}

func (d *DB) Docs() ([]DocInfo, error) {
	rows, err := d.SQL.Query(`SELECT id,title,kind,pages,nodes,symbols,tokens FROM docs ORDER BY ord`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DocInfo
	for rows.Next() {
		var x DocInfo
		var p, n, s, t sql.NullInt64
		if err := rows.Scan(&x.ID, &x.Title, &x.Kind, &p, &n, &s, &t); err != nil {
			return nil, err
		}
		x.Pages, x.Nodes, x.Symbols, x.Tokens = int(p.Int64), int(n.Int64), int(s.Int64), int(t.Int64)
		out = append(out, x)
	}
	return out, rows.Err()
}

func (d *DB) HasDoc(id string) bool {
	var n int
	d.SQL.QueryRow(`SELECT count(*) FROM docs WHERE id=?`, id).Scan(&n)
	if n == 0 { // docs table is only filled at finalize; fall back to pages
		d.SQL.QueryRow(`SELECT count(*) FROM pages WHERE doc=?`, id).Scan(&n)
	}
	return n > 0
}

type Stats struct{ Docs, Pages, Sections, Symbols int }

func (d *DB) Stats() Stats {
	var s Stats
	d.SQL.QueryRow(`SELECT count(DISTINCT doc), count(*) FROM pages WHERE status='ok'`).Scan(&s.Docs, &s.Pages)
	d.SQL.QueryRow(`SELECT count(*) FROM nodes`).Scan(&s.Sections)
	d.SQL.QueryRow(`SELECT count(*) FROM symbols WHERE is_alias=0`).Scan(&s.Symbols)
	return s
}

// PageCounts returns indexed ok pages and error pages.
func (d *DB) PageCounts() (ok, bad int) {
	d.SQL.QueryRow(`SELECT coalesce(sum(status='ok'),0), coalesce(sum(status!='ok'),0) FROM pages`).Scan(&ok, &bad)
	return
}

// ---- symbols ----

type SymHit struct {
	Name, Kind string
	Alias      bool
	Node       *Node
}

type Lookup struct {
	Mode  string // exact | case-insensitive | prefix | fuzzy | none
	Hits  []SymHit
	Total int
}

type LookupOpts struct {
	Kind  string
	Docs  []string
	Limit int
}

func (o LookupOpts) where() (string, []any) {
	var w []string
	var a []any
	if o.Kind != "" {
		w = append(w, "s.api_kind=?")
		a = append(a, o.Kind)
	}
	if len(o.Docs) > 0 {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(o.Docs)), ",")
		w = append(w, "s.doc IN ("+ph+")")
		for _, d := range o.Docs {
			a = append(a, d)
		}
	}
	if len(w) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(w, " AND "), a
}

func (d *DB) symQuery(cond string, args []any, o LookupOpts) ([]SymHit, int, error) {
	w, wa := o.where()
	args = append(args, wa...)
	var total int
	d.SQL.QueryRow(`SELECT count(DISTINCT s.node_id) FROM symbols s WHERE `+cond+w, args...).Scan(&total)
	lim := o.Limit
	if lim <= 0 {
		lim = 20
	}
	rows, err := d.SQL.Query(`SELECT s.name, s.api_kind, s.is_alias, `+prefixCols(nodeColsLite, "n")+` FROM symbols s JOIN nodes n ON n.id=s.node_id WHERE `+cond+w+
		` GROUP BY s.node_id ORDER BY s.is_alias, n.ord LIMIT ?`, append(args, lim)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []SymHit
	for rows.Next() {
		var h SymHit
		var al int
		var ak sql.NullString
		n := &Node{}
		var parent sql.NullInt64
		var dep, idx int
		var kind, apik, num, sig, brief, crumb sql.NullString
		if err := rows.Scan(&h.Name, &ak, &al, &n.ID, &n.Doc, &n.PagePath, &n.Anchor, &kind, &apik, &n.Title, &num, &crumb, &n.Level, &parent, &n.Ord, &n.Markdown, &n.TokOwn, &n.TokSub, &sig, &brief, &dep, &idx); err != nil {
			return nil, 0, err
		}
		n.Kind, n.APIKind, n.Number, n.Signature, n.Brief, n.Breadcrumb = kind.String, apik.String, num.String, sig.String, brief.String, crumb.String
		n.Parent, n.Deprecated, n.IsIndexPage = parent.Int64, dep != 0, idx != 0
		h.Kind, h.Alias, h.Node = ak.String, al != 0, n
		out = append(out, h)
	}
	return out, total, rows.Err()
}

func normSymName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimPrefix(name, "api:")
	name = strings.TrimSuffix(name, "()")
	return name
}

// LookupSymbol resolves a symbol name: exact, case-insensitive, prefix, then fuzzy.
func (d *DB) LookupSymbol(name string, o LookupOpts) (Lookup, error) {
	name = normSymName(name)
	if name == "" {
		return Lookup{Mode: "none"}, nil
	}
	if p, ok := strings.CutSuffix(name, "*"); ok {
		return d.prefix(p, o)
	}
	for _, v := range symVariants(name) {
		if hits, tot, err := d.symQuery(`s.name=?`, []any{v}, o); err != nil {
			return Lookup{}, err
		} else if len(hits) > 0 {
			return Lookup{"exact", hits, tot}, nil
		}
	}
	for _, v := range symVariants(name) {
		if hits, tot, err := d.symQuery(`s.name_lower=?`, []any{strings.ToLower(v)}, o); err != nil {
			return Lookup{}, err
		} else if len(hits) > 0 {
			return Lookup{"case-insensitive", hits, tot}, nil
		}
	}
	if r, err := d.prefix(name, o); err != nil || len(r.Hits) > 0 {
		return r, err
	}
	return d.fuzzy(name, o)
}

// symVariants: Struct.member and Struct::member are interchangeable.
func symVariants(n string) []string {
	out := []string{n}
	if strings.Contains(n, "::") {
		out = append(out, strings.ReplaceAll(n, "::", "."))
	} else if strings.Count(n, ".") == 1 {
		out = append(out, strings.ReplaceAll(n, ".", "::"))
	}
	return out
}

func escLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (d *DB) prefix(p string, o LookupOpts) (Lookup, error) {
	hits, tot, err := d.symQuery(`s.name_lower LIKE ? ESCAPE '\'`, []any{escLike(strings.ToLower(p)) + "%"}, o)
	if err != nil || len(hits) == 0 {
		return Lookup{Mode: "none"}, err
	}
	sort.SliceStable(hits, func(i, j int) bool { return strings.ToLower(hits[i].Name) < strings.ToLower(hits[j].Name) })
	return Lookup{"prefix", hits, tot}, nil
}

func trigrams(s string) []string {
	s = "  " + strings.ToLower(s) + " "
	rs := []rune(s)
	var out []string
	seen := map[string]bool{}
	for i := 0; i+3 <= len(rs); i++ {
		t := string(rs[i : i+3])
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func (d *DB) loadNames() {
	d.once.Do(func() {
		rows, err := d.SQL.Query(`SELECT DISTINCT name_lower FROM symbols`)
		if err != nil {
			return
		}
		defer rows.Close()
		d.tri = map[string][]int32{}
		for rows.Next() {
			var n string
			rows.Scan(&n)
			id := int32(len(d.names))
			d.names = append(d.names, n)
			for _, t := range trigrams(n) {
				d.tri[t] = append(d.tri[t], id)
			}
		}
	})
}

// dl is the optimal-string-alignment (Damerau-Levenshtein) distance, early-exiting above max.
func dl(a, b string, max int) int {
	ra, rb := []rune(a), []rune(b)
	if abs(len(ra)-len(rb)) > max {
		return max + 1
	}
	prev2 := make([]int, len(rb)+1)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			c := 1
			if ra[i-1] == rb[j-1] {
				c = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+c)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				cur[j] = min(cur[j], prev2[j-2]+1)
			}
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return prev[len(rb)]
}

func abs(a int) int {
	if a < 0 {
		return -a
	}
	return a
}

func (d *DB) fuzzy(name string, o LookupOpts) (Lookup, error) {
	d.loadNames()
	q := strings.ToLower(name)
	qt := trigrams(q)
	shared := map[int32]int{}
	for _, t := range qt {
		for _, id := range d.tri[t] {
			shared[id]++
		}
	}
	type cand struct {
		name  string
		score float64
	}
	var cands []cand
	for id, sh := range shared {
		n := d.names[id]
		nt := len(trigrams(n))
		sim := float64(sh) / float64(len(qt)+nt-sh)
		ok := sim >= 0.4
		if !ok && len(q) <= 20 && len(n) <= 22 && dl(q, n, 2) <= 2 {
			ok, sim = true, 0.4+float64(3-dl(q, n, 2))/100
		}
		if ok {
			cands = append(cands, cand{n, sim})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].name < cands[j].name
	})
	var res Lookup
	res.Mode = "none"
	for _, c := range cands {
		if len(res.Hits) >= max(o.Limit, 5) || len(res.Hits) >= 8 {
			break
		}
		hits, _, err := d.symQuery(`s.name_lower=?`, []any{c.name}, LookupOpts{Kind: o.Kind, Docs: o.Docs, Limit: 3})
		if err != nil {
			return res, err
		}
		res.Hits = append(res.Hits, hits...)
	}
	if len(res.Hits) > 0 {
		res.Mode, res.Total = "fuzzy", len(res.Hits)
	}
	return res, nil
}

// Closest returns up to n symbol names or node titles similar to s (for "did you mean" errors).
func (d *DB) Closest(s string, n int) []string {
	r, err := d.LookupSymbol(s, LookupOpts{Limit: n})
	if err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, h := range r.Hits {
		if !seen[h.Name] {
			seen[h.Name] = true
			out = append(out, h.Name)
		}
		if len(out) >= n {
			break
		}
	}
	if len(out) < n { // fall back to titles by substring
		rows, err := d.SQL.Query(`SELECT title FROM nodes WHERE title LIKE ? ESCAPE '\' ORDER BY tokens_own LIMIT ?`, "%"+escLike(s)+"%", n)
		if err == nil {
			defer rows.Close()
			for rows.Next() && len(out) < n {
				var t string
				rows.Scan(&t)
				if !seen[t] {
					seen[t] = true
					out = append(out, t)
				}
			}
		}
	}
	return out
}

// PrimarySymbol returns the name used for compact refs when the node's title resolves uniquely to it.
func (d *DB) UniqueSymbol(n *Node) (string, bool) {
	if n.Kind != "api" || n.Title == "" {
		return "", false
	}
	if v, ok := d.refCache.Load(n.ID); ok {
		return n.Title, v.(bool)
	}
	var cnt int
	var id int64
	rows, err := d.SQL.Query(`SELECT DISTINCT node_id FROM symbols WHERE name=? LIMIT 2`, n.Title)
	ok := false
	if err == nil {
		for rows.Next() {
			rows.Scan(&id)
			cnt++
		}
		rows.Close()
		ok = cnt == 1 && id == n.ID
	}
	d.refCache.Store(n.ID, ok)
	return n.Title, ok
}

// Backlinks returns distinct nodes linking to id.
func (d *DB) Backlinks(id int64, limit int) ([]*Node, error) {
	return d.query(`SELECT `+prefixCols(nodeColsLite, "n")+` FROM nodes n WHERE n.id IN (SELECT DISTINCT from_node FROM links WHERE to_node=? AND from_node!=?) ORDER BY n.ord LIMIT ?`, id, id, limit)
}

type OutLink struct {
	Text, URL string
	To        *Node
}

// Outlinks returns outgoing links of a node, deduplicated by target.
func (d *DB) Outlinks(id int64) ([]OutLink, error) {
	rows, err := d.SQL.Query(`SELECT text, to_url, to_node FROM links WHERE from_node=? ORDER BY rowid`, id)
	if err != nil {
		return nil, err
	}
	type raw struct {
		text, url string
		to        sql.NullInt64
	}
	var rs []raw
	for rows.Next() {
		var r raw
		rows.Scan(&r.text, &r.url, &r.to)
		rs = append(rs, r)
	}
	rows.Close()
	seen := map[string]bool{}
	var out []OutLink
	for _, r := range rs {
		key := r.url
		if r.to.Valid {
			key = fmt.Sprint("n", r.to.Int64)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		l := OutLink{Text: r.text, URL: r.url}
		if r.to.Valid {
			l.To, _ = d.Node(r.to.Int64, false)
		}
		out = append(out, l)
	}
	return out, nil
}
