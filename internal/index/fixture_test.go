package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cuda-docs-mcp/internal/fetch"
)

func fixtureDir(t *testing.T) string {
	d := os.Getenv("CUDA_DOCS_FIXTURE")
	if d == "" {
		d = "../../CUDA_12.6.0_docs"
	}
	if _, err := os.Stat(filepath.Join(d, "index.html")); err != nil {
		t.Skip("fixture not found; set CUDA_DOCS_FIXTURE")
	}
	return d
}

// buildLocal builds an index of a folder into a temp file and returns its path.
func buildLocal(t testing.TB, dir string) string {
	src, err := fetch.NewLocal("t", dir)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "index.sqlite")
	b, err := NewBuilder(out, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := RunBuild(context.Background(), b, BuildOpts{Src: src, Version: "test", BuildID: "1"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBuildFullFixture(t *testing.T) {
	dir := fixtureDir(t)
	start := time.Now()
	out := buildLocal(t, dir)
	t.Logf("build took %v", time.Since(start))
	db, err := OpenRead(out)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	st := db.Stats()
	ok, bad := db.PageCounts()
	fi, _ := os.Stat(out)
	t.Logf("stats %+v pages ok=%d bad=%d size=%dMB", st, ok, bad, fi.Size()>>20)
	if os.Getenv("KEEP_DB") != "" {
		data, _ := os.ReadFile(out)
		os.WriteFile(os.Getenv("KEEP_DB"), data, 0o644)
	}
}
