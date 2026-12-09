package tools

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"cuda-docs-mcp/internal/index"
	"cuda-docs-mcp/internal/refs"
)

type compareIn struct {
	FromSource string `json:"from_source" jsonschema:"source to compare from (older)"`
	ToSource   string `json:"to_source" jsonschema:"source to compare to (newer)"`
	Target     string `json:"target,omitempty" jsonschema:"a ref, api:<name> or a bare symbol name; omit for api_changes (then doc is required)"`
	Doc        string `json:"doc,omitempty" jsonschema:"doc id for api_changes"`
	Mode       string `json:"mode,omitempty" jsonschema:"auto | diff | api_changes (default auto)"`
	MaxTokens  int    `json:"max_tokens,omitempty" jsonschema:"output budget (default 6000, max 20000)"`
}

// docAliases are doc ids that name the same guide in different CUDA versions (§9.11).
var docAliases = [][]string{{"cuda-c-programming-guide", "cuda-programming-guide"}}

func aliasFamily(doc string) []string {
	for _, fam := range docAliases {
		for _, d := range fam {
			if d == doc {
				return fam
			}
		}
	}
	return []string{doc}
}

var numPrefixRe = regexp.MustCompile(`^[\d.]+\s*`)

func normTitle(s string) string {
	return strings.ToLower(numPrefixRe.ReplaceAllString(strings.TrimSpace(s), ""))
}

func compare(ctx context.Context, e *Env, in compareIn) (string, error) {
	if in.FromSource == "" || in.ToSource == "" {
		return "", fmt.Errorf("from_source and to_source are required; configured sources: %s", strings.Join(e.M.Names(), ", "))
	}
	from, err := e.M.Get(in.FromSource)
	if err != nil {
		return "", err
	}
	to, err := e.M.Get(in.ToSource)
	if err != nil {
		return "", err
	}
	if from == to {
		return "", fmt.Errorf("from_source and to_source are the same source (%s)", from.Name)
	}
	mode := in.Mode
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" && mode != "diff" && mode != "api_changes" {
		return "", fmt.Errorf("mode must be auto, diff or api_changes (got %q)", in.Mode)
	}
	if mode == "auto" {
		mode = "diff"
		if in.Target == "" {
			mode = "api_changes"
		}
	}
	maxTok := clamp(in.MaxTokens, 6000, 200, 20000)
	fdb, frel, err := from.Acquire(ctx)
	if err != nil {
		return "", err
	}
	defer frel()
	tdb, trel, err := to.Acquire(ctx)
	if err != nil {
		return "", err
	}
	defer trel()
	if mode == "api_changes" {
		if in.Doc == "" {
			return "", fmt.Errorf("api_changes needs doc (a doc id, see list_docs)")
		}
		return apiChanges(e, from, to, fdb, tdb, in.Doc, maxTok)
	}
	if in.Target == "" {
		return "", fmt.Errorf("diff needs target (a ref, api:<name> or symbol name)")
	}
	return diffTarget(ctx, e, from, to, fdb, tdb, in.Target, maxTok)
}

func firstNode(ctx context.Context, e *Env, src *index.Source, target string) (*index.Node, error) {
	try := []string{target}
	if !strings.ContainsAny(target, "/#") && !strings.HasPrefix(target, "api:") && !strings.Contains(target, ":api:") {
		try = append(try, "api:"+target)
	}
	var first error
	for _, t := range try {
		res, err := refs.Resolve(ctx, e.M, t, src.Name)
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		n, err := res.DB.Node(res.Nodes[0].ID, true)
		res.Release()
		return n, err
	}
	return nil, first
}

// counterpart finds the node in db matching a, per §9.11 in order.
func counterpart(db *index.DB, a *index.Node) (*index.Node, string) {
	if a.Kind == "api" {
		if lr, err := db.LookupSymbol(a.Title, index.LookupOpts{Limit: 20}); err == nil && (lr.Mode == "exact" || lr.Mode == "case-insensitive") {
			for _, h := range lr.Hits {
				if h.Node.APIKind == a.APIKind {
					return full(db, h.Node), "same symbol name"
				}
			}
			return full(db, lr.Hits[0].Node), "same symbol name"
		}
	}
	if n, err := db.NodeAt(a.PagePath, a.Anchor, true); err == nil {
		return n, "same page#anchor"
	}
	want := normTitle(a.Breadcrumb + " › " + a.Title)
	fam := aliasFamily(a.Doc)
	var best *index.Node
	bestSim := 0.0
	for _, d := range fam {
		rows, err := db.SQL.Query(`SELECT id, breadcrumb, title FROM nodes WHERE doc=?`, d)
		if err != nil {
			continue
		}
		type cand struct {
			id           int64
			crumb, title string
		}
		var cs []cand
		for rows.Next() {
			var c cand
			rows.Scan(&c.id, &c.crumb, &c.title)
			cs = append(cs, c)
		}
		rows.Close()
		for _, c := range cs {
			if d == a.Doc && normTitle(c.crumb+" › "+c.title) == want {
				n, _ := db.Node(c.id, true)
				return n, "same breadcrumb and title"
			}
		}
		for _, c := range cs {
			if sim := similarity(normTitle(a.Title), normTitle(c.title)); sim > bestSim {
				bestSim = sim
				if n, err := db.Node(c.id, true); err == nil {
					best = n
				}
			}
		}
	}
	if best != nil && bestSim >= 0.6 {
		return best, fmt.Sprintf("title similarity %.2f", bestSim)
	}
	return nil, ""
}

func full(db *index.DB, n *index.Node) *index.Node {
	if x, err := db.Node(n.ID, true); err == nil {
		return x
	}
	return n
}

// similarity is the Dice coefficient over character bigrams.
func similarity(a, b string) float64 {
	if a == b {
		return 1
	}
	ba, bb := bigrams(a), bigrams(b)
	if len(ba) == 0 || len(bb) == 0 {
		return 0
	}
	shared := 0
	for k, n := range ba {
		if m := bb[k]; m > 0 {
			shared += min(n, m)
		}
	}
	return 2 * float64(shared) / float64(len(ba)+len(bb))
}

func bigrams(s string) map[string]int {
	r := []rune(s)
	m := map[string]int{}
	for i := 0; i+1 < len(r); i++ {
		m[string(r[i:i+2])]++
	}
	return m
}

func diffTarget(ctx context.Context, e *Env, from, to *index.Source, fdb, tdb *index.DB, target string, maxTok int) (string, error) {
	a, err := firstNode(ctx, e, from, target)
	if err != nil {
		return "", fmt.Errorf("in %s: %w", from.Name, err)
	}
	b, how := counterpart(tdb, a)
	ff, tf := refs.Fmt{Source: from.Name, ShowSource: true, DB: fdb}, refs.Fmt{Source: to.Name, ShowSource: true, DB: tdb}
	var sb strings.Builder
	if b == nil {
		return "", fmt.Errorf("%s exists in %s (%s) but no matching node was found in %s (tried: symbol name, same page#anchor, same breadcrumb+title, similar title)", target, from.Name, ff.Canonical(a), to.Name)
	}
	fmt.Fprintf(&sb, "compare %s → %s (matched by %s)\n- %s: %s\n- %s: %s\n\n", from.Name, to.Name, how, from.Name, ff.Canonical(a), to.Name, tf.Canonical(b))
	if oneLine(a.Signature, 1000) != oneLine(b.Signature, 1000) {
		fmt.Fprintf(&sb, "Signature changed:\n- %s\n+ %s\n\n", oneLine(a.Signature, 600), oneLine(b.Signature, 600))
	}
	am := ff.Rewrite(a.Markdown, a, "none")
	bm := tf.Rewrite(b.Markdown, b, "none")
	if am == bm {
		sb.WriteString("identical\n")
		return sb.String(), nil
	}
	d := unifiedDiff(strings.Split(am, "\n"), strings.Split(bm, "\n"), 3)
	body := fmt.Sprintf("--- %s\n+++ %s\n%s", ff.Canonical(a), tf.Canonical(b), d)
	if tokens(body) > maxTok {
		cut := maxTok * 4
		for cut > 0 && body[cut]&0xC0 == 0x80 {
			cut--
		}
		body = body[:cut] + "\n… diff truncated; raise max_tokens or compare a narrower ref\n"
	}
	sb.WriteString(body)
	return sb.String(), nil
}

// unifiedDiff produces a unified diff with ctx lines of context (hunk headers use 1-based line numbers).
func unifiedDiff(a, b []string, ctx int) string {
	ops := diffOps(a, b)
	var sb strings.Builder
	n := len(ops)
	i := 0
	for i < n {
		if ops[i].t == ' ' {
			i++
			continue
		}
		start := max(i-ctx, 0)
		end := i
		for end < n {
			// extend while changes occur within 2*ctx equal lines
			j := end
			for j < n && ops[j].t != ' ' {
				j++
			}
			k := j
			for k < n && ops[k].t == ' ' && k-j < 2*ctx+1 {
				k++
			}
			if k < n && ops[k].t != ' ' && k-j <= 2*ctx {
				end = k
				continue
			}
			end = min(j+ctx, n)
			break
		}
		as, bs, ac, bc := 0, 0, 0, 0
		for x := 0; x < start; x++ {
			if ops[x].t != '+' {
				as++
			}
			if ops[x].t != '-' {
				bs++
			}
		}
		for x := start; x < end; x++ {
			if ops[x].t != '+' {
				ac++
			}
			if ops[x].t != '-' {
				bc++
			}
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", as+1, ac, bs+1, bc)
		for x := start; x < end; x++ {
			sb.WriteString(string(ops[x].t) + ops[x].s + "\n")
		}
		i = end
	}
	return sb.String()
}

type op struct {
	t byte // ' ', '-', '+'
	s string
}

// diffOps computes a line diff: common prefix/suffix trimmed, LCS table for the middle (bounded).
func diffOps(a, b []string) []op {
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	am, bm := a[p:len(a)-s], b[p:len(b)-s]
	var ops []op
	for _, l := range a[:p] {
		ops = append(ops, op{' ', l})
	}
	if len(am)*len(bm) > 16_000_000 { // too large for the LCS table: report as replaced
		for _, l := range am {
			ops = append(ops, op{'-', l})
		}
		for _, l := range bm {
			ops = append(ops, op{'+', l})
		}
	} else {
		w := len(bm) + 1
		t := make([]int32, (len(am)+1)*w)
		for i := len(am) - 1; i >= 0; i-- {
			for j := len(bm) - 1; j >= 0; j-- {
				if am[i] == bm[j] {
					t[i*w+j] = t[(i+1)*w+j+1] + 1
				} else {
					t[i*w+j] = max(t[(i+1)*w+j], t[i*w+j+1])
				}
			}
		}
		i, j := 0, 0
		for i < len(am) && j < len(bm) {
			switch {
			case am[i] == bm[j]:
				ops = append(ops, op{' ', am[i]})
				i++
				j++
			case t[(i+1)*w+j] >= t[i*w+j+1]:
				ops = append(ops, op{'-', am[i]})
				i++
			default:
				ops = append(ops, op{'+', bm[j]})
				j++
			}
		}
		for ; i < len(am); i++ {
			ops = append(ops, op{'-', am[i]})
		}
		for ; j < len(bm); j++ {
			ops = append(ops, op{'+', bm[j]})
		}
	}
	for _, l := range a[len(a)-s:] {
		ops = append(ops, op{' ', l})
	}
	return ops
}

type symInfo struct {
	name, sig, kind string
	dep             bool
	ref             string
}

func docSymbols(db *index.DB, doc string, f refs.Fmt) (map[string]symInfo, error) {
	fam := aliasFamily(doc)
	out := map[string]symInfo{}
	for _, d := range fam {
		rows, err := db.SQL.Query(`SELECT id, title, signature, api_kind, deprecated FROM nodes WHERE doc=? AND kind='api' AND api_kind!='enumerator'`, d)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var si symInfo
			var dep int
			var sig, kind *string
			rows.Scan(&id, &si.name, &sig, &kind, &dep)
			if sig != nil {
				si.sig = oneLine(*sig, 400)
			}
			if kind != nil {
				si.kind = *kind
			}
			si.dep = dep != 0
			si.ref = fmt.Sprint(id)
			if _, dup := out[si.name]; !dup {
				out[si.name] = si
			}
		}
		rows.Close()
	}
	return out, nil
}

func apiChanges(e *Env, from, to *index.Source, fdb, tdb *index.DB, doc string, maxTok int) (string, error) {
	if !fdb.HasDoc(doc) {
		return "", fmt.Errorf("doc %q not found in %s (see list_docs)", doc, from.Name)
	}
	if !tdb.HasDoc(doc) {
		alt := ""
		for _, f := range aliasFamily(doc) {
			if f != doc && tdb.HasDoc(f) {
				alt = f
			}
		}
		if alt == "" {
			return "", fmt.Errorf("doc %q not found in %s (see list_docs)", doc, to.Name)
		}
	}
	fs, err := docSymbols(fdb, doc, refs.Fmt{})
	if err != nil {
		return "", err
	}
	ts, err := docSymbols(tdb, doc, refs.Fmt{})
	if err != nil {
		return "", err
	}
	var added, removed, dep, sig []string
	for n, t := range ts {
		f, ok := fs[n]
		switch {
		case !ok:
			added = append(added, fmt.Sprintf("- %s [%s]", n, t.kind))
		default:
			if t.dep && !f.dep {
				dep = append(dep, "- "+n)
			}
			if f.sig != t.sig && f.sig != "" && t.sig != "" {
				sig = append(sig, fmt.Sprintf("- %s\n    old: %s\n    new: %s", n, f.sig, t.sig))
			}
		}
	}
	for n, f := range fs {
		if _, ok := ts[n]; !ok {
			removed = append(removed, fmt.Sprintf("- %s [%s]", n, f.kind))
		}
	}
	for _, l := range [][]string{added, removed, dep, sig} {
		sort.Strings(l)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "API changes in %s: %s → %s\n", doc, from.Name, to.Name)
	budget := maxTok
	section := func(title string, l []string) {
		fmt.Fprintf(&sb, "\n%s (%d)\n", title, len(l))
		for i, x := range l {
			if t := tokens(x) + 1; budget < t {
				fmt.Fprintf(&sb, "… %d more (raise max_tokens)\n", len(l)-i)
				return
			} else {
				budget -= t
			}
			sb.WriteString(x + "\n")
		}
	}
	section("Added", added)
	section("Removed", removed)
	section("Newly deprecated", dep)
	section("Signature changed", sig)
	return sb.String(), nil
}
