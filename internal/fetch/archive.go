package fetch

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

type entry struct {
	zf   *zip.File // zip
	data []byte    // tar variants: gzip-compressed body (kept in memory, never extracted to disk)
	size int64
}

// Archive is a read-in-place archive source. tar variants are scanned once and the needed entries kept compressed in memory.
type Archive struct {
	name, file string
	zr         *zip.ReadCloser
	files      map[string]*entry // key: path relative to detected root
	root       string
}

func NewArchive(name, file string) (*Archive, error) {
	a := &Archive{name: name, file: file, files: map[string]*entry{}}
	all := map[string]*entry{}
	lower := strings.ToLower(file)
	if strings.HasSuffix(lower, ".zip") {
		zr, err := zip.OpenReader(file)
		if err != nil {
			return nil, err
		}
		a.zr = zr
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			if n, ok := safeName(f.Name); ok {
				all[n] = &entry{zf: f, size: int64(f.UncompressedSize64)}
			} else {
				slog.Warn("archive: rejected unsafe entry", "name", f.Name)
			}
		}
	} else if err := a.scanTar(file, lower, all); err != nil {
		return nil, err
	}
	// root auto-detection (same rule as folders)
	var cands []string
	for n := range all {
		if path.Base(n) == "index.html" && strings.Count(n, "/") <= 2 {
			cands = append(cands, path.Dir(n))
		}
	}
	sort.Strings(cands)
	if len(cands) > 1 && !contains(cands, ".") { // shallowest wins: doc folders below the root have their own index.html
		d := func(p string) int { return strings.Count(p, "/") }
		var top []string
		for _, c := range cands {
			if d(c) == d(cands[0]) {
				top = append(top, c)
			}
		}
		for _, c := range cands {
			if d(c) < d(top[0]) {
				top = []string{c}
			}
		}
		cands = top
	}
	switch {
	case contains(cands, "."):
		a.root = ""
	case len(cands) == 1:
		a.root = cands[0] + "/"
	case len(cands) == 0:
		return nil, fmt.Errorf("%s: no index.html found in archive", file)
	default:
		return nil, fmt.Errorf("%s: several candidate roots %v", file, cands)
	}
	for n, e := range all {
		if r, ok := strings.CutPrefix(n, a.root); ok {
			a.files[r] = e
		}
	}
	return a, nil
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// safeName rejects zip-slip: absolute paths, drive letters and "..".
func safeName(n string) (string, bool) {
	n = strings.ReplaceAll(n, "\\", "/")
	if strings.HasPrefix(n, "/") || (len(n) > 1 && n[1] == ':') {
		return "", false
	}
	for _, s := range strings.Split(n, "/") {
		if s == ".." {
			return "", false
		}
	}
	n = strings.TrimPrefix(path.Clean(n), "./")
	return n, n != "." && n != ""
}

func (a *Archive) scanTar(file, lower string, all map[string]*entry) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	switch {
	case strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz"):
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	case strings.HasSuffix(lower, ".tar.xz") || strings.HasSuffix(lower, ".txz"):
		if r, err = xz.NewReader(f); err != nil {
			return err
		}
	case strings.HasSuffix(lower, ".tar.zst") || strings.HasSuffix(lower, ".tzst"):
		zd, err := zstd.NewReader(f)
		if err != nil {
			return err
		}
		defer zd.Close()
		r = zd
	}
	tr := tar.NewReader(r)
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		n, ok := safeName(h.Name)
		if !ok {
			slog.Warn("archive: rejected unsafe entry", "name", h.Name)
			continue
		}
		total += h.Size
		if total > MaxArchiveTot {
			return fmt.Errorf("%s: more than 4 GiB uncompressed", file)
		}
		if h.Size > MaxBody || !(InScope(n) || seedFile(n)) {
			continue
		}
		// _static etc. are excluded by InScope for html; skip them for seeds too
		if hasExcludedSeg(n) {
			continue
		}
		var buf bytes.Buffer
		gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if _, err := io.Copy(gz, tr); err != nil {
			return err
		}
		gz.Close()
		all[n] = &entry{data: buf.Bytes(), size: h.Size}
	}
}

func hasExcludedSeg(n string) bool {
	segs := strings.Split(n, "/")
	for _, s := range segs[:len(segs)-1] {
		if excludedSegs[s] && s != "search" { // search/htmlFileList.js is a seed
			return true
		}
	}
	return false
}

func (a *Archive) Name() string { return a.name }
func (a *Archive) Base() string { return a.file }

func (a *Archive) Get(ctx context.Context, rel string) (Page, error) {
	rel, err := CleanRel(rel)
	if err != nil {
		return Page{}, err
	}
	e := a.files[rel]
	if e == nil {
		if e = a.files[strings.TrimSuffix(rel, "/")+"/index.html"]; e != nil {
			rel = strings.TrimSuffix(rel, "/") + "/index.html"
		} else if rel == "" {
			e, rel = a.files["index.html"], "index.html"
		}
	}
	if e == nil {
		return Page{}, ErrNotFound
	}
	if e.size > MaxBody {
		return Page{}, fmt.Errorf("%s: larger than %d MiB, skipped", rel, MaxBody>>20)
	}
	var rc io.ReadCloser
	if e.zf != nil {
		if rc, err = e.zf.Open(); err != nil {
			return Page{}, err
		}
	} else if rc, err = gzip.NewReader(bytes.NewReader(e.data)); err != nil {
		return Page{}, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, MaxBody+1))
	if err != nil {
		return Page{}, err
	}
	return Page{Body: b, FinalPath: rel}, nil
}

func (a *Archive) List(ctx context.Context) ([]string, error) {
	var out []string
	for n := range a.files {
		if InScope(n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Fingerprint: size + mtime + sha256 of the first and last 1 MiB.
func (a *Archive) Fingerprint(ctx context.Context) (string, error) { return ArchiveFingerprint(a.file) }

// ArchiveFingerprint computes the fingerprint without scanning the archive.
func ArchiveFingerprint(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, _ := f.Stat()
	h := sha256.New()
	const mb = 1 << 20
	io.CopyN(h, f, mb)
	if fi.Size() > mb {
		f.Seek(-min(mb, fi.Size()), io.SeekEnd)
		io.CopyN(h, f, mb)
	}
	return fmt.Sprintf("arc:%d:%d:%x", fi.Size(), fi.ModTime().UnixNano(), h.Sum(nil)[:8]), nil
}
