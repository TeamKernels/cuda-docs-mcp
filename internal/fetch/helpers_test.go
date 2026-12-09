package fetch_test

import (
	"context"
	"encoding/json"
	"time"

	"cuda-docs-mcp/internal/index"
	"cuda-docs-mcp/internal/server"
)

func ctxTimeout() (context.Context, func()) {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	return c, cancel
}

func callSearch(ctx context.Context, m *index.Manager) (string, error) {
	return server.CallTool(ctx, m, "search", json.RawMessage(`{"query":"cudaMemcpyAsync"}`))
}
