package tools

import (
	"context"
	"fmt"
	"strings"

	"cuda-docs-mcp/internal/index"
	"cuda-docs-mcp/internal/refs"
)

type tocIn struct {
	Doc        string `json:"doc,omitempty" jsonschema:"doc id (one of doc or ref is required)"`
	Ref        string `json:"ref,omitempty" jsonschema:"root the TOC at this node"`
	Source     string `json:"source,omitempty" jsonschema:"source name"`
	Depth      int    `json:"depth,omitempty" jsonschema:"levels to show (default 2, max 6)"`
	IncludeAPI bool   `json:"include_api,omitempty" jsonschema:"include API entries (can be thousands)"`
	MaxTokens  int    `json:"max_tokens,omitempty" jsonschema:"output budget (default 4000, max 15000)"`
}

type tocNode struct {
	n     *index.Node
	level int // 1 = first level shown
}

func getTOC(ctx context.Context, e *Env, in tocIn) (string, error) {
	if in.Doc == "" && in.Ref == "" {
		return "", fmt.Errorf("pass either doc (a doc id from list_docs) or ref (a node to root the TOC at)")
	}
	depth := clamp(in.Depth, 2, 1, 6)
	budget := clamp(in.MaxTokens, 4000, 200, 15000)
	var src *index.Source
	var db *index.DB
	var f refs.Fmt
	var roots []*index.Node
	var header string
	single := false
	if in.Ref != "" {
		res, err := refs.Resolve(ctx, e.M, in.Ref, in.Source)
		if err != nil {
			return "", err
		}
		defer res.Release()
		src, db = res.Src, res.DB
		f = refs.NewFmt(e.M, src, db)
		roots = res.Nodes[:1]
		single = true
	} else {
		var err error
		if src, err = e.M.Get(in.Source); err != nil {
			return "", err
		}
		d, release, err := src.Acquire(ctx)
		if err != nil {
			return "", err
		}
		defer release()
		db = d
		f = refs.NewFmt(e.M, src, db)
		if !db.HasDoc(in.Doc) {
			docs, _ := db.Docs()
			var ids []string
			for _, d := range docs {
				ids = append(ids, d.ID)
			}
			return "", fmt.Errorf("unknown doc %q in source %s; available docs: %s", in.Doc, src.Name, strings.Join(ids, ", "))
		}
		if roots, err = db.DocPages(in.Doc); err != nil {
			return "", err
		}
		if len(roots) == 1 {
			single = true
		}
	}
	// collect the nodes of every root once
	type tree struct {
		root *index.Node
		desc []*index.Node
	}
	var trees []tree
	for _, r := range roots {
		d, err := db.Descendants(r, false)
		if err != nil {
			return "", err
		}
		trees = append(trees, tree{r, d})
	}
	render := func(depth int) string {
		var sb strings.Builder
		for _, t := range trees {
			base := 0 // levels are relative to the root
			if single {
				fmt.Fprintf(&sb, "%s — %s (~%s)\n", titleOf(t.root), f.Ref(t.root), tokFmt(t.root.TokSub))
			} else {
				fmt.Fprintf(&sb, "%s — %s (~%s)\n", titleOf(t.root), f.Ref(t.root), tokFmt(t.root.TokSub))
				if depth == 1 {
					continue
				}
				base = 0
			}
			maxRel := depth
			if !single {
				maxRel = depth - 1
			}
			skipBelow := -1
			for _, n := range t.desc {
				rel := n.Level - t.root.Level
				if skipBelow >= 0 && rel > skipBelow {
					continue
				}
				skipBelow = -1
				if rel > maxRel {
					continue
				}
				if n.Kind == "api" && !in.IncludeAPI {
					skipBelow = rel
					continue
				}
				fmt.Fprintf(&sb, "%s%s — %s (~%s)\n", strings.Repeat("  ", rel+base), titleOf(n), f.Ref(n), tokFmt(n.TokSub))
			}
		}
		return sb.String()
	}
	reduced := 0
	d := depth
	out := render(d)
	for tokens(out) > budget && d > 1 {
		d--
		out = render(d)
		reduced = d
	}
	var sb strings.Builder
	sb.WriteString(e.tag(src))
	if header != "" {
		sb.WriteString(header)
	}
	if n := src.BuildingNote(); n != "" {
		sb.WriteString("\n" + n)
	}
	if reduced > 0 {
		fmt.Fprintf(&sb, "(depth reduced to %d to fit; request a subtree with ref=…)\n", reduced)
	}
	if tokens(out) > budget {
		lines := strings.Split(out, "\n")
		var kept []string
		used := 0
		for _, l := range lines {
			if used += tokens(l) + 1; used > budget {
				break
			}
			kept = append(kept, l)
		}
		out = strings.Join(kept, "\n") + fmt.Sprintf("\n… truncated (%d of %d lines); request a subtree with ref=…\n", len(kept), len(lines))
	}
	sb.WriteString(out)
	if strings.TrimSpace(out) == "" {
		sb.WriteString("(no entries at this depth; pass include_api=true to list API entries)\n")
	}
	return sb.String(), nil
}
