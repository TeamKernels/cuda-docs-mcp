package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseLocation(t *testing.T) {
	dir := t.TempDir()
	zip := filepath.Join(dir, "docs.zip")
	os.WriteFile(zip, []byte("x"), 0o644)
	cases := []struct {
		in   string
		kind Kind
		url  string
	}{
		{"official", KindURL, "https://docs.nvidia.com/cuda/"},
		{"official:12.6.0", KindURL, "https://docs.nvidia.com/cuda/archive/12.6.0/"},
		{"official:12.6", KindURL, "https://docs.nvidia.com/cuda/archive/12.6/"},
		{"https://10.0.0.5:8443/docs/cuda/", KindURL, "https://10.0.0.5:8443/docs/cuda/"},
		{"http://docs.internal/cuda-12.6/index.html", KindURL, "http://docs.internal/cuda-12.6/"},
		{"https://u:p@h/x", KindURL, "https://h/x/"},
		{"10.0.0.5:8080/cuda", KindHost, "10.0.0.5:8080/cuda/"},
		{"docs.internal", KindHost, "docs.internal/"},
		{"[fe80::1]:8443/cuda", KindHost, "[fe80::1]:8443/cuda/"},
		{"[::1]:8443", KindHost, "[::1]:8443/"},
		{dir, KindDir, ""},
		{zip, KindArchive, ""},
		{"file://" + dir, KindDir, ""},
		{`C:\docs\cuda`, KindDir, ""},
		{`C:\dl\cuda.zip`, KindArchive, ""},
	}
	for _, c := range cases {
		l, err := ParseLocation(c.in)
		if err != nil {
			t.Errorf("%s: %v", c.in, err)
			continue
		}
		if l.Kind != c.kind || (c.url != "" && l.URL != c.url) {
			t.Errorf("%s: got %+v", c.in, l)
		}
	}
	if l, _ := ParseLocation("official:12.6"); !l.Probe {
		t.Error("official:12.6 must probe patch level")
	}
	if _, err := ParseLocation("/no/such/path"); err == nil {
		t.Error("want error")
	}
	if _, _, err := SplitName("api=official"); err == nil {
		t.Error("reserved name accepted")
	}
	if n, l, _ := SplitName("12.6=./x"); n != "12.6" || l != "./x" {
		t.Error("split name")
	}
}
