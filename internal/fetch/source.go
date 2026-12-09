// Package fetch provides interchangeable page sources: local folder, archive, HTTP(S) (spec §14).
package fetch

import (
	"context"
	"errors"
	"path"
	"strings"
)

// Page is one fetched file.
type Page struct {
	Body         []byte
	ContentType  string
	ETag         string
	LastModified string
	FinalPath    string // path relative to base after redirects (remote) or the cleaned input
	NotModified  bool   // conditional request answered 304 (Body empty)
}

// Source is implemented by local, archive and HTTP sources.
type Source interface {
	Name() string
	Base() string // display form, no credentials
	Get(ctx context.Context, relPath string) (Page, error)
	List(ctx context.Context) ([]string, error) // in-scope pages; HTTP returns nil (crawl instead)
}

// Fingerprinter is implemented by local sources (folder, archive).
type Fingerprinter interface {
	Fingerprint(ctx context.Context) (string, error)
}

// Conditional is implemented by HTTP sources: GetIf sends If-None-Match / If-Modified-Since and reports NotModified.
type Conditional interface {
	GetIf(ctx context.Context, relPath, etag, lastModified string) (Page, error)
}

var ErrNotFound = errors.New("not found")

const (
	MaxBody       = 64 << 20
	MaxArchiveTot = 4 << 30
)

var excludedSegs = map[string]bool{"_static": true, "_sphinx_design_static": true, "_images": true, "_sources": true,
	"_downloads": true, "search": true, "pdf": true}
var excludedBase = map[string]bool{"search.html": true, "genindex.html": true, "py-modindex.html": true, "check.html": true}

// InScope applies the §7.1 scope rules to a base-relative path (not a directory).
func InScope(rel string) bool {
	l := strings.ToLower(rel)
	if !strings.HasSuffix(l, ".html") && !strings.HasSuffix(l, ".htm") {
		return false
	}
	segs := strings.Split(rel, "/")
	for _, s := range segs[:len(segs)-1] {
		if excludedSegs[s] {
			return false
		}
	}
	return !excludedBase[segs[len(segs)-1]]
}

// CleanRel normalises a relative path and rejects escapes.
func CleanRel(rel string) (string, error) {
	rel = strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(rel, "/") {
		rel = strings.TrimLeft(rel, "/")
	}
	for _, s := range strings.Split(rel, "/") {
		if s == ".." {
			return "", errors.New("path escapes the source base: " + rel)
		}
	}
	c := path.Clean(rel)
	if c == "." {
		c = ""
	}
	return c, nil
}

// seedFile reports whether a non-HTML file is needed for discovery/version detection.
func seedFile(rel string) bool {
	b := path.Base(rel)
	switch b {
	case "objects.inv", "searchindex.js", "htmlFileList.js", "VERSION", "project.json":
		return true
	}
	return false
}
