package fetch

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Local is a folder source. Root holds the (auto-detected) base directory.
type Local struct {
	name, root, realRoot string
}

// DetectRoot applies §4.1 root auto-detection: no index.html but exactly one subfolder (depth ≤2) with one.
func DetectRoot(dir string) (string, error) {
	if _, err := os.Stat(filepath.Join(dir, "index.html")); err == nil {
		return dir, nil
	}
	var found []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			if strings.Count(rel, string(filepath.Separator)) >= 2 {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "index.html" && strings.Count(rel, string(filepath.Separator)) <= 2 {
			found = append(found, filepath.Dir(p))
		}
		return nil
	})
	// the docs root is the shallowest folder holding an index.html (doc folders below it have their own)
	depth := func(p string) int { return strings.Count(p, string(filepath.Separator)) }
	minD := 1 << 30
	for _, f := range found {
		minD = min(minD, depth(f))
	}
	var shallow []string
	for _, f := range found {
		if depth(f) == minD {
			shallow = append(shallow, f)
		}
	}
	if found = shallow; len(found) == 1 {
		return found[0], nil
	}
	if len(found) == 0 {
		return "", fmt.Errorf("%s: no index.html found (looked in the folder and its subfolders up to depth 2)", dir)
	}
	return "", fmt.Errorf("%s: no index.html at the top and %d candidate subfolders; point at one of them", dir, len(found))
}

func NewLocal(name, dir string) (*Local, error) {
	root, err := DetectRoot(dir)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	return &Local{name: name, root: root, realRoot: real}, nil
}

func (l *Local) Name() string { return l.name }
func (l *Local) Base() string { return l.root }

func (l *Local) resolve(rel string) (string, error) {
	rel, err := CleanRel(rel)
	if err != nil {
		return "", err
	}
	p := filepath.Join(l.root, filepath.FromSlash(rel))
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", ErrNotFound
	}
	if r, err := filepath.Rel(l.realRoot, real); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s resolves outside the source base", rel)
	}
	return real, nil
}

func (l *Local) Get(ctx context.Context, rel string) (Page, error) {
	p, err := l.resolve(rel)
	if err != nil {
		return Page{}, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return Page{}, ErrNotFound
	}
	if fi.IsDir() {
		p = filepath.Join(p, "index.html")
		if fi, err = os.Stat(p); err != nil {
			return Page{}, ErrNotFound
		}
		rel = strings.TrimSuffix(rel, "/") + "/index.html"
	}
	if fi.Size() > MaxBody {
		return Page{}, fmt.Errorf("%s: larger than %d MiB, skipped", rel, MaxBody>>20)
	}
	f, err := os.Open(p)
	if err != nil {
		return Page{}, err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return Page{}, err
	}
	return Page{Body: b, FinalPath: strings.TrimPrefix(rel, "/"), LastModified: fi.ModTime().UTC().Format("2006-01-02T15:04:05Z")}, nil
}

func (l *Local) List(ctx context.Context) ([]string, error) {
	var out []string
	err := filepath.WalkDir(l.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, _ := filepath.Rel(l.root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if excludedSegs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if _, err := l.resolve(rel); err != nil {
				return nil
			}
		}
		if InScope(rel) {
			out = append(out, rel)
		}
		return nil
	})
	return out, err
}

// Fingerprint: count, total size and max mtime of in-scope files.
func (l *Local) Fingerprint(ctx context.Context) (string, error) {
	var n, size, mt int64
	filepath.WalkDir(l.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if excludedSegs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(l.root, p)
		if InScope(filepath.ToSlash(rel)) || seedFile(rel) {
			if fi, err := d.Info(); err == nil {
				n++
				size += fi.Size()
				if m := fi.ModTime().UnixNano(); m > mt {
					mt = m
				}
			}
		}
		return nil
	})
	return fmt.Sprintf("dir:%d:%d:%d", n, size, mt), nil
}
