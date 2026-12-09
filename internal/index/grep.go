package index

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

type GrepOpts struct {
	Pattern       string
	Regex         bool
	CaseSensitive bool
	Docs          []string
	Context       int
	Limit, Offset int
	Budget        time.Duration
}

type GrepLine struct {
	N    int
	Text string
	Hit  bool
}

type GrepNode struct {
	Node  *Node
	Lines []GrepLine
	Count int // matching lines
}

type GrepResult struct {
	Nodes    []GrepNode
	Matches  int
	More     bool
	TimedOut bool
	Next     int // offset for the next page
}

// literalPrefilter returns an FTS expression guaranteed to match every node containing pat, or "".
// Only tokens delimited on both sides inside the pattern qualify (substrings of longer words are not tokens).
func literalPrefilter(pat string) string {
	rs := []rune(pat)
	isTok := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }
	var toks []string
	for i := 0; i < len(rs); {
		if !isTok(rs[i]) {
			i++
			continue
		}
		j := i
		for j < len(rs) && isTok(rs[j]) {
			j++
		}
		if i > 0 && j < len(rs) && j-i >= 3 {
			toks = append(toks, ftsQuote(string(rs[i:j])))
		}
		i = j
	}
	if len(toks) == 0 {
		return ""
	}
	return strings.Join(toks, " AND ")
}

// Grep scans node Markdown (links reduced to their text) in document order.
func (d *DB) Grep(ctx context.Context, o GrepOpts) (GrepResult, error) {
	var res GrepResult
	var re *regexp.Regexp
	pat := o.Pattern
	if !o.Regex {
		pat = regexp.QuoteMeta(pat)
	}
	if !o.CaseSensitive {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return res, fmt.Errorf("invalid regex: %v", err)
	}
	if o.Budget == 0 {
		o.Budget = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, o.Budget)
	defer cancel()
	q := `SELECT n.id, n.markdown FROM nodes n`
	var args []any
	var where []string
	if !o.Regex {
		if pf := literalPrefilter(o.Pattern); pf != "" {
			where = append(where, `n.id IN (SELECT rowid FROM nodes_fts WHERE nodes_fts MATCH ?)`)
			args = append(args, pf)
		}
	}
	if len(o.Docs) > 0 {
		where = append(where, `n.doc IN (`+strings.TrimSuffix(strings.Repeat("?,", len(o.Docs)), ",")+`)`)
		for _, x := range o.Docs {
			args = append(args, x)
		}
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY n.ord"
	rows, err := d.SQL.QueryContext(ctx, q, args...)
	if err != nil {
		return res, err
	}
	type job struct {
		seq int
		id  int64
		md  string
	}
	type out struct {
		seq   int
		id    int64
		lines []GrepLine
		count int
	}
	jobs := make(chan job, 64)
	outs := make(chan out, 64)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				lines, cnt := grepText(re, StripLinks(j.md), o.Context)
				outs <- out{j.seq, j.id, lines, cnt}
			}
		}()
	}
	go func() {
		defer close(jobs)
		defer rows.Close()
		seq := 0
		for rows.Next() {
			var j job
			if rows.Scan(&j.id, &j.md) != nil {
				return
			}
			j.seq = seq
			seq++
			select {
			case jobs <- j:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(outs) }()
	var all []out
	for r := range outs {
		if r.count > 0 {
			all = append(all, r)
		}
	}
	res.TimedOut = ctx.Err() != nil
	sort.Slice(all, func(i, j int) bool { return all[i].seq < all[j].seq })
	// pagination counts matching lines
	skip, left := o.Offset, o.Limit
	if left <= 0 {
		left = 30
	}
	consumed := 0
	for _, r := range all {
		if left <= 0 {
			res.More = true
			break
		}
		if skip >= r.count {
			skip -= r.count
			consumed += r.count
			continue
		}
		// take a window of this node's matching lines
		lines, take, cnt := windowLines(r.lines, skip, left)
		n, err := d.Node(r.id, false)
		if err != nil {
			continue
		}
		res.Nodes = append(res.Nodes, GrepNode{Node: n, Lines: lines, Count: cnt})
		res.Matches += take
		consumed += skip + take
		left -= take
		if skip+take < r.count {
			res.More = true
		}
		skip = 0
	}
	res.Next = o.Offset + res.Matches
	return res, nil
}

// grepText returns the matching lines (marked Hit) with context lines, and the match-line count.
func grepText(re *regexp.Regexp, text string, ctxLines int) ([]GrepLine, int) {
	lines := strings.Split(text, "\n")
	var hitIdx []int
	for i, l := range lines {
		if re.MatchString(l) {
			hitIdx = append(hitIdx, i)
		}
	}
	if len(hitIdx) == 0 {
		return nil, 0
	}
	keep := map[int]bool{}
	for _, i := range hitIdx {
		for k := max(i-ctxLines, 0); k <= min(i+ctxLines, len(lines)-1); k++ {
			keep[k] = true
		}
	}
	isHit := map[int]bool{}
	for _, i := range hitIdx {
		isHit[i] = true
	}
	var out []GrepLine
	for i := range lines {
		if keep[i] {
			t := lines[i]
			if len(t) > 400 {
				t = t[:400] + "…"
			}
			out = append(out, GrepLine{N: i + 1, Text: t, Hit: isHit[i]})
		}
	}
	return out, len(hitIdx)
}

// windowLines selects lines belonging to matching lines [skip, skip+left) (with their context).
func windowLines(lines []GrepLine, skip, left int) ([]GrepLine, int, int) {
	var hits []int
	for i, l := range lines {
		if l.Hit {
			hits = append(hits, i)
		}
	}
	end := min(skip+left, len(hits))
	take := end - skip
	if take <= 0 {
		return nil, 0, len(hits)
	}
	from, to := hits[skip], hits[end-1]
	// widen to include context lines that belong to those hits (all lines between neighbours)
	lo := from
	for lo > 0 && !lines[lo-1].Hit && (skip == 0 || lo-1 > hits[skip-1]) {
		lo--
	}
	hi := to
	for hi+1 < len(lines) && !lines[hi+1].Hit {
		hi++
	}
	return lines[lo : hi+1], take, len(hits)
}
