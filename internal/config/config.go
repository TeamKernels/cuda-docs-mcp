package config

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type BasicAuth struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// SourceSpec is one configured source (CLI/env/JSON).
type SourceSpec struct {
	Name        string            `json:"name"`
	Location    string            `json:"location"`
	TLSMode     string            `json:"tls_mode"` // auto|verify|insecure
	CACert      string            `json:"ca_cert"`
	BasicAuth   *BasicAuth        `json:"basic_auth"`
	BearerToken string            `json:"bearer_token"`
	Headers     map[string]string `json:"headers"`
	Proxy       string            `json:"proxy"` // URL, "none", or ""
	Concurrency int               `json:"concurrency"`
	RatePerSec  float64           `json:"rate_per_sec"`
	MaxAge      string            `json:"max_age"`
	MaxPages    int               `json:"max_pages"`
}

type Config struct {
	DefaultSource  string       `json:"default_source"`
	CacheDir       string       `json:"cache_dir"`
	Sources        []SourceSpec `json:"sources"`
	Insecure       bool         `json:"-"`
	CACert         string       `json:"-"`
	Proxy          string       `json:"-"`
	NoProxy        bool         `json:"-"`
	Headers        []string     `json:"-"`
	Concurrency    int          `json:"-"`
	Rate           float64      `json:"-"`
	MaxPages       int          `json:"-"`
	MaxAge         string       `json:"-"`
	NoIndexOnStart bool         `json:"-"`
	LogLevel       string       `json:"-"`
	LogFile        string       `json:"-"`
	Command        string       `json:"-"`
	Args           []string     `json:"-"` // positional args after flags (call <tool> <json>)
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

var envRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// ExpandEnv replaces ${VAR} with the environment value.
func ExpandEnv(s string) string {
	return envRe.ReplaceAllStringFunc(s, func(m string) string { return os.Getenv(m[2 : len(m)-1]) })
}

var knownKeys = map[string]bool{"default_source": true, "cache_dir": true, "sources": true}
var knownSrcKeys = map[string]bool{"name": true, "location": true, "tls_mode": true, "ca_cert": true, "basic_auth": true, "bearer_token": true,
	"headers": true, "proxy": true, "concurrency": true, "rate_per_sec": true, "max_age": true, "max_pages": true}

// LoadFile reads the JSON config; unknown keys only warn (via warn).
func LoadFile(path string, warn func(string)) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	for k := range raw {
		if !knownKeys[k] {
			warn("config: unknown key " + strconv.Quote(k))
		}
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	var rs struct {
		Sources []map[string]json.RawMessage `json:"sources"`
	}
	json.Unmarshal(b, &rs)
	for _, s := range rs.Sources {
		for k := range s {
			if !knownSrcKeys[k] {
				warn("config: unknown source key " + strconv.Quote(k))
			}
		}
	}
	for i := range c.Sources {
		s := &c.Sources[i]
		s.Name, s.Location, s.CACert, s.BearerToken, s.Proxy = ExpandEnv(s.Name), ExpandEnv(s.Location), ExpandEnv(s.CACert), ExpandEnv(s.BearerToken), ExpandEnv(s.Proxy)
		if s.BasicAuth != nil {
			s.BasicAuth.User, s.BasicAuth.Password = ExpandEnv(s.BasicAuth.User), ExpandEnv(s.BasicAuth.Password)
		}
		for k, v := range s.Headers {
			s.Headers[k] = ExpandEnv(v)
		}
	}
	c.CacheDir = ExpandEnv(c.CacheDir)
	return &c, nil
}

// Parse builds the effective Config from args and environment. Precedence: flags > env > file > defaults.
func Parse(args []string, stderr io.Writer) (*Config, error) {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "serve", "index", "call", "sources", "version":
			cmd, args = args[0], args[1:]
		default:
			return nil, fmt.Errorf("unknown command %q (serve|index|call|sources|version)", args[0])
		}
	}
	fs := flag.NewFlagSet("cuda-docs-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var srcs, headers multi
	var cfgPath, defSrc, cacheDir, caCert, proxy, maxAge, logLevel, logFile string
	var insecure, noProxy, noIdx bool
	var conc, maxPages int
	var rate float64
	fs.Var(&srcs, "source", "add a source `[NAME=]LOCATION` (repeatable)")
	fs.StringVar(&defSrc, "default-source", os.Getenv("CUDA_DOCS_DEFAULT_SOURCE"), "default source name")
	fs.StringVar(&cfgPath, "config", os.Getenv("CUDA_DOCS_CONFIG"), "JSON config file")
	fs.StringVar(&cacheDir, "cache-dir", "", "cache directory")
	fs.BoolVar(&insecure, "insecure", os.Getenv("CUDA_DOCS_INSECURE") == "1", "skip TLS verification for all sources")
	fs.StringVar(&caCert, "ca-cert", os.Getenv("CUDA_DOCS_CA_CERT"), "extra CA bundle (PEM)")
	fs.StringVar(&proxy, "proxy", "", "explicit proxy URL")
	fs.BoolVar(&noProxy, "no-proxy", false, "disable proxies")
	fs.Var(&headers, "header", "extra header 'K: V' (repeatable)")
	fs.IntVar(&conc, "concurrency", 0, "crawl concurrency")
	fs.Float64Var(&rate, "rate", 0, "requests per second")
	fs.IntVar(&maxPages, "max-pages", 0, "max pages per source")
	fs.StringVar(&maxAge, "max-age", "", "staleness for remote sources (0 = never)")
	fs.BoolVar(&noIdx, "no-index-on-start", false, "don't build in the background")
	fs.StringVar(&logLevel, "log-level", os.Getenv("CUDA_DOCS_LOG_LEVEL"), "debug|info|warn|error")
	fs.StringVar(&logFile, "log-file", "", "also log to this file")
	// flags may follow positional args (call <tool> <json> --source ...): split manually.
	var pos []string
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	c := &Config{}
	if cfgPath != "" {
		fc, err := LoadFile(expandHome(cfgPath), func(m string) { fmt.Fprintln(stderr, "warning:", m) })
		if err != nil {
			return nil, err
		}
		c = fc
	}
	if explicit := len(args) > 0 && !strings.HasPrefix(args[0], "-") && cmd != "serve" || len(pos) == 0; !explicit && len(pos) > 0 {
		switch pos[0] { // command given after the flags: --source X call search '{...}'
		case "serve", "index", "call", "sources", "version":
			cmd, pos = pos[0], pos[1:]
		default:
			return nil, fmt.Errorf("unexpected argument %q (commands: serve|index|call|sources|version)", pos[0])
		}
	}
	c.Command, c.Args = cmd, pos
	if defSrc != "" {
		c.DefaultSource = defSrc
	}
	if cacheDir == "" {
		cacheDir = os.Getenv("CUDA_DOCS_MCP_CACHE")
	}
	if cacheDir != "" {
		c.CacheDir = cacheDir
	}
	if c.CacheDir == "" {
		if d, err := os.UserCacheDir(); err == nil {
			c.CacheDir = filepath.Join(d, "cuda-docs-mcp")
		} else {
			c.CacheDir = filepath.Join(os.TempDir(), "cuda-docs-mcp")
		}
	}
	c.CacheDir = expandHome(c.CacheDir)
	if env := os.Getenv("CUDA_DOCS_SOURCES"); env != "" {
		for _, s := range strings.Split(env, ";") {
			if s = strings.TrimSpace(s); s != "" {
				srcs = append([]string{s}, srcs...)
			}
		}
	}
	for _, s := range srcs {
		name, loc, err := SplitName(s)
		if err != nil {
			return nil, err
		}
		c.Sources = append(c.Sources, SourceSpec{Name: name, Location: loc})
	}
	c.Insecure, c.CACert, c.Proxy, c.NoProxy, c.Headers = insecure, caCert, proxy, noProxy, headers
	c.Concurrency, c.Rate, c.MaxPages, c.MaxAge, c.NoIndexOnStart = conc, rate, maxPages, maxAge, noIdx
	c.LogLevel, c.LogFile = logLevel, logFile
	if len(c.Sources) == 0 {
		c.Sources = []SourceSpec{{Name: "latest", Location: "official"}} // §4.4
	}
	return c, nil
}

// ParseMaxAge parses "0", "7d", "36h" etc.
func ParseMaxAge(s string, def time.Duration) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return def, nil
	}
	if s == "0" {
		return 0, nil
	}
	if d, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseFloat(d, 64)
		return time.Duration(n * float64(24*time.Hour)), err
	}
	return time.ParseDuration(s)
}
