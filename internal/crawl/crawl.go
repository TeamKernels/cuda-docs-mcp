package crawl

import (
	"context"
	"log/slog"
	"path"
	"strings"
	"sync"
	"sync/atomic"

	"cuda-docs-mcp/internal/fetch"
)

// Item is the outcome for one page path handed to the Handler.
type Item struct {
	Path string
	Err  error
}

// Handler processes one page path: it fetches/parses it and returns the page's internal hrefs to follow.
type Handler func(ctx context.Context, p string) (hrefs []string, err error)

// Stats reports crawl progress.
type Stats struct{ Done, Total int64 }

// Engine runs a bounded BFS over page paths.
type Engine struct {
	Workers  int
	MaxPages int
	Handle   Handler
	OnError  func(p string, err error)

	seen    sync.Map
	done    atomic.Int64
	total   atomic.Int64
	queue   chan string
	pending sync.WaitGroup
}

func (e *Engine) Progress() Stats { return Stats{e.done.Load(), e.total.Load()} }

// Seen reports whether p has been enqueued.
func (e *Engine) Seen(p string) bool { _, ok := e.seen.Load(p); return ok }

// Add enqueues a page path. It may be called before Run and from inside the Handler.
func (e *Engine) Add(p string) {
	if !fetch.InScope(p) {
		return
	}
	if _, loaded := e.seen.LoadOrStore(p, true); loaded {
		return
	}
	if e.MaxPages > 0 && e.total.Load() >= int64(e.MaxPages) {
		return
	}
	e.total.Add(1)
	e.pending.Add(1)
	select {
	case e.queue <- p:
	default:
		go func() { e.queue <- p }()
	}
}

// Run crawls from the given start paths until the frontier is empty or ctx is cancelled.
func (e *Engine) Run(ctx context.Context, start []string) {
	if e.Workers <= 0 {
		e.Workers = 4
	}
	e.queue = make(chan string, 1<<16)
	for _, p := range start {
		e.Add(p)
	}
	var wg sync.WaitGroup
	for i := 0; i < e.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range e.queue {
				if ctx.Err() == nil {
					hrefs, err := e.Handle(ctx, p)
					if err != nil {
						if e.OnError != nil {
							e.OnError(p, err)
						} else {
							slog.Debug("crawl: page failed", "path", p, "err", err)
						}
					}
					for _, h := range hrefs {
						e.Add(h)
					}
				}
				e.done.Add(1)
				e.pending.Done()
			}
		}()
	}
	e.pending.Wait()
	close(e.queue)
	wg.Wait()
}

// DocDir returns the doc id of a path (first segment) or "" for base-level pages.
func DocDir(p string) string {
	if i := strings.Index(p, "/"); i > 0 {
		return p[:i]
	}
	return ""
}

// Join resolves a doc-relative URI against the doc directory.
func Join(doc, uri string) string { return path.Join(doc, uri) }
