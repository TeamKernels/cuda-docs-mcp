package index

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

// TestFTS5Smoke is the spec's first test: FTS5 + bm25() + contentless_delete must work.
func TestFTS5Smoke(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE VIRTUAL TABLE f USING fts5(title, body, tokenize="unicode61 tokenchars '_'", content='', contentless_delete=1)`); err != nil {
		t.Fatal("fts5/contentless_delete unavailable: ", err)
	}
	db.Exec(`INSERT INTO f(rowid,title,body) VALUES (1,'cudaMemcpyAsync','copies memory'),(2,'other','shared memory banks')`)
	var id int64
	var score float64
	if err := db.QueryRow(`SELECT rowid, bm25(f, 10.0, 1.0) FROM f WHERE f MATCH 'memory' ORDER BY bm25(f,10.0,1.0) LIMIT 1`).Scan(&id, &score); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM f WHERE rowid=1`); err != nil {
		t.Fatal("contentless delete: ", err)
	}
}
