package index

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// SearchOpts configures Search.
type SearchOpts struct {
	Query             string
	Docs              []string
	Kind              string // any|section|api
	Limit, Offset     int
	IncludeDeprecated bool
}

type Hit struct {
	Node    *Node
	Score   float64
	Snippet string
}

type SearchResult struct {
	Hits    []Hit
	Total   int  // candidates after filtering (capped)
	AnyMode bool // AND returned nothing; results match any term
}

type qterm struct {
	text   string
	phrase bool
	prefix bool
}

// parseQuery splits a user query into quoted phrases and bare words. Nothing here can produce FTS syntax.
func parseQuery(q string) []qterm {
	var out []qterm
	rs := []rune(q)
	for i := 0; i < len(rs); {
		switch {
		case unicode.IsSpace(rs[i]):
			i++
		case rs[i] == '"':
			j := i + 1
			for j < len(rs) && rs[j] != '"' {
				j++
			}
			if p := strings.TrimSpace(string(rs[i+1 : j])); p != "" {
				out = append(out, qterm{text: p, phrase: true})
			}
			i = j + 1
		default:
			j := i
			for j < len(rs) && !unicode.IsSpace(rs[j]) && rs[j] != '"' {
				j++
			}
			w := string(rs[i:j])
			i = j
			t := qterm{text: w}
			if strings.HasSuffix(w, "*") && len(w) > 1 {
				t.prefix, t.text = true, strings.TrimRight(w, "*")
			}
			out = append(out, t)
		}
	}
	return out
}

func ftsQuote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// hasWordChar reports whether s tokenizes to at least one FTS token.
func hasWordChar(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			return true
		}
	}
	return false
}

var camelRe = regexp.MustCompile(`[a-z][A-Z]|_|\.|::`)

// termExpr builds the FTS expression for one term; identifier-like words are expanded with the §8.2 forms.
func termExpr(t qterm) string {
	if !hasWordChar(t.text) {
		return ""
	}
	if t.phrase {
		return ftsQuote(t.text)
	}
	if t.prefix {
		return ftsQuote(t.text) + "*"
	}
	if camelRe.MatchString(t.text) && identTokRe.FindString(t.text) == t.text {
		a, j, sp := IdentForms(t.text)
		parts := []string{ftsQuote(a)}
		if j != a {
			parts = append(parts, ftsQuote(j))
		}
		if sp != "" && strings.Contains(sp, " ") {
			parts = append(parts, ftsQuote(sp))
		}
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	return ftsQuote(t.text)
}

func buildMatch(terms []qterm, op string) string {
	var ex []string
	for _, t := range terms {
		if e := termExpr(t); e != "" {
			ex = append(ex, e)
		}
	}
	return strings.Join(ex, " "+op+" ")
}

const candidateCap = 400

// Search runs a BM25 search with the §8.3 ranking multipliers.
func (d *DB) Search(o SearchOpts) (SearchResult, error) {
	terms := parseQuery(o.Query)
	match := buildMatch(terms, "AND")
	if match == "" {
		return SearchResult{}, fmt.Errorf("empty query: use words, identifiers or \"quoted phrases\"")
	}
	res := SearchResult{}
	cands, err := d.ftsCandidates(match)
	if err != nil {
		return res, err
	}
	if len(cands) == 0 && len(terms) > 1 {
		if cands, err = d.ftsCandidates(buildMatch(terms, "OR")); err != nil {
			return res, err
		}
		res.AnyMode = len(cands) > 0
	}
	// exact symbol-name matches are always candidates
	q := strings.TrimSpace(o.Query)
	symNodes := map[int64]bool{}
	if !strings.ContainsAny(q, " \t\"") {
		if lr, _, err := d.symQuery(`s.name=?`, []any{normSymName(q)}, LookupOpts{Limit: 20}); err == nil {
			for _, h := range lr {
				symNodes[h.Node.ID] = true
			}
		}
	}
	scores := map[int64]float64{}
	best := 0.0
	for _, c := range cands {
		scores[c.id] = c.score
		best = max(best, c.score)
	}
	for id := range symNodes {
		if _, ok := scores[id]; !ok {
			scores[id] = max(best, 1)
		}
	}
	ids := make([]int64, 0, len(scores))
	for id := range scores {
		ids = append(ids, id)
	}
	nodes, err := d.nodesByIDs(ids)
	if err != nil {
		return res, err
	}
	docSet := map[string]bool{}
	for _, x := range o.Docs {
		docSet[x] = true
	}
	var hits []Hit
	var qwords []string
	for _, t := range terms {
		qwords = append(qwords, t.text)
	}
	qc := compact(strings.Join(qwords, ""))
	for _, n := range nodes {
		if len(docSet) > 0 && !docSet[n.Doc] || o.Kind == "api" && n.Kind != "api" || o.Kind == "section" && n.Kind == "api" || !o.IncludeDeprecated && n.Deprecated {
			continue
		}
		s := scores[n.ID]
		if symNodes[n.ID] {
			s *= 3.0
		}
		if strings.EqualFold(strings.TrimSpace(n.Title), q) {
			s *= 1.5
		}
		if len(qc) >= 6 && strings.Contains(compact(n.Title), qc) {
			// "memcpy async" finds cudaMemcpyAsync: the query's letters appear inside the title
			if n.Kind == "api" && !strings.ContainsAny(n.Title, " ") {
				s *= 3.5
			} else {
				s *= 2.0
			}
		}
		if n.IsIndexPage {
			s *= 0.2
		}
		if n.Deprecated {
			s *= 0.7
		}
		if n.Kind == "page" && n.TokSub > n.TokOwn {
			s *= 0.85
		}
		hits = append(hits, Hit{Node: n, Score: s})
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Node.Ord < hits[j].Node.Ord
	})
	res.Total = len(hits)
	lo := min(max(o.Offset, 0), len(hits))
	hi := len(hits)
	if o.Limit > 0 {
		hi = min(lo+o.Limit, len(hits))
	}
	res.Hits = hits[lo:hi]
	// snippets need the markdown of the shown hits only
	words := snippetWords(terms)
	for i := range res.Hits {
		var md string
		d.SQL.QueryRow(`SELECT markdown FROM nodes WHERE id=?`, res.Hits[i].Node.ID).Scan(&md)
		res.Hits[i].Snippet = Snippet(md, words, 160)
	}
	return res, nil
}

type cand struct {
	id    int64
	score float64
}

func (d *DB) ftsCandidates(match string) ([]cand, error) {
	rows, err := d.SQL.Query(`SELECT rowid, bm25(nodes_fts, 10.0, 3.0, 6.0, 1.0) FROM nodes_fts WHERE nodes_fts MATCH ? ORDER BY 2 LIMIT ?`, match, candidateCap)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	defer rows.Close()
	var out []cand
	for rows.Next() {
		var c cand
		var s float64
		if err := rows.Scan(&c.id, &s); err != nil {
			return nil, err
		}
		c.score = -s // bm25() is lower-is-better and negative
		out = append(out, c)
	}
	return out, rows.Err()
}

func (d *DB) nodesByIDs(ids []int64) ([]*Node, error) {
	var out []*Node
	for i := 0; i < len(ids); i += 400 {
		chunk := ids[i:min(i+400, len(ids))]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for j, id := range chunk {
			args[j] = id
		}
		ns, err := d.query(`SELECT `+nodeColsLite+` FROM nodes WHERE id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		out = append(out, ns...)
	}
	return out, nil
}

func snippetWords(terms []qterm) []string {
	var w []string
	for _, t := range terms {
		for _, f := range strings.FieldsFunc(strings.ToLower(t.text), func(r rune) bool { return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') }) {
			if len(f) >= 2 {
				w = append(w, f)
			}
		}
	}
	return w
}

// Snippet returns about width chars of body text around the first match, with "…" at cut boundaries.
func Snippet(md string, words []string, width int) string {
	text := StripLinks(fenceRe.ReplaceAllString(md, " "))
	text = strings.Join(strings.Fields(strings.NewReplacer("`", "", "**", "", "> ", "").Replace(text)), " ")
	if text == "" {
		return ""
	}
	low := strings.ToLower(text)
	pos := -1
	for _, w := range words {
		if i := strings.Index(low, w); i >= 0 && (pos < 0 || i < pos) {
			pos = i
		}
	}
	if pos < 0 {
		pos = 0
	}
	start := max(pos-width/4, 0)
	end := min(start+width, len(text))
	for start > 0 && start < len(text) && text[start]&0xC0 == 0x80 {
		start--
	}
	for end < len(text) && text[end]&0xC0 == 0x80 {
		end++
	}
	s := text[start:end]
	if start > 0 {
		if i := strings.Index(s, " "); i >= 0 && i < 30 {
			s = s[i+1:]
		}
		s = "…" + s
	}
	if end < len(text) {
		if i := strings.LastIndex(s, " "); i > len(s)-30 && i > 0 {
			s = s[:i]
		}
		s += "…"
	}
	return s
}

// compact lowercases s and keeps only letters and digits.
func compact(s string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}
