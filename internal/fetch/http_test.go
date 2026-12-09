package fetch_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cuda-docs-mcp/internal/config"
	"cuda-docs-mcp/internal/index"
)

func build(t *testing.T, spec config.SourceSpec) string {
	t.Helper()
	m, err := index.NewManager(&config.Config{CacheDir: t.TempDir(), Sources: []config.SourceSpec{spec}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	c, stop := ctxTimeout()
	defer stop()
	m.Start(c)
	s := m.Sources[0]
	if err := s.WaitReady(c); err != nil {
		t.Fatalf("%s: %v (%s)", spec.Location, err, s.Info().Status)
	}
	out, err := callSearch(c, m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestHTTPSources(t *testing.T) {
	files := http.FileServer(http.Dir("../../testdata/cuda-mini"))
	t.Run("http", func(t *testing.T) {
		s := httptest.NewServer(files)
		defer s.Close()
		if out := build(t, config.SourceSpec{Name: "m", Location: s.URL + "/"}); !strings.Contains(out, "cudaMemcpyAsync") {
			t.Error(out)
		}
	})
	t.Run("self-signed-auto", func(t *testing.T) { // default tls mode must cope with the bad cert
		s := httptest.NewTLSServer(files)
		defer s.Close()
		if out := build(t, config.SourceSpec{Name: "m", Location: s.URL + "/"}); !strings.Contains(out, "cudaMemcpyAsync") {
			t.Error(out)
		}
	})
	t.Run("basic-auth", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if u, p, ok := r.BasicAuth(); !ok || u != "u" || p != "p" {
				w.WriteHeader(401)
				return
			}
			files.ServeHTTP(w, r)
		}))
		defer s.Close()
		spec := config.SourceSpec{Name: "m", Location: s.URL + "/", BasicAuth: &config.BasicAuth{User: "u", Password: "p"}}
		if out := build(t, spec); !strings.Contains(out, "cudaMemcpyAsync") {
			t.Error(out)
		}
	})
}

func TestArchiveAndFolderAgree(t *testing.T) {
	for _, loc := range []string{"../../testdata/cuda-mini.zip", "../../testdata/cuda-mini.tar.gz", "../../testdata/cuda-mini"} {
		if out := build(t, config.SourceSpec{Name: "m", Location: loc}); !strings.Contains(out, "cudaMemcpyAsync") {
			t.Errorf("%s: %s", loc, out)
		}
	}
}
