package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"cuda-docs-mcp/internal/index"
	"cuda-docs-mcp/internal/refs"
)

type searchIn struct {
	Query             string   `json:"query" jsonschema:"search terms; use \"quotes\" for phrases"`
	Source            string   `json:"source,omitempty" jsonschema:"source name, or all (default: the default source)"`
	Docs              []string `json:"docs,omitempty" jsonschema:"restrict to these doc ids"`
	Kind              string   `json:"kind,omitempty" jsonschema:"any | section | api (default any)"`
	Limit             int      `json:"limit,omitempty" jsonschema:"max results (default 10, max 50)"`
	Offset            int      `json:"offset,omitempty" jsonschema:"results to skip"`
	IncludeDeprecated *bool    `json:"include_deprecated,omitempty" jsonschema:"include deprecated entries (default true)"`
}

const searchBudget = 3500

type shownHit struct {
	src  *index.Source
	hit  index.Hit
	line string
}

func search(ctx context.Context, e *Env, in searchIn) (string, error) {
	if strings.TrimSpace(in.Query) == "" {
		return "", fmt.Errorf("query is empty; give words, an identifier or a \"quoted phrase\"")
	}
	kind := in.Kind
	if kind == "" {
		kind = "any"
	}
	if kind != "any" && kind != "section" && kind != "api" {
		return "", fmt.Errorf("kind must be one of: any, section, api (got %q)", in.Kind)
	}
	srcs, err := e.sourcesFor(in.Source, true)
	if err != nil {
		return "", err
	}
	limit := clamp(in.Limit, 10, 1, 50)
	offset := max(in.Offset, 0)
	incl := in.IncludeDeprecated == nil || *in.IncludeDeprecated
	var all []shownHit
	var notes []string
	anyMode := false
	total := 0
	for _, s := range srcs {
		if s.IsBuilding() {
			s.WaitProgress(ctx, 0.25, 20_000_000_000)
		}
		db, release, err := s.Acquire(ctx)
		if err != nil {
			if len(srcs) > 1 {
				notes = append(notes, fmt.Sprintf("[%s] %v", s.Name, err))
				continue
			}
			return "", err
		}
		res, err := db.Search(index.SearchOpts{Query: in.Query, Docs: in.Docs, Kind: kind, Limit: offset + limit + 1, IncludeDeprecated: incl})
		if err != nil {
			release()
			return "", err
		}
		if n := s.BuildingNote(); n != "" {
			notes = append(notes, strings.TrimSpace(n))
		}
		f := refs.NewFmt(e.M, s, db)
		for _, h := range res.Hits {
			all = append(all, shownHit{src: s, hit: h, line: formatHit(e, f, h)})
		}
		anyMode = anyMode || res.AnyMode
		total += res.Total
		release()
	}
	if len(srcs) > 1 {
		sort.SliceStable(all, func(i, j int) bool { return all[i].hit.Score > all[j].hit.Score })
	}
	var sb strings.Builder
	if e.multi() && len(srcs) == 1 {
		sb.WriteString(e.tag(srcs[0]) + "\n")
	}
	for _, n := range notes {
		sb.WriteString(n + "\n")
	}
	if len(notes) > 0 {
		sb.WriteString("\n")
	}
	if anyMode {
		sb.WriteString("no results for all terms; showing results matching any term\n\n")
	}
	if offset >= len(all) {
		if len(all) == 0 {
			return sb.String() + fmt.Sprintf("No results for %q.%s", in.Query, hintNoResults(in)), nil
		}
		return sb.String() + fmt.Sprintf("No more results (offset %d is past the last of %d).", offset, len(all)), nil
	}
	budget := searchBudget
	shown := 0
	for i := offset; i < len(all) && shown < limit; i++ {
		block := fmt.Sprintf("%d. %s", i+1, all[i].line)
		t := tokens(block)
		if shown > 0 && t > budget {
			break
		}
		budget -= t
		sb.WriteString(block)
		shown++
	}
	next := offset + shown
	if next < len(all) {
		fmt.Fprintf(&sb, "\nMore results: call again with offset=%d\n", next)
	}
	return sb.String(), nil
}

func hintNoResults(in searchIn) string {
	h := " Try fewer or different words, lookup_api for an exact symbol name, or grep for literal strings."
	if len(in.Docs) > 0 || in.Kind != "" && in.Kind != "any" {
		h = " Filters (docs/kind) may be too narrow." + h
	}
	return h
}

func formatHit(e *Env, f refs.Fmt, h index.Hit) string {
	n := h.Node
	var sb strings.Builder
	title := titleOf(n)
	tag := ""
	if e.multi() {
		tag = "[" + f.Source + "] "
	}
	crumb := refs.Crumb(n.Breadcrumb, 120)
	fmt.Fprintf(&sb, "%s[%s] %s — %s   (~%s tok)\n", tag, nodeKind(n), title, crumb, tokFmt(n.TokSub))
	fmt.Fprintf(&sb, "   ref: %s\n", f.Ref(n))
	if n.Kind == "api" && n.Signature != "" {
		fmt.Fprintf(&sb, "   %s\n", oneLine(n.Signature, 200))
	}
	if h.Snippet != "" {
		fmt.Fprintf(&sb, "   %s\n", h.Snippet)
	}
	return sb.String()
}
