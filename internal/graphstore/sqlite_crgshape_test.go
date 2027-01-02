package graphstore

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// crgShapeSchema is the graph schema as the upstream code-review-graph tool
// leaves it: the base tables plus the columns later CRG versions append
// (nodes.signature, nodes.community_id, edges.confidence, edges.confidence_tier),
// and without the NOT NULL constraints da's own schema puts on the text columns.
// Every database under a repository's .code-review-graph/, and the warm store
// once a CRG graph has been imported into it, has exactly this shape.
const crgShapeSchema = `
CREATE TABLE nodes (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    kind            TEXT    NOT NULL,
    name            TEXT    NOT NULL,
    qualified_name  TEXT    NOT NULL UNIQUE,
    file_path       TEXT    NOT NULL,
    line_start      INTEGER,
    line_end        INTEGER,
    language        TEXT,
    parent_name     TEXT,
    params          TEXT,
    return_type     TEXT,
    modifiers       TEXT,
    is_test         INTEGER DEFAULT 0,
    file_hash       TEXT,
    extra           TEXT    DEFAULT '{}',
    updated_at      REAL    NOT NULL,
    signature       TEXT,
    community_id    INTEGER
);
CREATE TABLE edges (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    kind             TEXT    NOT NULL,
    source_qualified TEXT    NOT NULL,
    target_qualified TEXT    NOT NULL,
    file_path        TEXT    NOT NULL,
    line             INTEGER DEFAULT 0,
    extra            TEXT    DEFAULT '{}',
    updated_at       REAL    NOT NULL,
    confidence       REAL    DEFAULT 1.0,
    confidence_tier  TEXT    DEFAULT 'EXTRACTED'
);
`

// openCRGShaped builds a CRG-shaped database holding one Go function, one of
// its callees, and a CALLS edge between them. Every nullable column is left
// NULL, which is what CRG writes for a declaration with no parent scope,
// parameters, return type or modifiers.
func openCRGShaped(t *testing.T) *SQLiteStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "graph.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open fixture db: %v", err)
	}
	if _, err := db.Exec(crgShapeSchema); err != nil {
		t.Fatalf("create fixture schema: %v", err)
	}
	seedCRGRows(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("close fixture db: %v", err)
	}
	store, err := OpenSQLiteReadOnly(path)
	if err != nil {
		t.Fatalf("OpenSQLiteReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func seedCRGRows(t *testing.T, db *sql.DB) {
	t.Helper()
	const insertNode = `INSERT INTO nodes
	  (kind, name, qualified_name, file_path, line_start, line_end, language,
	   parent_name, params, return_type, modifiers, is_test, file_hash, extra,
	   updated_at, signature, community_id)
	  VALUES (?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, NULL, NULL, NULL, NULL, ?, ?, ?)`
	rows := []struct {
		kind, name, qn, file string
		start, end           int
	}{
		{NodeKindFunction, "Bar", "/repo/pkg/foo.go::Bar", "/repo/pkg/foo.go", 10, 30},
		{NodeKindFunction, "helper", "/repo/pkg/foo.go::helper", "/repo/pkg/foo.go", 35, 45},
	}
	for _, r := range rows {
		_, err := db.Exec(insertNode, r.kind, r.name, r.qn, r.file, r.start, r.end, "go",
			1.0, "func "+r.name+"()", 7)
		if err != nil {
			t.Fatalf("insert node %s: %v", r.qn, err)
		}
	}
	_, err := db.Exec(`INSERT INTO edges
	  (kind, source_qualified, target_qualified, file_path, line, extra, updated_at,
	   confidence, confidence_tier)
	  VALUES (?, ?, ?, ?, NULL, NULL, ?, ?, ?)`,
		EdgeKindCalls, "/repo/pkg/foo.go::Bar", "/repo/pkg/foo.go::helper",
		"/repo/pkg/foo.go", 1.0, 0.75, "INFERRED")
	if err != nil {
		t.Fatalf("insert edge: %v", err)
	}
}

// TestSQLiteReadsCRGShapedNodes is the regression for reading a database the
// code-review-graph tool wrote: a `SELECT *` projection hands scanNode two
// extra columns ("expected 18 destination arguments in Scan, not 16"), and the
// NULL text columns cannot be scanned into string fields. Both made every node
// read of such a database fail.
func TestSQLiteReadsCRGShapedNodes(t *testing.T) {
	store := openCRGShaped(t)

	node, err := store.GetNode("/repo/pkg/foo.go::Bar")
	if err != nil {
		t.Fatalf("GetNode: %v", err)
	}
	if node == nil {
		t.Fatal("GetNode returned no node for a row that exists")
	}
	if node.Name != "Bar" || node.FilePath != "/repo/pkg/foo.go" {
		t.Errorf("node = %+v, want the seeded Bar row", node)
	}
	if node.LineStart != 10 || node.LineEnd != 30 || node.Language != "go" {
		t.Errorf("node lines/language = %d-%d %q, want 10-30 \"go\"", node.LineStart, node.LineEnd, node.Language)
	}
	// The NULL columns read back as zero values rather than failing the scan.
	if node.ParentName != "" || node.Params != "" || node.ReturnType != "" || node.FileHash != "" {
		t.Errorf("NULL text columns should read as empty, got %+v", node)
	}
	if node.IsTest {
		t.Error("a NULL is_test should read as false")
	}
	if node.Extra != nil {
		t.Errorf("a NULL extra should decode to no metadata, got %v", node.Extra)
	}
}

func TestSQLiteReadsCRGShapedNodesByFile(t *testing.T) {
	store := openCRGShaped(t)
	nodes, err := store.GetNodesByFile("/repo/pkg/foo.go")
	if err != nil {
		t.Fatalf("GetNodesByFile: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("GetNodesByFile returned %d nodes, want 2", len(nodes))
	}
}

func TestSQLiteSearchesCRGShapedNodes(t *testing.T) {
	store := openCRGShaped(t)
	nodes, err := store.SearchNodes("Bar", 10)
	if err != nil {
		t.Fatalf("SearchNodes: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "Bar" {
		t.Fatalf("SearchNodes = %+v, want the single Bar node", nodes)
	}
}

// TestSQLiteReadsCRGShapedEdges covers the edge half of the same regression:
// two extra columns on `edges` plus a NULL line/extra.
func TestSQLiteReadsCRGShapedEdges(t *testing.T) {
	store := openCRGShaped(t)
	const src = "/repo/pkg/foo.go::Bar"
	const tgt = "/repo/pkg/foo.go::helper"

	cases := []struct {
		name string
		read func() ([]GraphEdge, error)
	}{
		{"by source", func() ([]GraphEdge, error) { return store.GetEdgesBySource(src) }},
		{"by target", func() ([]GraphEdge, error) { return store.GetEdgesByTarget(tgt) }},
		{"among", func() ([]GraphEdge, error) { return store.GetEdgesAmong([]string{src, tgt}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			edges, err := tc.read()
			if err != nil {
				t.Fatalf("read edges: %v", err)
			}
			if len(edges) != 1 {
				t.Fatalf("read %d edges, want 1", len(edges))
			}
			if edges[0].SourceQualified != src || edges[0].TargetQualified != tgt {
				t.Errorf("edge = %+v, want %s -> %s", edges[0], src, tgt)
			}
			if edges[0].Line != 0 || edges[0].Extra != nil {
				t.Errorf("NULL line/extra should read as zero values, got %+v", edges[0])
			}
		})
	}
}
