package fetch

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"cuda-docs-mcp/internal/config"
	"cuda-docs-mcp/internal/util"
)

// Opened is a configured source before (lazy) opening.
type Opened struct {
	Name     string
	Spec     config.SourceSpec
	Loc      config.Location
	Kind     string // folder | archive | http
	Remote   bool
	Official bool // official site (latest or versioned)
	Latest   bool // bare "official": follows the moving latest
	Display  string
	Identity string
	Key      string
	MaxAge   time.Duration
	Version  string // cheap, offline version hint ("" if unknown)
	MaxPages int
	Workers  int

	once sync.Once
	src  Source
	err  error
	http *HTTP
}

var titleVerRe = regexp.MustCompile(`CUDA Toolkit Documentation (\d+\.\d+(?:\.\d+)?)`)
var archiveVerRe = regexp.MustCompile(`/archive/(\d+\.\d+(?:\.\d+)?)/`)

// Prepare resolves a spec without touching the network or opening archives.
func Prepare(spec config.SourceSpec, g *config.Config) (*Opened, error) {
	loc, err := config.ParseLocation(spec.Location)
	if err != nil {
		return nil, err
	}
	o := &Opened{Spec: spec, Loc: loc, Official: loc.Official, Latest: loc.Official && loc.Version == ""}
	switch loc.Kind {
	case config.KindDir:
		o.Kind, o.Display = "local folder", loc.Path
		o.Identity = realPath(loc.Path)
		o.Version = folderVersion(loc.Path)
	case config.KindArchive:
		o.Kind, o.Display = "local archive", loc.Path
		o.Identity = realPath(loc.Path)
		o.Version = util.FirstVersion(filepath.Base(loc.Path))
	default:
		o.Kind, o.Remote = "http", true
		o.Display = loc.URL
		if loc.Kind == config.KindHost {
			o.Display = loc.URL
		}
		o.Identity = loc.URL
		if m := archiveVerRe.FindStringSubmatch(loc.URL); m != nil {
			o.Version = m[1]
		}
	}
	o.Key = cacheKey(o.Identity)
	o.MaxPages = firstInt(spec.MaxPages, g.MaxPages, 50000)
	o.Workers = firstInt(spec.Concurrency, g.Concurrency, 0)
	def := time.Duration(0)
	if o.Latest {
		def = 7 * 24 * time.Hour
	}
	ma := spec.MaxAge
	if ma == "" {
		ma = g.MaxAge
	}
	if o.MaxAge, err = config.ParseMaxAge(ma, def); err != nil {
		return nil, fmt.Errorf("source %q: max_age: %v", spec.Name, err)
	}
	o.Name = spec.Name
	return o, nil
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	return p
}

func cacheKey(identity string) string {
	h := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(h[:])[:16]
}

func firstInt(v ...int) int {
	for _, x := range v {
		if x != 0 {
			return x
		}
	}
	return 0
}

func folderVersion(dir string) string {
	root := dir
	if r, err := DetectRoot(dir); err == nil {
		root = r
	}
	if b, err := os.ReadFile(filepath.Join(root, "index.html")); err == nil {
		if len(b) > 16384 {
			b = b[:16384]
		}
		if m := titleVerRe.FindSubmatch(b); m != nil {
			return string(m[1])
		}
	}
	for _, vf := range []string{"cuda-c-programming-guide/VERSION", "cuda-runtime-api/VERSION"} {
		if b, err := os.ReadFile(filepath.Join(root, vf)); err == nil {
			if v := util.FirstVersion(string(b)); v != "" {
				return v
			}
		}
	}
	return util.FirstVersion(filepath.Base(dir))
}

// DefaultName implements §4.2 naming for sources without an explicit name.
func (o *Opened) DefaultName() string {
	switch {
	case o.Latest:
		return "latest"
	case o.Version != "":
		return o.Version
	}
	switch o.Loc.Kind {
	case config.KindDir, config.KindArchive:
		return util.Sanitize(strings.TrimSuffix(filepath.Base(o.Loc.Path), filepath.Ext(o.Loc.Path)))
	}
	h := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(o.Loc.URL, "https://"), "http://"), "/")
	h, _, _ = strings.Cut(h, "/")
	return util.Sanitize(h)
}

// Source opens the underlying source on first use (archives are scanned here, HTTP clients built here).
func (o *Opened) Source(g *config.Config) (Source, error) {
	o.once.Do(func() {
		switch o.Loc.Kind {
		case config.KindDir:
			o.src, o.err = NewLocal(o.Name, o.Loc.Path)
		case config.KindArchive:
			o.src, o.err = NewArchive(o.Name, o.Loc.Path)
		default:
			o.src, o.err = o.openHTTP(g)
		}
	})
	return o.src, o.err
}

// HTTPSource returns the HTTP source when remote (after Source was called).
func (o *Opened) HTTPSource() *HTTP { return o.http }

func (o *Opened) openHTTP(g *config.Config) (Source, error) {
	s := o.Spec
	cfg := HTTPConfig{Name: o.Name, Base: o.Loc.URL, ProbeScheme: o.Loc.Kind == config.KindHost,
		TLSMode: s.TLSMode, CACert: firstStr(s.CACert, g.CACert), Bearer: s.BearerToken, Headers: map[string]string{},
		Proxy: firstStr(s.Proxy, g.Proxy), Concurrency: o.Workers, RatePerSec: s.RatePerSec}
	if cfg.RatePerSec == 0 {
		cfg.RatePerSec = g.Rate
	}
	if cfg.TLSMode == "" && g.Insecure {
		cfg.TLSMode = "insecure"
	}
	if cfg.Proxy == "" && g.NoProxy {
		cfg.Proxy = "none"
	}
	for _, h := range g.Headers {
		if k, v, ok := strings.Cut(h, ":"); ok {
			cfg.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	for k, v := range s.Headers {
		cfg.Headers[k] = v
	}
	if s.BasicAuth != nil {
		cfg.User, cfg.Pass = s.BasicAuth.User, s.BasicAuth.Password
	}
	if o.Loc.User != nil && cfg.User == "" {
		cfg.User = o.Loc.User.Username()
		cfg.Pass, _ = o.Loc.User.Password()
	}
	h, err := NewHTTP(cfg)
	if err != nil {
		return nil, err
	}
	o.http = h
	return h, nil
}

func firstStr(v ...string) string {
	for _, x := range v {
		if x != "" {
			return x
		}
	}
	return ""
}

// Fingerprint returns the change fingerprint of a local source without opening an archive.
func (o *Opened) Fingerprint() (string, error) {
	switch o.Loc.Kind {
	case config.KindArchive:
		return ArchiveFingerprint(o.Loc.Path)
	case config.KindDir:
		l, err := NewLocal(o.Name, o.Loc.Path)
		if err != nil {
			return "", err
		}
		return l.Fingerprint(nil)
	}
	return "", nil
}
