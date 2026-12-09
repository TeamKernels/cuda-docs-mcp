// Package tools implements the MCP tools (spec §9) as plain functions returning Markdown text.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"cuda-docs-mcp/internal/index"
	"cuda-docs-mcp/internal/util"
)

// Env is what every tool needs.
type Env struct{ M *index.Manager }

// Tool is one MCP tool: schema source (a pointer to the input struct), description and handler.
type Tool struct {
	Name, Description string
	ReadOnly          bool
	Idempotent        bool
	Input             any // pointer to a zero input struct (schema is inferred from it)
	Call              func(ctx context.Context, e *Env, args json.RawMessage) (string, error)
}

func def[T any](name, desc string, readOnly bool, f func(ctx context.Context, e *Env, in T) (string, error)) Tool {
	var zero T
	return Tool{Name: name, Description: desc, ReadOnly: readOnly, Idempotent: !readOnly, Input: &zero,
		Call: func(ctx context.Context, e *Env, args json.RawMessage) (string, error) {
			var in T
			if len(args) > 0 && string(args) != "null" {
				dec := json.NewDecoder(strings.NewReader(string(args)))
				if err := dec.Decode(&in); err != nil {
					return "", fmt.Errorf("invalid arguments for %s: %v. Expected fields: %s", name, err, fieldNames(reflect.TypeOf(zero)))
				}
			}
			return f(ctx, e, in)
		}}
}

func fieldNames(t reflect.Type) string {
	var n []string
	for i := 0; i < t.NumField(); i++ {
		if tag := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]; tag != "" && tag != "-" {
			n = append(n, tag)
		}
	}
	return strings.Join(n, ", ")
}

// All lists every tool in registration order.
var All = []Tool{
	def("list_sources", "List configured CUDA documentation sources with version, location, index status and size. Call this first if unsure which versions are available.", true, listSources),
	def("list_docs", "List the guides and API references in a CUDA docs source (id, title, kind, size). Use the id as `doc` in other tools.", true, listDocs),
	def("search", "Full-text search over CUDA documentation sections and API entries (BM25, identifier-aware). Returns ranked refs with breadcrumbs and snippets. Use quotes for phrases. For an exact API name prefer lookup_api.", true, search),
	def("read", "Read a documentation node (page, section or API entry) as Markdown. Accepts a ref, `api:<name>`, a docs URL or a relative path. Long content returns the section's own text plus an outline of child refs and a cursor to continue.", true, read),
	def("lookup_api", "Look up CUDA API symbols by name: runtime/driver functions, types, enums and error codes, struct members (Struct::member), math intrinsics, library functions (cuBLAS etc.) and PTX instructions. Exact match first, then case-insensitive, prefix and fuzzy.", true, lookupAPI),
	def("get_toc", "Show the table of contents of a guide or a subtree, with refs and approximate token sizes, to plan what to read.", true, getTOC),
	def("grep", "Exact or regex search over the Markdown text of the docs, for strings BM25 search handles poorly (error strings, flags like -arch=sm_90a, code fragments). Returns matching lines with context and refs.", true, grep),
	def("links", "Show outgoing links from a node (resolved to refs) and/or backlinks — which sections link to it. Useful for 'See also' chains and finding where an API is discussed.", true, links),
	def("compare", "Compare documentation between two sources (e.g. CUDA 12.6 vs 13.5): diff one API entry or section, or list API symbols added/removed/deprecated in a doc.", true, compare),
	def("refresh", "Re-index a source (incremental by default). Use only if docs changed or the index looks wrong.", false, refresh),
}

// ---- shared helpers ----

func clamp(v, def, lo, hi int) int {
	if v == 0 {
		return def
	}
	return min(max(v, lo), hi)
}

func tokFmt(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 1_000_000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) > max {
		r := []rune(s)
		s = string(r[:max-1]) + "…"
	}
	return s
}

func tokens(s string) int { return util.Tokens(s) }

// sourcesFor resolves the `source` argument; "all" returns every source.
func (e *Env) sourcesFor(name string, allowAll bool) ([]*index.Source, error) {
	if name == "all" {
		if !allowAll {
			return nil, fmt.Errorf("source=all is not supported by this tool; choose one of: %s", strings.Join(e.M.Names(), ", "))
		}
		return e.M.Sources, nil
	}
	s, err := e.M.Get(name)
	if err != nil {
		return nil, err
	}
	return []*index.Source{s}, nil
}

func (e *Env) multi() bool { return len(e.M.Sources) > 1 }

func (e *Env) tag(s *index.Source) string {
	if e.multi() {
		return "[" + s.Name + "] "
	}
	return ""
}

func nodeKind(n *index.Node) string {
	if n.Kind == "api" && n.APIKind != "" {
		return "api·" + n.APIKind
	}
	return n.Kind
}

func titleOf(n *index.Node) string {
	if n.Number != "" {
		return n.Number + " " + n.Title
	}
	return n.Title
}
