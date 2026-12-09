// Package index stores the corpus in SQLite (FTS5) and implements search, lookup, grep and the build lifecycle (spec §8).
package index

import (
	"database/sql"
	"fmt"
	"net/url"
	"strconv"

	_ "modernc.org/sqlite"
)

// SchemaVersion changes whenever the DDL below changes.
const SchemaVersion = 2

const ddl = `
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE IF NOT EXISTS docs(id TEXT PRIMARY KEY, title TEXT, kind TEXT, ord INTEGER, pages INTEGER, nodes INTEGER, symbols INTEGER, tokens INTEGER);
CREATE TABLE IF NOT EXISTS pages(path TEXT PRIMARY KEY, doc TEXT, title TEXT, family TEXT, is_index INTEGER, etag TEXT, last_modified TEXT,
  fetched_at INTEGER, raw_gz BLOB, status TEXT, ord INTEGER DEFAULT 0, nav TEXT, parser_version INTEGER, err TEXT);
CREATE TABLE IF NOT EXISTS nodes(id INTEGER PRIMARY KEY, doc TEXT, page_path TEXT, anchor TEXT, kind TEXT, api_kind TEXT, title TEXT, number TEXT,
  breadcrumb TEXT, level INTEGER, parent_id INTEGER, ord INTEGER, markdown TEXT, tokens_own INTEGER, tokens_subtree INTEGER,
  signature TEXT, brief TEXT, deprecated INTEGER, is_index INTEGER, UNIQUE(page_path, anchor));
CREATE INDEX IF NOT EXISTS nodes_parent ON nodes(parent_id, ord);
CREATE INDEX IF NOT EXISTS nodes_doc ON nodes(doc, ord);
CREATE TABLE IF NOT EXISTS anchor_alias(page_path TEXT, alias TEXT, node_id INTEGER, PRIMARY KEY(page_path, alias));
CREATE TABLE IF NOT EXISTS symbols(name TEXT, name_lower TEXT, node_id INTEGER, api_kind TEXT, doc TEXT, is_alias INTEGER);
CREATE INDEX IF NOT EXISTS symbols_name ON symbols(name);
CREATE INDEX IF NOT EXISTS symbols_lower ON symbols(name_lower);
CREATE INDEX IF NOT EXISTS symbols_node ON symbols(node_id);
CREATE TABLE IF NOT EXISTS links(from_node INTEGER, to_node INTEGER, to_url TEXT, text TEXT, to_page TEXT, to_frag TEXT);
CREATE INDEX IF NOT EXISTS links_from ON links(from_node);
CREATE INDEX IF NOT EXISTS links_to ON links(to_node);
CREATE INDEX IF NOT EXISTS links_page ON links(to_page, to_frag);
CREATE TABLE IF NOT EXISTS inv(doc TEXT, name TEXT, role TEXT, page TEXT, anchor TEXT);
CREATE VIRTUAL TABLE IF NOT EXISTS nodes_fts USING fts5(title, breadcrumb, idents, body, tokenize="unicode61 tokenchars '_'", content='', contentless_delete=1);
`

func dsn(path string, readonly, wal bool) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "cache_size(-32000)")
	if readonly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Add("_pragma", "synchronous(OFF)")
	}
	if wal {
		q.Add("_pragma", "journal_mode(WAL)")
	}
	return "file:" + path + "?" + q.Encode()
}

// openDB opens a SQLite file. memory databases use a shared cache so several connections see the same data.
func openDB(path string, readonly, wal bool) (*sql.DB, error) {
	d := dsn(path, readonly, wal)
	if path == ":memory:" {
		d = "file:cdm-mem-" + strconv.Itoa(memSeq()) + "?mode=memory&cache=shared&_pragma=busy_timeout(10000)"
	}
	db, err := sql.Open("sqlite", d)
	if err != nil {
		return nil, err
	}
	if path == ":memory:" {
		db.SetMaxOpenConns(8)
	}
	return db, db.Ping()
}

var memCounter int

func memSeq() int { memCounter++; return memCounter }

func initSchema(db *sql.DB) error {
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	return nil
}
