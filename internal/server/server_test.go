package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"cuda-docs-mcp/internal/config"
	"cuda-docs-mcp/internal/index"
)

func session(t *testing.T, sources ...config.SourceSpec) *mcp.ClientSession {
	t.Helper()
	cfg := &config.Config{CacheDir: t.TempDir(), Sources: sources}
	m, err := index.NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	t.Cleanup(m.Shutdown)
	m.Start(ctx)
	for _, s := range m.Sources {
		if err := s.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
	}
	ct, st := mcp.NewInMemoryTransports()
	if _, err := New(m, "test").Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", tool, err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError
}

func TestAllTools(t *testing.T) {
	cs := session(t, config.SourceSpec{Name: "12.6", Location: "../../testdata/cuda-mini"})
	tl, err := cs.ListTools(context.Background(), nil)
	if err != nil || len(tl.Tools) != 10 {
		t.Fatalf("tools: %v %d", err, len(tl.Tools))
	}
	if !strings.Contains(cs.InitializeResult().Instructions, "Omit `source` to use the default (12.6)") {
		t.Errorf("instructions: %q", cs.InitializeResult().Instructions)
	}
	checks := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"list_sources", nil, "12.6"},
		{"list_docs", nil, "cuda-runtime-api"},
		{"lookup_api", map[string]any{"name": "cudaMemcpyAsync"}, "cudaError_t cudaMemcpyAsync"},
		{"lookup_api", map[string]any{"name": "cudamemcpyasnc"}, "cudaMemcpyAsync"}, // typo → fuzzy
		{"search", map[string]any{"query": "shared memory"}, "ref:"},
		{"read", map[string]any{"ref": "api:cudaStreamCreate"}, "cudaStreamCreate"},
		{"get_toc", map[string]any{"doc": "cuda-c-programming-guide", "depth": 1}, "Programming Model"},
		{"grep", map[string]any{"pattern": "cudaStreamNonBlocking"}, "cudaStreamNonBlocking"},
		{"links", map[string]any{"ref": "api:cudaStreamAddCallback"}, "Outgoing"},
	}
	for _, c := range checks {
		out, isErr := call(t, cs, c.tool, c.args)
		if isErr || !strings.Contains(out, c.want) {
			t.Errorf("%s %v: isErr=%v want %q in:\n%.400s", c.tool, c.args, isErr, c.want, out)
		}
	}
	// bad input is a tool error, never a protocol error
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"read", map[string]any{}},
		{"read", map[string]any{"ref": "nope:nothing"}},
		{"read", map[string]any{"cursor": "garbage"}},
		{"search", map[string]any{"query": 5}},
		{"compare", map[string]any{"from_source": "x", "to_source": "y"}},
	} {
		if out, isErr := call(t, cs, c.tool, c.args); !isErr || out == "" {
			t.Errorf("%s %v: want tool error, got isErr=%v %q", c.tool, c.args, isErr, out)
		}
	}
}

func TestReadPagination(t *testing.T) {
	cs := session(t, config.SourceSpec{Name: "12.6", Location: "../../testdata/cuda-mini"})
	ref := "cuda-c-programming-guide/index.html#shared-memory"
	whole, _ := call(t, cs, "read", map[string]any{"ref": ref, "mode": "full", "max_tokens": 20000})
	var got strings.Builder
	args := map[string]any{"ref": ref, "mode": "full", "max_tokens": 300}
	pages := 0
	for {
		out, isErr := call(t, cs, "read", args)
		if isErr {
			t.Fatal(out)
		}
		pages++
		if strings.Count(out[:strings.LastIndex(out, "\n--- ")+1+len(out)*0], "```")%2 != 0 && !strings.Contains(out, "--- truncated") {
			t.Errorf("unbalanced fence on final page")
		}
		got.WriteString(out)
		i := strings.Index(out, `cursor="`)
		if i < 0 || pages > 100 {
			break
		}
		cur := out[i+8:]
		cur = cur[:strings.Index(cur, `"`)]
		args = map[string]any{"cursor": cur, "max_tokens": 300}
	}
	if pages < 3 {
		t.Fatalf("expected several pages, got %d (whole is %d bytes)", pages, len(whole))
	}
	// each page's fences must balance (never split inside a code fence without reopening)
	for _, p := range strings.Split(got.String(), "\n--- truncated") {
		if strings.Count(p, "\n```")%2 != 0 && strings.Count(p, "```")%2 != 0 {
			t.Errorf("page has an unbalanced code fence:\n%.300s", p)
		}
	}
}
