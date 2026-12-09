// Command cuda-docs-mcp is an MCP server (stdio) for searching and reading CUDA Toolkit documentation.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"cuda-docs-mcp/internal/config"
	"cuda-docs-mcp/internal/fetch"
	"cuda-docs-mcp/internal/index"
	"cuda-docs-mcp/internal/server"
)

var version = "dev"

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func setupLogging(cfg *config.Config, stderr io.Writer) {
	lvl := slog.LevelInfo
	switch strings.ToLower(cfg.LogLevel) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	var w io.Writer = stderr
	if cfg.LogFile != "" {
		if f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			w = io.MultiWriter(stderr, f)
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl})))
}

func run(args []string, stdout, stderr io.Writer) int {
	cfg, err := config.Parse(args, stderr)
	if err != nil {
		if err.Error() != "flag: help requested" {
			fmt.Fprintln(stderr, "error:", err)
		}
		return 2
	}
	setupLogging(cfg, stderr)
	fetch.Version = version
	if cfg.Command == "version" {
		fmt.Fprintln(stdout, "cuda-docs-mcp", version)
		return 0
	}
	m, err := index.NewManager(cfg)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer m.Shutdown()
	switch cfg.Command {
	case "serve":
		return serve(ctx, m, cfg, stderr)
	case "index":
		return indexCmd(ctx, m, stderr)
	case "sources":
		m.Start(ctx)
		for _, s := range m.Sources {
			waitStarted(ctx, s, 3*time.Second)
		}
		out, _ := server.CallTool(ctx, m, "list_sources", nil)
		fmt.Fprint(stdout, out)
		return 0
	case "call":
		return callCmd(ctx, m, cfg, stdout, stderr)
	}
	return 2
}

func serve(ctx context.Context, m *index.Manager, cfg *config.Config, stderr io.Writer) int {
	srv := server.New(m, version)
	if !cfg.NoIndexOnStart {
		m.Start(ctx) // background: the initialize response never waits for indexing
	}
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
		slog.Error("server stopped", "err", err)
		return 1
	}
	return 0
}

func waitStarted(ctx context.Context, s *index.Source, max time.Duration) {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if st := s.Info().Status; !strings.HasPrefix(st, "starting") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func indexCmd(ctx context.Context, m *index.Manager, stderr io.Writer) int {
	m.Start(ctx)
	rc := 0
	for _, s := range m.Sources {
		tick := time.NewTicker(5 * time.Second)
		ready := make(chan error, 1)
		go func() { ready <- s.WaitReady(ctx) }()
	wait:
		for {
			select {
			case err := <-ready:
				if err != nil {
					rc = 1
					fmt.Fprintf(stderr, "%s: %v\n", s.Name, err)
				}
				break wait
			case <-tick.C:
				in := s.Info()
				fmt.Fprintf(stderr, "%s: %s\n", s.Name, in.Status)
				if in.LastError != "" && !s.IsBuilding() {
					rc = 1
					fmt.Fprintf(stderr, "%s: failed: %s\n", s.Name, in.LastError)
					break wait
				}
			case <-ctx.Done():
				tick.Stop()
				return 130
			}
		}
		tick.Stop()
		in := s.Info()
		fmt.Fprintf(stderr, "%s: %s (docs %d, pages %d, sections %d, symbols %d)\n", s.Name, in.Status, in.Stats.Docs, in.Stats.Pages, in.Stats.Sections, in.Stats.Symbols)
	}
	return rc
}

func callCmd(ctx context.Context, m *index.Manager, cfg *config.Config, stdout, stderr io.Writer) int {
	if len(cfg.Args) < 1 {
		fmt.Fprintln(stderr, "usage: cuda-docs-mcp call <tool> '<json-args>' [flags]")
		return 2
	}
	tool, args := cfg.Args[0], json.RawMessage("{}")
	if len(cfg.Args) > 1 {
		args = json.RawMessage(cfg.Args[1])
	}
	var probe struct {
		Source     string `json:"source"`
		FromSource string `json:"from_source"`
		ToSource   string `json:"to_source"`
		Ref        string `json:"ref"`
	}
	json.Unmarshal(args, &probe)
	need := map[string]bool{}
	for _, n := range []string{probe.Source, probe.FromSource, probe.ToSource} {
		if n == "all" {
			for _, s := range m.Sources {
				need[s.Name] = true
			}
		} else if n != "" {
			need[n] = true
		}
	}
	if i := strings.Index(probe.Ref, ":"); i > 0 {
		if _, err := m.Get(probe.Ref[:i]); err == nil {
			need[probe.Ref[:i]] = true
		}
	}
	if len(need) == 0 {
		need[m.Default] = true
	}
	listing := tool == "list_sources" || tool == "refresh"
	if listing {
		need = map[string]bool{}
	}
	m.Start(ctx) // every source starts; only the needed ones are awaited
	if listing {
		for _, s := range m.Sources {
			waitStarted(ctx, s, 3*time.Second)
		}
	}
	for name := range need {
		s, err := m.Get(name)
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 2
		}
		stop := make(chan struct{})
		go func() { // progress to stderr
			t := time.NewTicker(5 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					fmt.Fprintf(stderr, "%s: %s\n", s.Name, s.Info().Status)
				case <-stop:
					return
				}
			}
		}()
		// a source that failed to build never becomes ready: stop waiting once it reports an error
		wctx, cancel := context.WithCancel(ctx)
		go func() {
			for wctx.Err() == nil {
				if in := s.Info(); in.LastError != "" && !s.IsBuilding() && strings.HasPrefix(in.Status, "error") {
					cancel()
					return
				}
				time.Sleep(200 * time.Millisecond)
			}
		}()
		err = s.WaitReady(wctx)
		cancel()
		close(stop)
		if err != nil {
			fmt.Fprintf(stderr, "error: source %s: %s\n", s.Name, s.Info().Status)
			return 1
		}
	}
	out, err := server.CallTool(ctx, m, tool, args)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	fmt.Fprintln(stdout, strings.TrimRight(out, "\n"))
	return 0
}
