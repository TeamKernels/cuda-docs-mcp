package tools

import (
	"context"
	"fmt"
	"strings"

	"cuda-docs-mcp/internal/refs"
)

type linksIn struct {
	Ref       string `json:"ref" jsonschema:"node ref (any accepted form)"`
	Source    string `json:"source,omitempty" jsonschema:"source name"`
	Direction string `json:"direction,omitempty" jsonschema:"out | in | both (default both)"`
	Limit     int    `json:"limit,omitempty" jsonschema:"max links per direction (default 50, max 200)"`
}

func links(ctx context.Context, e *Env, in linksIn) (string, error) {
	dir := in.Direction
	if dir == "" {
		dir = "both"
	}
	if dir != "out" && dir != "in" && dir != "both" {
		return "", fmt.Errorf("direction must be out, in or both (got %q)", in.Direction)
	}
	limit := clamp(in.Limit, 50, 1, 200)
	res, err := refs.Resolve(ctx, e.M, in.Ref, in.Source)
	if err != nil {
		return "", err
	}
	defer res.Release()
	f := refs.NewFmt(e.M, res.Src, res.DB)
	var sb strings.Builder
	for ni, n := range res.Nodes {
		if ni > 0 {
			sb.WriteString("\n---\n")
		}
		fmt.Fprintf(&sb, "%s%s — %s\n", e.tag(res.Src), titleOf(n), f.Ref(n))
		if dir == "out" || dir == "both" {
			ol, err := res.DB.Outlinks(n.ID)
			if err != nil {
				return "", err
			}
			cnt := len(ol)
			fmt.Fprintf(&sb, "Outgoing (%d):\n", cnt)
			for i, l := range ol {
				if i >= limit {
					fmt.Fprintf(&sb, "  … %d more (raise limit)\n", cnt-limit)
					break
				}
				tgt := l.URL
				if l.To != nil {
					tgt = f.Ref(l.To)
				} else if strings.HasPrefix(tgt, "http") == false {
					tgt = l.URL + " (unresolved)"
				}
				fmt.Fprintf(&sb, "- %s → %s\n", oneLine(l.Text, 80), tgt)
			}
		}
		if dir == "in" || dir == "both" {
			bl, err := res.DB.Backlinks(n.ID, limit+1)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&sb, "Incoming (%d%s):\n", min(len(bl), limit), plus(len(bl) > limit))
			for i, b := range bl {
				if i >= limit {
					break
				}
				fmt.Fprintf(&sb, "- %s — %s\n", refs.Crumb(strings.TrimSpace(b.Breadcrumb+" › "+b.Title), 120), f.Ref(b))
			}
		}
	}
	return sb.String(), nil
}

func plus(b bool) string {
	if b {
		return "+"
	}
	return ""
}
