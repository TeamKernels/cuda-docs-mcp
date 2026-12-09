// Package crawl discovers pages: seed-file parsers (§7.1) and a bounded BFS engine.
package crawl

import (
	"bytes"
	"compress/zlib"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// InvEntry is one Sphinx inventory (objects.inv v2) row.
type InvEntry struct {
	Name, Role string // role is "domain:role" e.g. cpp:function
	URI        string // relative to the doc dir, with "$" expanded
	Disp       string
}

var invLineRe = regexp.MustCompile(`^(.+?)\s+(\S+)\s+(-?\d+)\s+?(\S*)\s+(.*)$`)

// ParseInv decodes a Sphinx objects.inv v2 file.
func ParseInv(b []byte) ([]InvEntry, error) {
	// 4 text header lines, then zlib
	rest := b
	for i := 0; i < 4; i++ {
		j := bytes.IndexByte(rest, '\n')
		if j < 0 {
			return nil, fmt.Errorf("objects.inv: truncated header")
		}
		if i == 0 && !bytes.Contains(rest[:j], []byte("version 2")) {
			return nil, fmt.Errorf("objects.inv: unsupported version %q", rest[:j])
		}
		rest = rest[j+1:]
	}
	zr, err := zlib.NewReader(bytes.NewReader(rest))
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	var out []InvEntry
	for _, line := range strings.Split(string(data), "\n") {
		m := invLineRe.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		e := InvEntry{Name: m[1], Role: m[2], URI: m[4], Disp: m[5]}
		if strings.HasSuffix(e.URI, "$") {
			e.URI = e.URI[:len(e.URI)-1] + e.Name
		}
		if e.Disp == "-" {
			e.Disp = e.Name
		}
		out = append(out, e)
	}
	return out, nil
}

// Page returns the page part of the entry URI.
func (e InvEntry) Page() string { p, _, _ := strings.Cut(e.URI, "#"); return p }

// Anchor returns the fragment of the entry URI.
func (e InvEntry) Anchor() string { _, a, _ := strings.Cut(e.URI, "#"); return a }

var docnamesRe = regexp.MustCompile(`["']?docnames["']?\s*:\s*(\[[^\]]*\])`)

// ParseDocnames reads the docnames array of a Sphinx searchindex.js.
func ParseDocnames(b []byte) []string {
	m := docnamesRe.FindSubmatch(b)
	if m == nil {
		return nil
	}
	var out []string
	if err := json.Unmarshal(m[1], &out); err != nil {
		return nil
	}
	return out
}

var flRe = regexp.MustCompile(`fl\["\d+"\]\s*=\s*"([^"]+)"`)

// ParseHTMLFileList reads search/htmlFileList.js (fl["N"]= "path";).
func ParseHTMLFileList(b []byte) []string {
	var out []string
	for _, m := range flRe.FindAllSubmatch(b, -1) {
		out = append(out, string(m[1]))
	}
	return out
}
