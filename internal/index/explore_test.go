package index

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestExploreDB(t *testing.T) {
	f := os.Getenv("EXPLORE_DB")
	if f == "" {
		t.Skip("set EXPLORE_DB")
	}
	db, err := OpenRead(f)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range strings.Split(os.Getenv("EXPLORE_Q"), "|") {
		r, err := db.Search(SearchOpts{Query: q, Limit: 5, IncludeDeprecated: true})
		fmt.Printf("\n## search %q err=%v any=%v total=%d\n", q, err, r.AnyMode, r.Total)
		for i, h := range r.Hits {
			fmt.Printf("%d. [%s/%s] %s — %s  (%.1f)\n    %s#%s\n    %s\n", i+1, h.Node.Kind, h.Node.APIKind, h.Node.Title, h.Node.Breadcrumb, h.Score, h.Node.PagePath, h.Node.Anchor, h.Snippet)
		}
	}
	for _, q := range strings.Split(os.Getenv("EXPLORE_L"), "|") {
		if q == "" {
			continue
		}
		l, err := db.LookupSymbol(q, LookupOpts{Limit: 5})
		fmt.Printf("\n## lookup %q mode=%s total=%d err=%v\n", q, l.Mode, l.Total, err)
		for _, h := range l.Hits {
			fmt.Printf("  %s [%s] %s#%s\n", h.Name, h.Kind, h.Node.PagePath, h.Node.Anchor)
		}
	}
	if g := os.Getenv("EXPLORE_G"); g != "" {
		r, err := db.Grep(context.Background(), GrepOpts{Pattern: g, Context: 1, Limit: 5})
		fmt.Printf("\n## grep %q err=%v matches=%d more=%v\n", g, err, r.Matches, r.More)
		for _, n := range r.Nodes {
			fmt.Println(" ", n.Node.PagePath+"#"+n.Node.Anchor)
			for _, l := range n.Lines {
				fmt.Printf("    L%d: %s\n", l.N, l.Text)
			}
		}
	}
}
