package index

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"cuda-docs-mcp/internal/crawl"
	"cuda-docs-mcp/internal/fetch"
	"cuda-docs-mcp/internal/parse"
)

// Prior supplies previously fetched raw pages (a partial build or the old index) so they are not refetched.
type Prior interface {
	Raw(path string) (raw []byte, etag, lastMod string, ok bool)
}

type priorDB struct{ db *sql.DB }

// OpenPrior opens an existing index file as a Prior (ParserVersion-independent: only raw bytes and validators are used).
func OpenPrior(file string) (Prior, func(), error) {
	db, err := openDB(file, true, false)
	if err != nil {
		return nil, nil, err
	}
	return &priorDB{db}, func() { db.Close() }, nil
}

func (p *priorDB) Raw(pth string) ([]byte, string, string, bool) {
	var raw []byte
	var etag, lm sql.NullString
	if p.db.QueryRow(`SELECT raw_gz, etag, last_modified FROM pages WHERE path=? AND status='ok' AND raw_gz IS NOT NULL`, pth).Scan(&raw, &etag, &lm) != nil || len(raw) == 0 {
		return nil, "", "", false
	}
	b, err := Gunzip(raw)
	if err != nil {
		return nil, "", "", false
	}
	return b, etag.String, lm.String, true
}

// BuildOpts configures RunBuild.
type BuildOpts struct {
	Src          fetch.Source
	Remote       bool  // keep gzip-compressed raw HTML in the index
	Prior        Prior // optional
	TrustPrior   bool  // reuse prior raw without revalidating (resume, reparse)
	Workers      int
	ParseWorkers int
	MaxPages     int
	Version      string // meta version (detected by the caller)
	BuildID      string
	OnProgress   func(done, total int64)
	SeedPaths    []string // extra start paths
}

// RunBuild crawls src and writes every page through b, then finalizes. ctx cancellation returns ctx.Err()
// after committing the current batch (the caller keeps the partial file).
func RunBuild(ctx context.Context, b *Builder, o BuildOpts) error {
	if o.Workers <= 0 {
		o.Workers = 4
	}
	if o.ParseWorkers <= 0 {
		o.ParseWorkers = 2
	}
	sem := make(chan struct{}, o.ParseWorkers)
	var seedMu sync.Mutex
	seededDocs := map[string]bool{}
	var eng *crawl.Engine

	seedDoc := func(doc string) {
		if doc == "" {
			return
		}
		seedMu.Lock()
		if seededDocs[doc] {
			seedMu.Unlock()
			return
		}
		seededDocs[doc] = true
		seedMu.Unlock()
		var pages []string
		if pg, err := o.Src.Get(ctx, doc+"/objects.inv"); err == nil {
			if ents, err := crawl.ParseInv(pg.Body); err == nil {
				var inv []InvEntry
				seenPage := map[string]bool{}
				for _, e := range ents {
					pp := crawl.Join(doc, e.Page())
					if !seenPage[pp] {
						seenPage[pp] = true
						pages = append(pages, pp)
					}
					d, _, _ := strings.Cut(e.Role, ":")
					if d == "c" || d == "cpp" || d == "std" && strings.HasSuffix(e.Role, ":label") {
						inv = append(inv, InvEntry{Name: e.Name, Role: e.Role, Page: pp, Anchor: e.Anchor()})
					}
				}
				b.mu.Lock()
				err := b.begin()
				if err == nil {
					for _, e := range inv {
						if _, err = b.ex(`INSERT INTO inv(doc,name,role,page,anchor) VALUES(?,?,?,?,?)`, doc, e.Name, e.Role, e.Page, e.Anchor); err != nil {
							break
						}
					}
				}
				b.mu.Unlock()
				if err != nil {
					slog.Warn("inventory write failed", "doc", doc, "err", err)
				}
			} else {
				slog.Debug("objects.inv unreadable", "doc", doc, "err", err)
			}
		}
		if pg, err := o.Src.Get(ctx, doc+"/searchindex.js"); err == nil {
			for _, d := range crawl.ParseDocnames(pg.Body) {
				pages = append(pages, crawl.Join(doc, d+".html"))
			}
		}
		for _, p := range pages {
			eng.Add(p)
		}
	}

	handle := func(ctx context.Context, p string) ([]string, error) {
		seedDoc(crawl.DocDir(p))
		var pg fetch.Page
		var err error
		reused := false
		if o.Prior != nil {
			if raw, etag, lm, ok := o.Prior.Raw(p); ok {
				if o.TrustPrior {
					pg, reused = fetch.Page{Body: raw, ETag: etag, LastModified: lm, FinalPath: p}, true
				} else if cg, ok := o.Src.(fetch.Conditional); ok {
					if pg, err = cg.GetIf(ctx, p, etag, lm); err == nil && pg.NotModified {
						pg, reused = fetch.Page{Body: raw, ETag: etag, LastModified: lm, FinalPath: p}, true
					}
				}
			}
		}
		if !reused && err == nil {
			pg, err = o.Src.Get(ctx, p)
		}
		if err != nil {
			if errors.Is(err, fetch.ErrNotFound) {
				return nil, nil // dangling link
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			b.AddPage(&Parsed{Path: p, Status: "error", Err: err.Error()}, false)
			return nil, err
		}
		final := p
		if pg.FinalPath != "" && pg.FinalPath != p && fetch.InScope(pg.FinalPath) {
			final = pg.FinalPath
		}
		sem <- struct{}{}
		parsed, perr := parse.Parse(final, pg.Body)
		<-sem
		item := &Parsed{Path: final, ETag: pg.ETag, LastMod: pg.LastModified}
		if o.Remote {
			item.Raw = pg.Body
		}
		if perr != nil {
			item.Status, item.Err = "error", perr.Error()
			slog.Warn("page parse failed", "path", final, "err", perr)
			b.AddPage(item, false)
			return nil, perr
		}
		item.Status, item.Page = "ok", parsed
		if err := b.AddPage(item, false); err != nil {
			return nil, err
		}
		if o.OnProgress != nil && eng != nil {
			st := eng.Progress()
			o.OnProgress(st.Done, st.Total)
		}
		return parsed.Hrefs, nil
	}

	eng = &crawl.Engine{Workers: o.Workers, MaxPages: o.MaxPages, Handle: handle}
	// start set: base index, a listing (local/archive), seed files
	start := []string{"index.html"}
	if l, err := o.Src.List(ctx); err == nil {
		start = append(start, l...)
	}
	if pg, err := o.Src.Get(ctx, "search/htmlFileList.js"); err == nil {
		start = append(start, crawl.ParseHTMLFileList(pg.Body)...)
	}
	start = append(start, o.SeedPaths...)
	eng.Run(ctx, start)
	if err := b.Flush(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	slog.Info("crawl finished", "pages", eng.Progress().Done)
	return b.Finalize(FinalizeInfo{Version: o.Version, BuildID: o.BuildID})
}

// ReparseFrom rebuilds b from the raw pages stored in a prior index (parser/schema version change, remote sources).
func ReparseFrom(ctx context.Context, b *Builder, prior string, version, buildID string) error {
	db, err := openDB(prior, true, false)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT path, raw_gz, etag, last_modified FROM pages WHERE status='ok' AND raw_gz IS NOT NULL`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var p string
		var raw []byte
		var etag, lm sql.NullString
		if err := rows.Scan(&p, &raw, &etag, &lm); err != nil {
			return err
		}
		body, err := Gunzip(raw)
		if err != nil {
			continue
		}
		it := &Parsed{Path: p, Raw: body, ETag: etag.String, LastMod: lm.String}
		if pg, perr := parse.Parse(p, body); perr == nil {
			it.Status, it.Page = "ok", pg
		} else {
			it.Status, it.Err = "error", perr.Error()
		}
		if err := b.AddPage(it, false); err != nil {
			return err
		}
	}
	// inventory rows are not derivable from page HTML: copy them
	irows, err := db.Query(`SELECT doc,name,role,page,anchor FROM inv`)
	if err == nil {
		b.mu.Lock()
		if b.begin() == nil {
			for irows.Next() {
				var d, n, r, pg, a string
				irows.Scan(&d, &n, &r, &pg, &a)
				b.ex(`INSERT INTO inv(doc,name,role,page,anchor) VALUES(?,?,?,?,?)`, d, n, r, pg, a)
			}
		}
		b.mu.Unlock()
		irows.Close()
	}
	if err := b.Flush(); err != nil {
		return err
	}
	return b.Finalize(FinalizeInfo{Version: version, BuildID: buildID})
}

// FetchOne fetches, parses and stores a single page (on-demand reads while a build runs).
func FetchOne(ctx context.Context, b *Builder, src fetch.Source, remote bool, p string) error {
	pg, err := src.Get(ctx, p)
	if err != nil {
		return err
	}
	parsed, perr := parse.Parse(p, pg.Body)
	if perr != nil {
		return perr
	}
	it := &Parsed{Path: p, Page: parsed, Status: "ok", ETag: pg.ETag, LastMod: pg.LastModified}
	if remote {
		it.Raw = pg.Body
	}
	return b.AddPage(it, true)
}
