// Package config parses flags, env and the JSON config, and source locations (spec §4, §10).
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type Kind string

const (
	KindURL     Kind = "url"  // http(s) with explicit scheme
	KindHost    Kind = "host" // scheme-less host[:port][/path]; scheme probed at fetch time
	KindDir     Kind = "dir"
	KindArchive Kind = "archive"
)

// Location is a parsed source location.
type Location struct {
	Kind     Kind
	URL      string // remote base URL (always ends with '/'), without userinfo; for KindHost it has no scheme ("host:port/path/")
	User     *url.Userinfo
	Path     string // local dir or archive file (absolute)
	Official bool   // official site or its versioned archive
	Version  string // for official:<ver>
	Probe    bool   // official:<X.Y> needs patch-level probing
}

var (
	stat        = os.Stat
	nameRe      = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
	namePrefix  = regexp.MustCompile(`^([A-Za-z0-9._-]{1,32})=(.+)$`)
	winPathRe   = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	hostRe      = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?)(:\d{1,5})?(/.*)?$`)
	officialVer = regexp.MustCompile(`^\d+\.\d+(\.\d+)?$`)
	reserved    = map[string]bool{"api": true, "http": true, "https": true, "file": true, "official": true, "all": true}
)

const OfficialBase = "https://docs.nvidia.com/cuda/"

var ArchiveExts = []string{".zip", ".tar", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar.zst", ".tzst"}

func IsArchiveName(p string) bool {
	l := strings.ToLower(p)
	for _, e := range ArchiveExts {
		if strings.HasSuffix(l, e) {
			return true
		}
	}
	return false
}

// SplitName separates an optional NAME= prefix from a location and validates the name.
func SplitName(s string) (name, loc string, err error) {
	if m := namePrefix.FindStringSubmatch(s); m != nil {
		if reserved[strings.ToLower(m[1])] {
			return "", "", fmt.Errorf("source name %q is reserved", m[1])
		}
		return m[1], m[2], nil
	}
	return "", s, nil
}

func ValidName(n string) bool { return nameRe.MatchString(n) && !reserved[strings.ToLower(n)] }

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[1:])
		}
	}
	return p
}

func ensureSlash(s string) string {
	if !strings.HasSuffix(s, "/") {
		return s + "/"
	}
	return s
}

// baseOfURL turns a URL into a base: a trailing *.html/*.htm file is dropped, a trailing '/' is ensured.
func baseOfURL(path string) string {
	last := path[strings.LastIndex(path, "/")+1:]
	if l := strings.ToLower(last); strings.HasSuffix(l, ".html") || strings.HasSuffix(l, ".htm") {
		path = path[:strings.LastIndex(path, "/")+1]
	}
	return ensureSlash(path)
}

// ParseLocation resolves LOCATION per §4.1 (order matters).
func ParseLocation(s string) (Location, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Location{}, fmt.Errorf("empty source location")
	}
	if s == "official" {
		return Location{Kind: KindURL, URL: OfficialBase, Official: true}, nil
	}
	if v, ok := strings.CutPrefix(s, "official:"); ok {
		if !officialVer.MatchString(v) {
			return Location{}, fmt.Errorf("bad official version %q (want official:12.6 or official:12.6.0)", v)
		}
		return Location{Kind: KindURL, URL: OfficialBase + "archive/" + v + "/", Official: true, Version: v, Probe: strings.Count(v, ".") == 1}, nil
	}
	if strings.HasPrefix(s, "file://") {
		u, err := url.Parse(s)
		if err != nil {
			return Location{}, err
		}
		p := u.Path
		if winPathRe.MatchString(strings.TrimPrefix(p, "/")) {
			p = strings.TrimPrefix(p, "/")
		}
		return localLocation(p)
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return Location{}, fmt.Errorf("bad URL %q", s)
		}
		l := Location{Kind: KindURL, User: u.User}
		u.User, u.RawQuery, u.Fragment = nil, "", ""
		if u.Path == "" {
			u.Path = "/"
		}
		u.Path = baseOfURL(u.Path)
		l.URL = u.String()
		return l, nil
	}
	p := expandHome(s)
	if _, err := stat(p); err == nil || winPathRe.MatchString(s) || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, "/") {
		return localLocation(p)
	}
	if hostRe.MatchString(s) {
		host, path := s, "/"
		if i := strings.Index(s, "/"); i >= 0 {
			host, path = s[:i], s[i:]
		}
		return Location{Kind: KindHost, URL: host + baseOfURL(path)}, nil
	}
	return Location{}, fmt.Errorf("source %q: not an existing path, URL or host[:port][/path]", s)
}

func localLocation(p string) (Location, error) {
	if !winPathRe.MatchString(p) {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
	}
	fi, err := stat(p)
	switch {
	case err == nil && fi.IsDir():
		return Location{Kind: KindDir, Path: p}, nil
	case err == nil && IsArchiveName(p):
		return Location{Kind: KindArchive, Path: p}, nil
	case err == nil:
		return Location{}, fmt.Errorf("%s: file is not a supported archive (%s)", p, strings.Join(ArchiveExts, " "))
	case winPathRe.MatchString(p): // logic-only (tests / cross-OS): classify by name
		if IsArchiveName(p) {
			return Location{Kind: KindArchive, Path: p}, nil
		}
		return Location{Kind: KindDir, Path: p}, nil
	}
	return Location{}, fmt.Errorf("%s: %v", p, err)
}
