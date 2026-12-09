package index

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"

	"cuda-docs-mcp/internal/config"
	"cuda-docs-mcp/internal/fetch"
	"cuda-docs-mcp/internal/parse"
	"cuda-docs-mcp/internal/util"
)

// Meta is persisted as meta.json next to index.sqlite (§8.1).
type Meta struct {
	Base          string `json:"base"`
	Version       string `json:"version"`
	Scheme        string `json:"scheme,omitempty"`
	TLS           string `json:"tls,omitempty"`
	SchemaVersion int    `json:"schema_version"`
	ParserVersion int    `json:"parser_version"`
	BuiltAt       int64  `json:"built_at"`
	BuildID       string `json:"build_id"`
	Status        string `json:"status"` // ready | building | error
	LastError     string `json:"last_error,omitempty"`
	Fingerprint   string `json:"fingerprint,omitempty"`
	Docs          int    `json:"docs"`
	Pages         int    `json:"pages"`
	Sections      int    `json:"sections"`
	Symbols       int    `json:"symbols"`
	ResolvedBase  string `json:"resolved_base,omitempty"`
}

// Manager owns all sources.
type Manager struct {
	Cfg     *config.Config
	Sources []*Source
	Default string
}

// Source is one configured source with its index lifecycle.
type Source struct {
	*fetch.Opened
	m   *Manager
	dir string

	swap   sync.RWMutex // tool calls hold RLock for their duration; an index swap takes Lock (never take mu first)
	mu     sync.RWMutex // protects the fields below; never held across calls
	db     *DB
	mem    *Builder // in-memory on-demand database (no index yet and not building)
	bld    *Builder // this process's active builder
	meta   Meta
	status string // starting | ready | building | waiting | error
	errMsg string
	done   atomic.Int64
	total  atomic.Int64

	startOnce sync.Once
	building  atomic.Bool
	ready     chan struct{} // closed once the first usable complete index is open
	readyOnce sync.Once
	cancelMu  sync.Mutex
	cancel    context.CancelFunc
	rootCtx   context.Context
	srcOnce   sync.Once
	src       fetch.Source
	srcErr    error
}

// NewManager prepares every source (no network, no archive scanning).
func NewManager(cfg *config.Config) (*Manager, error) {
	m := &Manager{Cfg: cfg}
	used := map[string]bool{}
	for _, spec := range cfg.Sources {
		o, err := fetch.Prepare(spec, cfg)
		if err != nil {
			return nil, err
		}
		name := spec.Name
		if name == "" {
			name = o.DefaultName()
		}
		if !config.ValidName(name) {
			return nil, fmt.Errorf("invalid source name %q (allowed: [A-Za-z0-9._-]{1,32}, not reserved)", name)
		}
		base, n := name, 1
		for used[name] {
			n++
			name = fmt.Sprintf("%s-%d", base, n)
		}
		used[name] = true
		o.Name = name
		s := &Source{Opened: o, m: m, dir: filepath.Join(cfg.CacheDir, o.Key), status: "starting", ready: make(chan struct{})}
		m.Sources = append(m.Sources, s)
	}
	m.Default = m.Sources[0].Name
	if cfg.DefaultSource != "" {
		if _, err := m.Get(cfg.DefaultSource); err != nil {
			return nil, fmt.Errorf("--default-source: %w", err)
		}
		m.Default = cfg.DefaultSource
	}
	return m, nil
}

// Names lists source names.
func (m *Manager) Names() []string {
	var n []string
	for _, s := range m.Sources {
		n = append(n, s.Name)
	}
	return n
}

// Get returns a source by name ("" = default).
func (m *Manager) Get(name string) (*Source, error) {
	if name == "" {
		name = m.Default
	}
	for _, s := range m.Sources {
		if s.Name == name {
			return s, nil
		}
	}
	return nil, fmt.Errorf("unknown source %q; configured sources: %s", name, strings.Join(m.Names(), ", "))
}

// Start launches the background lifecycle of every source (returns immediately).
func (m *Manager) Start(ctx context.Context) {
	for _, s := range m.Sources {
		s.Start(ctx)
	}
}

// Start begins opening/building this source in the background (idempotent).
func (s *Source) Start(ctx context.Context) {
	s.startOnce.Do(func() {
		s.rootCtx = ctx
		go s.run(ctx)
	})
}

// StartIfNeeded is the lazy variant used with --no-index-on-start.
func (s *Source) StartIfNeeded(ctx context.Context) { s.Start(s.m.rootContext(ctx)) }

func (m *Manager) rootContext(ctx context.Context) context.Context { return ctx }

func (s *Source) setStatus(st string) { s.mu.Lock(); s.status = st; s.mu.Unlock() }

func (s *Source) opened() (fetch.Source, error) {
	s.srcOnce.Do(func() { s.src, s.srcErr = s.Opened.Source(s.m.Cfg) })
	return s.src, s.srcErr
}

func (s *Source) metaPath() string { return filepath.Join(s.dir, "meta.json") }
func (s *Source) idxPath() string  { return filepath.Join(s.dir, "index.sqlite") }

func (s *Source) readMeta() (Meta, bool) {
	var mt Meta
	b, err := os.ReadFile(s.metaPath())
	if err != nil || json.Unmarshal(b, &mt) != nil {
		return mt, false
	}
	return mt, true
}

func (s *Source) writeMeta(mt Meta) error {
	b, _ := json.MarshalIndent(mt, "", "  ")
	tmp := s.metaPath() + ".tmp-" + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.metaPath())
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// run implements the §8.4 startup logic.
func (s *Source) run(ctx context.Context) {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		s.fail(fmt.Errorf("cache dir: %w", err))
		return
	}
	mt, hasMeta := s.readMeta()
	mode := "" // fresh | rebuild | refresh | reparse | resume
	if hasMeta && fileExists(s.idxPath()) {
		if db, err := OpenRead(s.idxPath()); err == nil {
			s.setDB(db, mt)
			versionsOK := mt.SchemaVersion == SchemaVersion && mt.ParserVersion == parse.ParserVersion
			switch {
			case !versionsOK && s.Remote:
				mode = "reparse"
			case !versionsOK:
				mode = "rebuild"
			case !s.Remote:
				if fp, err := s.Opened.Fingerprint(); err == nil && fp != mt.Fingerprint {
					mode = "rebuild"
					slog.Info("local source changed; rebuilding index", "source", s.Name)
				}
			case s.MaxAge > 0 && time.Since(time.Unix(mt.BuiltAt, 0)) > s.MaxAge:
				mode = "refresh"
				slog.Info("index is stale; refreshing in the background", "source", s.Name)
			}
		} else {
			slog.Warn("existing index unreadable; rebuilding", "source", s.Name, "err", err)
			mode = "fresh"
		}
	} else {
		mode = "fresh"
		if s.Remote && fileExists(s.idxPath()+".partial") {
			mode = "resume"
		}
	}
	if mode == "" {
		return
	}
	s.build(ctx, mode)
}

func (s *Source) fail(err error) {
	slog.Error("source failed", "source", s.Name, "err", err)
	s.mu.Lock()
	s.errMsg = err.Error()
	if s.db == nil {
		s.status = "error"
	}
	s.mu.Unlock()
}

// setDB installs a finished index as the active database.
func (s *Source) setDB(db *DB, mt Meta) {
	s.swap.Lock()
	s.mu.Lock()
	old := s.db
	s.db, s.meta, s.status = db, mt, "ready"
	if s.bld == nil {
		s.errMsg = ""
	}
	s.mem = nil
	s.mu.Unlock()
	if old != nil && old != db {
		old.Close()
	}
	s.swap.Unlock()
	s.readyOnce.Do(func() { close(s.ready) })
}

// resolveBase handles official:<X.Y> patch probing and scheme probing for scheme-less hosts.
func (s *Source) resolveBase(ctx context.Context) (fetch.Source, string, error) {
	src, err := s.opened()
	if err != nil {
		return nil, "", err
	}
	h := s.Opened.HTTPSource()
	if h == nil {
		return src, "", nil
	}
	if s.Loc.Probe {
		for i := 0; i <= 9; i++ {
			cand := strings.TrimSuffix(s.Loc.URL, "/") + "." + strconv.Itoa(i) + "/"
			probe, err := fetch.NewHTTP(fetch.HTTPConfig{Name: s.Name, Base: cand, TLSMode: "verify", Proxy: s.Spec.Proxy})
			if err != nil {
				continue
			}
			if _, err := probe.Get(ctx, "index.html"); err == nil {
				s.Loc.URL = cand
				s.Opened.Version = strings.Trim(strings.TrimPrefix(cand, config.OfficialBase+"archive/"), "/")
				s.Spec.Location = cand
				s.Opened.Loc.Probe = false
				// rebuild the real source on the resolved base
				s.srcOnce = sync.Once{}
				s.Opened = rebased(s.Opened, cand)
				src, err = s.opened()
				if err != nil {
					return nil, "", err
				}
				slog.Info("resolved official version", "source", s.Name, "base", cand)
				break
			}
		}
		if s.Loc.Probe {
			return nil, "", fmt.Errorf("official:%s: no patch release answered at %s0 … %s9", s.Opened.Loc.Version, s.Loc.URL, s.Loc.URL)
		}
		h = s.Opened.HTTPSource()
	}
	scheme, err := h.Probe(ctx)
	if err != nil {
		return nil, "", err
	}
	return src, scheme, nil
}

func rebased(o *fetch.Opened, base string) *fetch.Opened {
	n, err := fetch.Prepare(config.SourceSpec{Name: o.Name, Location: base, TLSMode: o.Spec.TLSMode, CACert: o.Spec.CACert, BasicAuth: o.Spec.BasicAuth,
		BearerToken: o.Spec.BearerToken, Headers: o.Spec.Headers, Proxy: o.Spec.Proxy, Concurrency: o.Spec.Concurrency, RatePerSec: o.Spec.RatePerSec,
		MaxAge: o.Spec.MaxAge, MaxPages: o.Spec.MaxPages}, &config.Config{})
	if err != nil {
		return o
	}
	n.Name, n.Key = o.Name, o.Key
	return n
}

// build runs a build under the cross-process lock. Only the lock holder builds.
func (s *Source) build(ctx context.Context, mode string) {
	if !s.building.CompareAndSwap(false, true) {
		return
	}
	defer s.building.Store(false)
	lock := flock.New(filepath.Join(s.dir, "build.lock"))
	for {
		ok, err := lock.TryLock()
		if err != nil {
			s.fail(fmt.Errorf("lock: %w", err))
			return
		}
		if ok {
			break
		}
		if !s.waitForOther(ctx) {
			return // another process finished the build, or we are shutting down
		}
	}
	defer lock.Unlock()
	if mode == "fresh" && fileExists(s.idxPath()) && s.currentDB() == nil { // another process may have finished meanwhile
		if mt, ok := s.readMeta(); ok && mt.Status == "ready" {
			if db, err := OpenRead(s.idxPath()); err == nil {
				s.setDB(db, mt)
				return
			}
		}
	}
	bctx, cancel := context.WithCancel(ctx)
	s.cancelMu.Lock()
	s.cancel = cancel
	s.cancelMu.Unlock()
	defer cancel()
	if err := s.doBuild(bctx, mode); err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		s.fail(err)
		if mt, ok := s.readMeta(); ok {
			mt.LastError = err.Error()
			s.writeMeta(mt)
		}
	}
}

func (s *Source) currentDB() *DB { s.mu.RLock(); defer s.mu.RUnlock(); return s.db }

// waitForOther polls meta.json every 5 s while another process builds. It returns true when the lock is free again.
func (s *Source) waitForOther(ctx context.Context) bool {
	s.mu.Lock()
	if s.db == nil {
		s.status = "waiting"
	}
	known := s.meta.BuildID
	s.mu.Unlock()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
		if mt, ok := s.readMeta(); ok && mt.Status == "ready" && mt.BuildID != known && fileExists(s.idxPath()) {
			if db, err := OpenRead(s.idxPath()); err == nil {
				s.setDB(db, mt)
				return false
			}
		}
		lk := flock.New(filepath.Join(s.dir, "build.lock"))
		if ok, _ := lk.TryLock(); ok {
			lk.Unlock()
			return true // holder is gone: take over
		}
	}
}

func (s *Source) doBuild(ctx context.Context, mode string) error {
	start := time.Now()
	src, scheme, err := s.resolveBase(ctx)
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "index.sqlite.tmp-"+strconv.Itoa(os.Getpid()))
	for _, suf := range []string{"", "-wal", "-shm", "-journal"} {
		os.Remove(tmp + suf)
	}
	b, err := NewBuilder(tmp, true)
	if err != nil {
		return err
	}
	bid := strconv.FormatInt(time.Now().UnixNano(), 36)
	s.mu.Lock()
	s.bld = b
	s.status = "building"
	s.done.Store(0)
	s.total.Store(0)
	hadDB := s.db != nil
	s.mu.Unlock()
	var reader *DB
	if !hadDB { // serve the indexed subset while building
		if reader, err = OpenRead(tmp); err == nil {
			s.mu.Lock()
			s.db = reader
			s.mu.Unlock()
		}
	}
	finish := func() {
		s.mu.Lock()
		s.bld = nil
		s.mu.Unlock()
	}
	slog.Info("index build started", "source", s.Name, "mode", mode, "location", s.Display)

	var runErr error
	switch mode {
	case "reparse":
		runErr = ReparseFrom(ctx, b, s.idxPath(), "", bid)
	default:
		opts := BuildOpts{Src: src, Remote: s.Remote, Workers: s.Workers, MaxPages: s.MaxPages, BuildID: bid,
			OnProgress: func(d, t int64) { s.done.Store(d); s.total.Store(t) }}
		var closePrior func()
		switch {
		case mode == "resume":
			if pr, c, err := OpenPrior(s.idxPath() + ".partial"); err == nil {
				opts.Prior, opts.TrustPrior, closePrior = pr, true, c
			}
		case mode == "refresh" && s.Remote:
			if pr, c, err := OpenPrior(s.idxPath()); err == nil {
				opts.Prior, closePrior = pr, c
			}
		}
		runErr = RunBuild(ctx, b, opts)
		if closePrior != nil {
			closePrior()
		}
	}
	if runErr != nil {
		// keep the partial index of a cancelled remote build so the next start can resume
		if reader != nil {
			s.mu.Lock()
			s.db = nil
			s.mu.Unlock()
			reader.Close()
		}
		b.Close()
		finish()
		if errors.Is(runErr, context.Canceled) && s.Remote {
			os.Rename(tmp, s.idxPath()+".partial")
		} else {
			os.Remove(tmp)
		}
		s.mu.Lock()
		if s.db == nil {
			s.status = "starting"
		} else {
			s.status = "ready"
		}
		s.mu.Unlock()
		return runErr
	}
	// detect the version while the DB is still open for writing
	ver := s.detectVersion(ctx, b, src)
	b.DB().Exec(`INSERT OR REPLACE INTO meta(k,v) VALUES('version',?)`, ver)
	st := FromSQL(b.DB(), tmp).Stats()
	fp := ""
	if !s.Remote {
		fp, _ = s.Opened.Fingerprint()
	}
	// swap: take the write lock so no tool call is mid-query on the old file (Windows cannot rename over open files)
	s.swap.Lock()
	defer s.swap.Unlock()
	s.mu.Lock()
	old := s.db
	s.db = nil
	if old != nil {
		old.Close()
	}
	b.Close()
	s.bld = nil
	if err := os.Rename(tmp, s.idxPath()); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("install index: %w", err)
	}
	os.Remove(s.idxPath() + ".partial")
	mt := Meta{Base: s.Display, Version: ver, Scheme: scheme, SchemaVersion: SchemaVersion, ParserVersion: parse.ParserVersion, BuiltAt: time.Now().Unix(),
		BuildID: bid, Status: "ready", Fingerprint: fp, Docs: st.Docs, Pages: st.Pages, Sections: st.Sections, Symbols: st.Symbols, ResolvedBase: s.Loc.URL}
	if h := s.Opened.HTTPSource(); h != nil {
		mt.TLS = h.TLSStatus()
	}
	db, err := OpenRead(s.idxPath())
	if err != nil {
		s.mu.Unlock()
		return err
	}
	s.db, s.meta, s.status, s.errMsg = db, mt, "ready", ""
	s.mu.Unlock()
	s.readyOnce.Do(func() { close(s.ready) })
	if err := s.writeMeta(mt); err != nil {
		slog.Warn("meta.json write failed", "err", err)
	}
	slog.Info("index build finished", "source", s.Name, "pages", st.Pages, "sections", st.Sections, "symbols", st.Symbols, "took", time.Since(start).Round(time.Millisecond))
	return nil
}

var (
	titleVerRe   = regexp.MustCompile(`CUDA Toolkit Documentation\s+(\d+\.\d+(?:\.\d+)?)`)
	archiveVerRe = regexp.MustCompile(`/archive/(\d+\.\d+(?:\.\d+)?)/`)
)

// detectVersion implements §4.3 in order.
func (s *Source) detectVersion(ctx context.Context, b *Builder, src fetch.Source) string {
	var title string
	b.DB().QueryRow(`SELECT title FROM pages WHERE path='index.html'`).Scan(&title)
	if m := titleVerRe.FindStringSubmatch(title); m != nil {
		return m[1]
	}
	rows, err := b.DB().Query(`SELECT id FROM docs WHERE id!='_root' ORDER BY ord LIMIT 6`)
	if err == nil {
		var docs []string
		for rows.Next() {
			var d string
			rows.Scan(&d)
			docs = append(docs, d)
		}
		rows.Close()
		for _, d := range docs {
			if pg, err := src.Get(ctx, d+"/VERSION"); err == nil {
				if v := util.FirstVersion(string(pg.Body)); v != "" {
					return v
				}
			}
			if pg, err := src.Get(ctx, d+"/project.json"); err == nil {
				var pj struct{ Version string }
				if json.Unmarshal(pg.Body, &pj) == nil && util.FirstVersion(pj.Version) != "" {
					return util.FirstVersion(pj.Version)
				}
			}
		}
	}
	if m := archiveVerRe.FindStringSubmatch(s.Loc.URL); m != nil {
		return m[1]
	}
	if s.Loc.Path != "" {
		if v := util.FirstVersion(filepath.Base(s.Loc.Path)); v != "" {
			return v
		}
	}
	return "?"
}

// Version returns the detected version ("?" when unknown).
func (s *Source) VersionString() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch {
	case s.meta.Version != "":
		return s.meta.Version
	case s.Opened.Version != "":
		return s.Opened.Version
	}
	return "?"
}

// Shutdown cancels a running build (it keeps its partial index) and closes handles.
func (m *Manager) Shutdown() {
	for _, s := range m.Sources {
		s.cancelMu.Lock()
		if s.cancel != nil {
			s.cancel()
		}
		s.cancelMu.Unlock()
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	for _, s := range m.Sources {
		for s.building.Load() && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// ---- tool-facing API ----

// Acquire returns the active database; the caller must call release when done (it blocks index swaps).
func (s *Source) Acquire(ctx context.Context) (*DB, func(), error) {
	s.swap.RLock()
	s.mu.RLock()
	db, st, em := s.db, s.status, s.errMsg
	s.mu.RUnlock()
	if db == nil {
		if st == "waiting" || st == "starting" && em == "" {
			if mdb := s.memDB(); mdb != nil {
				return mdb, s.swap.RUnlock, nil
			}
		}
		s.swap.RUnlock()
		if em != "" {
			return nil, nil, fmt.Errorf("index for source %q failed: %s", s.Name, em)
		}
		return nil, nil, fmt.Errorf("index for source %q is not ready yet (%s); retry shortly or call list_sources", s.Name, s.Info().Status)
	}
	return db, s.swap.RUnlock, nil
}

func (s *Source) memDB() *DB {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db
	}
	if s.mem == nil {
		b, err := NewBuilder(":memory:", false)
		if err != nil {
			return nil
		}
		s.mem = b
	}
	s.db = FromSQL(s.mem.DB(), ":memory:")
	return s.db
}

// WaitReady blocks until a complete index is open (CLI use) or ctx ends.
func (s *Source) WaitReady(ctx context.Context) error {
	select {
	case <-s.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitProgress waits up to max for at least frac of the pages to be indexed (first search during a build).
func (s *Source) WaitProgress(ctx context.Context, frac float64, max time.Duration) {
	deadline := time.After(max)
	for {
		if !s.IsBuilding() {
			return
		}
		d, t := s.done.Load(), s.total.Load()
		if t > 0 && float64(d)/float64(t) >= frac {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline:
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// IsBuilding reports whether the index is still being built (by this or another process).
func (s *Source) IsBuilding() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.status == "building" || s.status == "waiting"
}

// BuildingNote is the §8.4 warning prefix for search output ("" when the index is complete).
func (s *Source) BuildingNote() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch s.status {
	case "building":
		d, t := s.done.Load(), s.total.Load()
		pct := 0
		if t > 0 {
			pct = int(100 * d / t)
		}
		if s.db != nil && !s.hasCompleteLocked() || s.bld != nil && s.meta.BuildID == "" {
			return fmt.Sprintf("⚠ Index for %s is building: %d/%d pages (%d%%). Results may be incomplete.\n\n", s.Name, d, t, pct)
		}
	case "waiting":
		return fmt.Sprintf("⚠ Index for %s is building in another process; only on-demand pages are available. Results may be incomplete.\n\n", s.Name)
	}
	return ""
}

func (s *Source) hasCompleteLocked() bool { return s.meta.BuildID != "" }

func (s *Source) statusLocked() string {
	switch s.status {
	case "building":
		d, t := s.done.Load(), s.total.Load()
		if t == 0 {
			return "building: discovering pages"
		}
		return fmt.Sprintf("building %s/%s pages (%d%%)", comma(d), comma(t), 100*d/t)
	case "waiting":
		return "building (by another process)"
	case "error":
		return "error: " + s.errMsg
	case "ready":
		if s.bld != nil {
			d, t := s.done.Load(), s.total.Load()
			if t > 0 {
				return fmt.Sprintf("ready (refreshing %s/%s pages)", comma(d), comma(t))
			}
			return "ready (refreshing)"
		}
		return "ready"
	}
	return "starting"
}

func comma(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// SourceInfo is the snapshot used by list_sources.
type SourceInfo struct {
	Name, Kind, Display, Version, Status, TLS, LastError string
	Stats                                                Stats
	BuiltAt                                              time.Time
	IsDefault                                            bool
}

func (s *Source) Info() SourceInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	in := SourceInfo{Name: s.Name, Kind: s.Opened.Kind, Display: s.Display, Status: s.statusLocked(), LastError: s.errMsg, IsDefault: s.Name == s.m.Default}
	in.Version = s.meta.Version
	if in.Version == "" {
		in.Version = s.Opened.Version
	}
	if in.Version == "" {
		in.Version = "?"
	}
	if h := s.Opened.HTTPSource(); h != nil {
		in.TLS = h.TLSStatus()
	} else if s.meta.TLS != "" {
		in.TLS = s.meta.TLS
	}
	if s.db != nil {
		in.Stats = s.db.Stats()
	}
	if s.meta.BuiltAt > 0 {
		in.BuiltAt = time.Unix(s.meta.BuiltAt, 0)
	}
	return in
}

// Refresh starts a background re-index (§9.12). It returns a one-line message.
func (s *Source) Refresh(full bool) string {
	if s.building.Load() {
		return fmt.Sprintf("A build for %s is already running; check list_sources for progress.", s.Name)
	}
	ctx := s.rootCtx
	if ctx == nil {
		ctx = context.Background()
	}
	mode := "refresh"
	if full || !s.Remote {
		mode = "rebuild"
	}
	if full && s.Remote {
		os.Remove(s.idxPath() + ".partial")
	}
	s.startOnce.Do(func() { s.rootCtx = ctx })
	go s.build(ctx, mode)
	return fmt.Sprintf("Refresh started for %s; check list_sources for progress.", s.Name)
}

// ErrNotIndexed is returned by EnsurePage when the page cannot be fetched.
var ErrNotIndexed = errors.New("page not found in source")

// EnsurePage fetches and indexes one page on demand while a build is running or no index exists (§8.4).
func (s *Source) EnsurePage(ctx context.Context, page string) error {
	if !fetch.InScope(page) {
		return ErrNotIndexed
	}
	s.mu.RLock()
	db, bld, mem := s.db, s.bld, s.mem
	complete := s.meta.BuildID != "" && s.status == "ready"
	s.mu.RUnlock()
	if db != nil && db.HasPage(page) {
		return nil
	}
	if complete && bld == nil {
		return ErrNotIndexed
	}
	src, err := s.opened()
	if err != nil {
		return err
	}
	target := bld
	if target == nil {
		if mem == nil {
			if s.memDB() == nil {
				return ErrNotIndexed
			}
			s.mu.RLock()
			mem = s.mem
			s.mu.RUnlock()
		}
		target = mem
	}
	if err := FetchOne(ctx, target, src, s.Remote, page); err != nil {
		if errors.Is(err, fetch.ErrNotFound) {
			return ErrNotIndexed
		}
		return err
	}
	return nil
}
