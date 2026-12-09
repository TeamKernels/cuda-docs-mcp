package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	"cuda-docs-mcp/internal/index"
	"cuda-docs-mcp/internal/refs"
)

type grepIn struct {
	Pattern       string   `json:"pattern" jsonschema:"literal text, or an RE2 regex when regex is true"`
	Regex         bool     `json:"regex,omitempty" jsonschema:"treat pattern as a Go RE2 regular expression"`
	CaseSensitive bool     `json:"case_sensitive,omitempty"`
	Source        string   `json:"source,omitempty" jsonschema:"source name, or all"`
	Docs          []string `json:"docs,omitempty" jsonschema:"restrict to these doc ids"`
	ContextLines  *int     `json:"context_lines,omitempty" jsonschema:"lines of context around each match (default 1, max 5)"`
	Limit         int      `json:"limit,omitempty" jsonschema:"matching lines to return (default 30, max 200)"`
	Offset        int      `json:"offset,omitempty" jsonschema:"matching lines to skip"`
}

func grep(ctx context.Context, e *Env, in grepIn) (string, error) {
	if in.Pattern == "" {
		return "", fmt.Errorf("pattern is empty")
	}
	srcs, err := e.sourcesFor(in.Source, true)
	if err != nil {
		return "", err
	}
	cl := 1
	if in.ContextLines != nil {
		cl = min(max(*in.ContextLines, 0), 5)
	}
	limit := clamp(in.Limit, 30, 1, 200)
	var sb strings.Builder
	left := limit
	skip := max(in.Offset, 0)
	moreNext := -1
	for _, s := range srcs {
		if left <= 0 {
			break
		}
		db, release, err := s.Acquire(ctx)
		if err != nil {
			if len(srcs) > 1 {
				fmt.Fprintf(&sb, "[%s] %v\n", s.Name, err)
				continue
			}
			return "", err
		}
		res, err := db.Grep(ctx, index.GrepOpts{Pattern: in.Pattern, Regex: in.Regex, CaseSensitive: in.CaseSensitive, Docs: in.Docs, Context: cl, Limit: left, Offset: skip, Budget: 5 * time.Second})
		if err != nil {
			release()
			return "", err
		}
		f := refs.NewFmt(e.M, s, db)
		if e.multi() {
			fmt.Fprintf(&sb, "[%s]\n", s.Name)
		}
		if n := s.BuildingNote(); n != "" {
			sb.WriteString(n)
		}
		for _, gn := range res.Nodes {
			fmt.Fprintf(&sb, "ref: %s  (%s)\n", f.Ref(gn.Node), oneLine(refs.Crumb(gn.Node.Breadcrumb+" › "+gn.Node.Title, 120), 120))
			prev := 0
			for _, l := range gn.Lines {
				if prev > 0 && l.N > prev+1 {
					sb.WriteString("  …\n")
				}
				sep := "-"
				if l.Hit {
					sep = ":"
				}
				fmt.Fprintf(&sb, "  L%d%s %s\n", l.N, sep, l.Text)
				prev = l.N
			}
		}
		if res.TimedOut {
			sb.WriteString("⚠ grep stopped after 5s; narrow with docs=[…]\n")
		}
		if res.More && moreNext < 0 {
			moreNext = in.Offset + res.Matches
		}
		left -= res.Matches
		skip = 0
		release()
	}
	if strings.TrimSpace(sb.String()) == "" {
		return fmt.Sprintf("No matches for %q.", in.Pattern), nil
	}
	if moreNext >= 0 {
		fmt.Fprintf(&sb, "\nMore results: call again with offset=%d\n", moreNext)
	}
	return sb.String(), nil
}
