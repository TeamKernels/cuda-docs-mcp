package tools

import (
	"context"
	"fmt"
	"strings"

	"cuda-docs-mcp/internal/index"
	"cuda-docs-mcp/internal/refs"
)

type lookupIn struct {
	Name   string   `json:"name" jsonschema:"symbol name; a trailing * requests an explicit prefix match"`
	Source string   `json:"source,omitempty" jsonschema:"source name, or all"`
	Docs   []string `json:"docs,omitempty" jsonschema:"restrict to these doc ids"`
	Kind   string   `json:"kind,omitempty" jsonschema:"an api_kind: function, typedef, enum, enumerator, struct, member, macro, variable, ptx-instruction"`
	Limit  int      `json:"limit,omitempty" jsonschema:"max results (default 20, max 100)"`
	Detail string   `json:"detail,omitempty" jsonschema:"auto | brief | full (default auto)"`
}

func lookupAPI(ctx context.Context, e *Env, in lookupIn) (string, error) {
	if strings.TrimSpace(in.Name) == "" {
		return "", fmt.Errorf("name is empty; pass a symbol such as cudaMemcpyAsync, __shfl_sync, cudaDeviceProp::sharedMemPerBlock or cp.async.bulk")
	}
	detail := in.Detail
	if detail == "" {
		detail = "auto"
	}
	if detail != "auto" && detail != "brief" && detail != "full" {
		return "", fmt.Errorf("detail must be auto, brief or full (got %q)", in.Detail)
	}
	srcs, err := e.sourcesFor(in.Source, true)
	if err != nil {
		return "", err
	}
	limit := clamp(in.Limit, 20, 1, 100)
	var sb strings.Builder
	found := false
	for _, s := range srcs {
		db, release, err := s.Acquire(ctx)
		if err != nil {
			if len(srcs) > 1 {
				fmt.Fprintf(&sb, "[%s] %v\n", s.Name, err)
				continue
			}
			return "", err
		}
		out, ok, err := lookupOne(ctx, e, s, db, in, detail, limit)
		release()
		if err != nil {
			return "", err
		}
		found = found || ok
		sb.WriteString(out)
	}
	if !found && len(srcs) == 1 {
		return strings.TrimSpace(sb.String()), nil
	}
	return sb.String(), nil
}

func lookupOne(ctx context.Context, e *Env, s *index.Source, db *index.DB, in lookupIn, detail string, limit int) (string, bool, error) {
	var sb strings.Builder
	sb.WriteString(e.tag(s))
	if n := s.BuildingNote(); n != "" {
		sb.WriteString("\n" + n)
	}
	lr, err := db.LookupSymbol(in.Name, index.LookupOpts{Kind: in.Kind, Docs: in.Docs, Limit: limit})
	if err != nil {
		return "", false, err
	}
	f := refs.NewFmt(e.M, s, db)
	switch lr.Mode {
	case "none":
		fmt.Fprintf(&sb, "No symbol matches %q.", in.Name)
		if c := db.Closest(in.Name, 5); len(c) > 0 {
			sb.WriteString(" Closest: " + strings.Join(c, ", ") + ".")
		}
		sb.WriteString(" Try search for concepts or grep for literal strings.\n")
		return sb.String(), false, nil
	case "exact":
		sb.WriteString("exact match\n")
	case "case-insensitive":
		sb.WriteString("case-insensitive match\n")
	case "prefix":
		fmt.Fprintf(&sb, "prefix matches (%d)\n", lr.Total)
	default:
		names := distinctNames(lr.Hits)
		fmt.Fprintf(&sb, "no exact match; closest: %s\n", strings.Join(names, ", "))
	}
	// auto: a single exact node that is small enough is rendered in full
	if (lr.Mode == "exact" || lr.Mode == "case-insensitive") && detail != "brief" && (len(lr.Hits) == 1 || detail == "full") {
		var total int
		var nodes []*index.Node
		for _, h := range lr.Hits {
			n, err := db.Node(h.Node.ID, true)
			if err != nil {
				continue
			}
			nodes = append(nodes, n)
			total += n.TokOwn
		}
		if detail == "full" || total <= 2500 {
			for i, n := range nodes {
				if i > 0 {
					sb.WriteString("\n---\n")
				}
				sb.WriteString("\n")
				sb.WriteString(renderHeader(e, s, db, f, n))
				sb.WriteString("\n")
				sb.WriteString(f.Rewrite(n.Markdown, n, "compact"))
				sb.WriteString("\n")
			}
			if len(nodes) == 1 && nodes[0].APIKind == "ptx-instruction" {
				if rel := relatedPTX(db, in.Name); rel != "" {
					sb.WriteString("\nAlso: " + rel + "\n")
				}
			}
			return sb.String(), true, nil
		}
	}
	pages := map[string]string{}
	for _, h := range lr.Hits {
		n := h.Node
		kind := h.Kind
		if kind == "" {
			kind = n.APIKind
		}
		pt, ok := pages[n.PagePath]
		if !ok {
			if pn, err := db.NodeAt(n.PagePath, "", false); err == nil {
				pt = pn.Title
			}
			pages[n.PagePath] = pt
		}
		loc := n.Doc
		if pt != "" && pt != n.Title {
			loc += " › " + pt
		}
		brief := oneLine(n.Brief, 100)
		if brief == "" {
			brief = oneLine(n.Signature, 100)
		}
		ref := f.Ref(n)
		if !(strings.HasPrefix(strings.TrimPrefix(ref, f.Source+":"), "api:")) { // symbol maps to several nodes: use the canonical ref
			ref = f.Canonical(n)
			if !f.ShowSource {
				ref = n.Ref()
			}
		}
		fmt.Fprintf(&sb, "- %s [%s] %s — %s — %s\n", h.Name, kind, loc, brief, ref)
	}
	if lr.Total > len(lr.Hits) && lr.Mode != "fuzzy" {
		fmt.Fprintf(&sb, "\nMore results: call again with a larger limit (showing %d of %d)\n", len(lr.Hits), lr.Total)
	}
	return sb.String(), true, nil
}

func distinctNames(h []index.SymHit) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range h {
		if !seen[x.Name] {
			seen[x.Name] = true
			out = append(out, x.Name)
		}
	}
	return out
}

func relatedPTX(db *index.DB, name string) string {
	r, err := db.LookupSymbol(strings.TrimSuffix(name, "*")+".*", index.LookupOpts{Kind: "ptx-instruction", Limit: 10})
	if err != nil || r.Mode != "prefix" {
		return ""
	}
	return strings.Join(distinctNames(r.Hits), ", ")
}
