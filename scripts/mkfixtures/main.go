// Command mkfixtures copies and trims representative pages of the full CUDA docs into testdata/cuda-mini (spec §15.1).
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/net/html"
)

var src, out string

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: mkfixtures <full-docs-dir> <testdata-dir>")
		os.Exit(2)
	}
	src = os.Args[1]
	td := os.Args[2]
	out = filepath.Join(td, "cuda-mini")
	must(os.RemoveAll(out))
	must(os.MkdirAll(out, 0o755))

	copyFile("index.html")
	// programming guide
	page("cuda-c-programming-guide/index.html", func(d *html.Node) { keepSections(d, 2, "shared-memory", "warp-shuffle-functions") })
	for _, f := range []string{"objects.inv", "VERSION", "project.json"} {
		copyFile("cuda-c-programming-guide/" + f)
	}
	// legacy runtime API
	page("cuda-runtime-api/group__CUDART__STREAM.html", func(d *html.Node) {
		keepEntries(d, "cudaStreamCreate", "cudaStreamCreateWithPriority", "cudaStreamAddCallback", "cudaStreamCallback_t")
	})
	page("cuda-runtime-api/group__CUDART__MEMORY.html", func(d *html.Node) { keepEntries(d, "cudaMemcpyAsync", "cudaMemcpy", "cudaMalloc") })
	page("cuda-runtime-api/group__CUDART__TYPES.html", func(d *html.Node) {
		keepEntries(d, "cudaError", "cudaError_t", "cudaMemcpyKind", "cudaStreamNonBlocking", "cudaStreamDefault", "cudaStream_t")
	})
	page("cuda-runtime-api/structcudaDeviceProp.html", func(d *html.Node) {
		keepEntries(d, "sharedMemPerBlock", "name", "totalGlobalMem", "warpSize", "maxThreadsPerBlock")
	})
	page("cuda-runtime-api/functions.html", func(d *html.Node) { keepFirst(d, "li", 60) })
	page("libdevice-users-guide/__nv_fmaf.html", nil)
	// math API (Sphinx C++ domain)
	page("cuda-math-api/cuda_math_api/group__CUDA__MATH__SINGLE.html", func(d *html.Node) { keepFirst(d, "dl.cpp", 8) })
	for _, f := range []string{"objects.inv", "VERSION", "project.json"} {
		copyFile("cuda-math-api/" + f)
	}
	// PTX and cuBLAS
	page("parallel-thread-execution/index.html", func(d *html.Node) {
		keepSections(d, 1, "data-movement-and-conversion-instructions-cp-async-bulk", "asynchronous-multiply-and-accumulate-instruction-wgmma-mma-async")
	})
	copyFile("parallel-thread-execution/objects.inv")
	copyFile("parallel-thread-execution/VERSION")
	page("cublas/index.html", func(d *html.Node) { keepSections(d, 1, "cublas-t-gemm") })
	for _, f := range []string{"objects.inv", "VERSION", "project.json"} {
		copyFile("cublas/" + f)
	}
	// search/htmlFileList.js trimmed to the pages kept
	b, err := os.ReadFile(filepath.Join(src, "search/htmlFileList.js"))
	must(err)
	var lines []string
	n := 0
	for _, l := range strings.Split(string(b), "\n") {
		if m := regexp.MustCompile(`fl\["\d+"\]\s*=\s*"([^"]+)"`).FindStringSubmatch(l); m != nil {
			if _, err := os.Stat(filepath.Join(out, m[1])); err == nil {
				lines = append(lines, fmt.Sprintf(`fl["%d"]= "%s";`, n, m[1]))
				n++
			}
		} else if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	write("search/htmlFileList.js", []byte(strings.Join(lines, "\n")+"\n"))

	makeArchives(td)
	var total int64
	filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			fi, _ := d.Info()
			total += fi.Size()
		}
		return nil
	})
	fmt.Printf("cuda-mini: %.2f MB\n", float64(total)/1e6)
	if total > 1_500_000 {
		fmt.Fprintln(os.Stderr, "warning: fixture exceeds 1.5 MB")
	}
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func write(rel string, b []byte) {
	p := filepath.Join(out, rel)
	must(os.MkdirAll(filepath.Dir(p), 0o755))
	must(os.WriteFile(p, b, 0o644))
}

func copyFile(rel string) {
	b, err := os.ReadFile(filepath.Join(src, rel))
	must(err)
	write(rel, b)
}

func page(rel string, trim func(*html.Node)) {
	b, err := os.ReadFile(filepath.Join(src, rel))
	must(err)
	doc, err := html.Parse(bytes.NewReader(b))
	must(err)
	if rel != "index.html" {
		stripChrome(doc)
	}
	if trim != nil {
		trim(doc)
	}
	var buf bytes.Buffer
	must(html.Render(&buf, doc))
	write(rel, buf.Bytes())
}

// ---- DOM helpers ----

func attr(n *html.Node, k string) string {
	for _, a := range n.Attr {
		if a.Key == k {
			return a.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, c string) bool {
	for _, x := range strings.Fields(attr(n, "class")) {
		if x == c {
			return true
		}
	}
	return false
}

func all(n *html.Node, f func(*html.Node) bool) []*html.Node {
	var out []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && f(n) {
			out = append(out, n)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return out
}

func remove(n *html.Node) {
	if n.Parent != nil {
		n.Parent.RemoveChild(n)
	}
}

// stripChrome drops scripts, styles and sidebars (the parsers ignore them anyway) to keep fixtures small.
func stripChrome(doc *html.Node) {
	for _, n := range all(doc, func(n *html.Node) bool {
		return n.Data == "script" || n.Data == "style" || n.Data == "nav" || n.Data == "link" && attr(n, "rel") == "stylesheet" ||
			hasClass(n, "wy-nav-side") || hasClass(n, "sphinxsidebar") || attr(n, "id") == "site-nav"
	}) {
		remove(n)
	}
}

func isSection(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "section" }

// childSections finds the sections directly below n (descending through non-section wrappers).
func childSections(n *html.Node) []*html.Node {
	var out []*html.Node
	var walk func(*html.Node)
	walk = func(m *html.Node) {
		for c := m.FirstChild; c != nil; c = c.NextSibling {
			if isSection(c) {
				out = append(out, c)
			} else if c.Type == html.ElementNode {
				walk(c)
			}
		}
	}
	walk(n)
	return out
}

func containsID(n *html.Node, ids map[string]bool) bool {
	return len(all(n, func(x *html.Node) bool { return isSection(x) && ids[attr(x, "id")] })) > 0
}

// keepSections keeps the first topN top-level sections and the target sections (with their ancestors).
func keepSections(doc *html.Node, topN int, targets ...string) {
	ids := map[string]bool{}
	for _, t := range targets {
		ids[t] = true
	}
	container := all(doc, func(n *html.Node) bool { return n.Data == "div" && attr(n, "itemprop") == "articleBody" })
	if len(container) == 0 {
		must(fmt.Errorf("no articleBody container"))
	}
	var prune func(sec *html.Node, full bool)
	prune = func(sec *html.Node, full bool) {
		if full {
			return
		}
		for _, c := range childSections(sec) {
			switch {
			case ids[attr(c, "id")]:
				// target: kept entirely
			case containsID(c, ids):
				prune(c, false)
			default:
				remove(c)
			}
		}
	}
	tops := childSections(container[0])
	// a single wrapping section (e.g. the PTX or cuBLAS page title) holds the chapters
	if len(tops) == 1 {
		wrap := tops[0]
		for i, c := range childSections(wrap) {
			switch {
			case i < topN || ids[attr(c, "id")]:
			case containsID(c, ids):
				prune(c, false)
			default:
				remove(c)
			}
		}
		return
	}
	for i, c := range tops {
		switch {
		case i < topN || ids[attr(c, "id")]:
		case containsID(c, ids):
			prune(c, false)
		default:
			remove(c)
		}
	}
}

// keepFirst keeps the first n elements matching sel ("tag" or "tag.class") and removes the rest.
func keepFirst(doc *html.Node, sel string, n int) {
	tag, cls, _ := strings.Cut(sel, ".")
	els := all(doc, func(x *html.Node) bool { return x.Data == tag && (cls == "" || hasClass(x, cls)) })
	for i, e := range els {
		if i >= n {
			remove(e)
		}
	}
}

// keepEntries trims a legacy API page to the named entries (summary rows and detailed descriptions).
func keepEntries(doc *html.Node, keep ...string) {
	want := map[string]bool{}
	for _, k := range keep {
		want[k] = true
	}
	names := map[string]string{}
	for _, a := range all(doc, func(n *html.Node) bool {
		return n.Data == "a" && strings.HasPrefix(attr(n, "href"), "#") && n.Parent != nil && (hasClass(n.Parent, "member_name") || hasClass(n.Parent, "member_name_long_type"))
	}) {
		names[strings.TrimPrefix(attr(a, "href"), "#")] = strings.TrimSpace(text(a))
	}
	// summary lists
	for _, dl := range all(doc, func(n *html.Node) bool { return n.Data == "dl" && hasClass(n, "members") }) {
		var cur []*html.Node
		keepCur := false
		flush := func() {
			if !keepCur {
				for _, x := range cur {
					remove(x)
				}
			}
			cur = nil
		}
		for c := dl.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type == html.ElementNode && c.Data == "dt" {
				flush()
				keepCur = false
				for _, a := range all(c, func(n *html.Node) bool { return n.Data == "a" && strings.HasPrefix(attr(n, "href"), "#") }) {
					if want[names[strings.TrimPrefix(attr(a, "href"), "#")]] {
						keepCur = true
					}
				}
			}
			cur = append(cur, c)
			c = next
		}
		flush()
	}
	// detailed entries
	for _, dl := range all(doc, func(n *html.Node) bool {
		return n.Data == "dl" && hasClass(n, "description") && n.Parent != nil && hasClass(n.Parent, "description")
	}) {
		var cur []*html.Node
		keepCur := false
		flush := func() {
			if !keepCur {
				for _, x := range cur {
					remove(x)
				}
			}
			cur = nil
		}
		for c := dl.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type == html.ElementNode && c.Data == "dt" && hasClass(c, "description") {
				flush()
				keepCur = false
				for _, a := range all(c, func(n *html.Node) bool { return n.Data == "a" && attr(n, "name") != "" }) {
					if want[names[attr(a, "name")]] {
						keepCur = true
					}
				}
			}
			cur = append(cur, c)
			c = next
		}
		flush()
	}
}

func text(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			sb.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return sb.String()
}

// ---- archives ----

func makeArchives(td string) {
	var files []string
	filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(out, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(files)
	const top = "cuda-mini-docs/" // extra top-level folder: exercises root auto-detection
	zf, err := os.Create(filepath.Join(td, "cuda-mini.zip"))
	must(err)
	zw := zip.NewWriter(zf)
	tf, err := os.Create(filepath.Join(td, "cuda-mini.tar.gz"))
	must(err)
	gw := gzip.NewWriter(tf)
	tw := tar.NewWriter(gw)
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(out, f))
		must(err)
		w, err := zw.CreateHeader(&zip.FileHeader{Name: top + f, Method: zip.Deflate})
		must(err)
		w.Write(b)
		must(tw.WriteHeader(&tar.Header{Name: top + f, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg}))
		tw.Write(b)
	}
	must(zw.Close())
	must(zf.Close())
	must(tw.Close())
	must(gw.Close())
	must(tf.Close())
}
