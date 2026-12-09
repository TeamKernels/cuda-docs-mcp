package tools

import (
	"context"
	"fmt"
	"strings"

	"cuda-docs-mcp/internal/index"
)

type listSourcesIn struct{}

func listSources(ctx context.Context, e *Env, _ listSourcesIn) (string, error) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Sources (default: %s)\n", e.M.Default)
	for _, s := range e.M.Sources {
		in := s.Info()
		fmt.Fprintf(&sb, "- %s  %s %s  version %s  index: %s", in.Name, in.Kind, in.Display, in.Version, in.Status)
		if in.Stats.Pages > 0 {
			fmt.Fprintf(&sb, "  docs %s · pages %s · sections %s · api symbols %s", num(in.Stats.Docs), num(in.Stats.Pages), num(in.Stats.Sections), num(in.Stats.Symbols))
		}
		if !in.BuiltAt.IsZero() {
			fmt.Fprintf(&sb, " · built %s", in.BuiltAt.Format("2006-01-02 15:04"))
		}
		if in.TLS != "" {
			fmt.Fprintf(&sb, "  tls: %s", in.TLS)
		}
		if in.LastError != "" {
			fmt.Fprintf(&sb, "  last error: %s", oneLine(in.LastError, 200))
		}
		sb.WriteByte('\n')
	}
	return sb.String(), nil
}

func num(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

type listDocsIn struct {
	Source string `json:"source,omitempty" jsonschema:"source name (default: the default source)"`
	Filter string `json:"filter,omitempty" jsonschema:"case-insensitive substring matched against doc id and title"`
}

func listDocs(ctx context.Context, e *Env, in listDocsIn) (string, error) {
	srcs, err := e.sourcesFor(in.Source, false)
	if err != nil {
		return "", err
	}
	s := srcs[0]
	db, release, err := s.Acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	docs, err := db.Docs()
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString(e.tag(s))
	if note := s.BuildingNote(); note != "" {
		sb.WriteString("\n" + note)
	}
	n := 0
	f := strings.ToLower(in.Filter)
	for _, d := range docs {
		if f != "" && !strings.Contains(strings.ToLower(d.ID), f) && !strings.Contains(strings.ToLower(d.Title), f) {
			continue
		}
		n++
		fmt.Fprintf(&sb, "%s — %s [%s] · %s pages · %s symbols · ~%s tokens\n", d.ID, d.Title, d.Kind, num(d.Pages), num(d.Symbols), tokFmt(d.Tokens))
	}
	if n == 0 {
		if len(docs) == 0 {
			return strings.TrimSpace(sb.String()) + "\nNo docs indexed yet (index may still be building; see list_sources).", nil
		}
		return "", fmt.Errorf("no docs match filter %q; call list_docs without a filter", in.Filter)
	}
	return sb.String(), nil
}

type refreshIn struct {
	Source string `json:"source,omitempty" jsonschema:"source name (default: the default source)"`
	Full   bool   `json:"full,omitempty" jsonschema:"discard the cache and refetch everything"`
}

func refresh(ctx context.Context, e *Env, in refreshIn) (string, error) {
	s, err := e.M.Get(in.Source)
	if err != nil {
		return "", err
	}
	return s.Refresh(in.Full), nil
}

var _ = index.SchemaVersion
