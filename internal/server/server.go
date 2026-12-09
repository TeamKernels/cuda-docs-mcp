// Package server wires the tools into an MCP server (spec §9.1).
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"cuda-docs-mcp/internal/index"
	"cuda-docs-mcp/internal/tools"
)

// instructionsTmpl is the exact text required by §9.1.
const instructionsTmpl = `CUDA documentation server. Sources: {SOURCES}.
Workflow: (1) For a known API name use lookup_api (functions, types, enums/error codes, struct members, PTX instructions).
(2) For concepts use search; results give refs. (3) Read a ref with read; long sections return an outline of child refs
plus a cursor - read children or pass the cursor to continue. (4) Use get_toc to browse a guide, grep for exact strings or
regexes, links to follow "see also"/backlinks, compare to diff an API or section across versions.
Refs look like "12.6:cuda-c-programming-guide/index.html#shared-memory" or "api:cudaMemcpyAsync"; any ref, docs URL or
relative path is accepted wherever a ref is expected. Omit ` + "`source`" + ` to use the default ({DEFAULT}).`

// Instructions renders the instructions text for the configured sources.
func Instructions(m *index.Manager) string {
	var parts []string
	for _, s := range m.Sources {
		kind := "mirror"
		switch {
		case s.Official:
			kind = "official"
		case s.Opened.Kind == "local folder":
			kind = "folder"
		case s.Opened.Kind == "local archive":
			kind = "archive"
		}
		parts = append(parts, fmt.Sprintf("%s (%s, %s)", s.Name, s.VersionString(), kind))
	}
	r := strings.NewReplacer("{SOURCES}", strings.Join(parts, ", "), "{DEFAULT}", m.Default)
	return r.Replace(instructionsTmpl)
}

// New builds the MCP server. Tool handlers never return protocol errors for bad user input.
func New(m *index.Manager, version string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "cuda-docs-mcp", Version: version}, &mcp.ServerOptions{
		Instructions: Instructions(m),
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}, // tools only (§9.1)
	})
	env := &tools.Env{M: m}
	for _, t := range tools.All {
		t := t
		schema, err := jsonschema.ForType(reflect.TypeOf(t.Input).Elem(), &jsonschema.ForOptions{})
		if err != nil {
			panic(fmt.Sprintf("tool %s: schema: %v", t.Name, err))
		}
		closed := false
		srv.AddTool(&mcp.Tool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: t.ReadOnly, IdempotentHint: t.Idempotent, OpenWorldHint: &closed},
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args json.RawMessage
			if req.Params != nil {
				args = req.Params.Arguments
			}
			text, err := safeCall(ctx, env, t, args)
			res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
			if err != nil {
				res.IsError = true
				res.Content = []mcp.Content{&mcp.TextContent{Text: err.Error()}}
			}
			return res, nil
		})
	}
	return srv
}

func safeCall(ctx context.Context, env *tools.Env, t tools.Tool, args json.RawMessage) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error in %s: %v", t.Name, r)
		}
	}()
	return t.Call(ctx, env, args)
}

// CallTool runs one tool in-process (used by the `call` subcommand and tests).
func CallTool(ctx context.Context, m *index.Manager, name string, args json.RawMessage) (string, error) {
	for _, t := range tools.All {
		if t.Name == name {
			return safeCall(ctx, &tools.Env{M: m}, t, args)
		}
	}
	var names []string
	for _, t := range tools.All {
		names = append(names, t.Name)
	}
	return "", fmt.Errorf("unknown tool %q; tools: %s", name, strings.Join(names, ", "))
}
