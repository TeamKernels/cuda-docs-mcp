package parse

import (
	"fmt"
	"os"
	"testing"
)

// TestExplore dumps the node tree of $PARSE_FILE (development aid; skipped otherwise).
func TestExplore(t *testing.T) {
	f := os.Getenv("PARSE_FILE")
	if f == "" {
		t.Skip("set PARSE_FILE=<relative path under $PARSE_ROOT>")
	}
	b, err := os.ReadFile(os.Getenv("PARSE_ROOT") + "/" + f)
	if err != nil {
		t.Fatal(err)
	}
	pg, err := Parse(f, b)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("family=%s index=%v nodes=%d hrefs=%d nav=%d title=%q\n", pg.Family, pg.IsIndex, len(pg.Nodes), len(pg.Hrefs), len(pg.Nav), pg.Title)
	max := 40
	if m := os.Getenv("PARSE_MAX"); m != "" {
		fmt.Sscan(m, &max)
	}
	for i, n := range pg.Nodes {
		if i >= max {
			break
		}
		fmt.Printf("%3d p=%-3d L%d %-7s %-9s #%q num=%q title=%q sig=%q tok=%d/%d syms=%v dep=%v\n", i, n.Parent, n.Level, n.Kind, n.APIKind, n.Anchor, n.Number, n.Title, trunc(n.Signature, 60), n.TokOwn, n.TokSub, n.Syms, n.Deprecated)
	}
	if id := os.Getenv("PARSE_SHOW"); id != "" {
		var i int
		fmt.Sscan(id, &i)
		fmt.Println("-----\n"+pg.Nodes[i].Markdown+"\n-----\nBRIEF:", pg.Nodes[i].Brief)
	}
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
