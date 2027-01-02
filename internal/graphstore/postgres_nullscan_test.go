package graphstore

import (
	"fmt"
	"testing"
)

// nodeRowScanner stands in for a pgx row. It fills the NOT NULL columns and
// either leaves the nullable ones at their nil pointer (how pgx reports a SQL
// NULL) or writes a value into them.
type nodeRowScanner struct{ withValues bool }

const pgNodeColumnCount = 16

func (s nodeRowScanner) Scan(dest ...any) error {
	if len(dest) != pgNodeColumnCount {
		return fmt.Errorf("want %d destinations, got %d", pgNodeColumnCount, len(dest))
	}
	*dest[0].(*int64) = 7
	*dest[1].(*string) = NodeKindFunction
	*dest[2].(*string) = "Bar"
	*dest[3].(*string) = "pkg.Bar"
	*dest[4].(*string) = "pkg/foo.go"
	*dest[12].(*bool) = false
	*dest[14].(*string) = `{"k":"v"}`
	*dest[15].(*float64) = 1.5
	if s.withValues {
		fillNullableNodeColumns(dest)
	}
	return nil
}

// fillNullableNodeColumns writes a value into each nullable destination:
// line_start, line_end, then language, parent_name, params, return_type,
// modifiers and file_hash.
func fillNullableNodeColumns(dest []any) {
	lines := []int{10, 30}
	*dest[5].(**int) = &lines[0]
	*dest[6].(**int) = &lines[1]
	texts := []string{"go", "Parent", "(a int)", "error", "pub", "deadbeef"}
	for i, col := range []int{7, 8, 9, 10, 11, 13} {
		*dest[col].(**string) = &texts[i]
	}
}

// TestPgScanNodeReadsNulls is the Postgres half of the NULL-column regression:
// the nodes table leaves line_start, line_end and the five free-text columns
// nullable, and scanning a NULL into a string or int field fails outright.
func TestPgScanNodeReadsNulls(t *testing.T) {
	n, err := pgScanNode(nodeRowScanner{})
	if err != nil {
		t.Fatalf("pgScanNode over NULL columns: %v", err)
	}
	if n.QualifiedName != "pkg.Bar" || n.FilePath != "pkg/foo.go" {
		t.Errorf("node = %+v, want the scanned Bar row", n)
	}
	if n.Language != "" || n.ParentName != "" || n.Params != "" || n.ReturnType != "" || n.FileHash != "" {
		t.Errorf("NULL text columns should read as empty, got %+v", n)
	}
	if n.LineStart != 0 || n.LineEnd != 0 {
		t.Errorf("NULL line bounds should read as 0, got %d-%d", n.LineStart, n.LineEnd)
	}
	if n.Extra["k"] != "v" {
		t.Errorf("extra should still decode, got %v", n.Extra)
	}
}

// A row with every nullable column populated still reads its values through.
func TestPgScanNodeReadsValues(t *testing.T) {
	n, err := pgScanNode(nodeRowScanner{withValues: true})
	if err != nil {
		t.Fatalf("pgScanNode: %v", err)
	}
	if n.Language != "go" || n.ParentName != "Parent" || n.Params != "(a int)" {
		t.Errorf("node = %+v, want the populated columns read through", n)
	}
	if n.ReturnType != "error" || n.FileHash != "deadbeef" {
		t.Errorf("node = %+v, want return type and file hash read through", n)
	}
	if n.LineStart != 10 || n.LineEnd != 30 {
		t.Errorf("line bounds = %d-%d, want 10-30", n.LineStart, n.LineEnd)
	}
}

// A scan failure propagates instead of yielding a half-filled node.
func TestPgScanNodeScanError(t *testing.T) {
	if _, err := pgScanNode(shortRowScanner{}); err == nil {
		t.Fatal("pgScanNode should surface the row's scan error")
	}
}

type shortRowScanner struct{}

func (shortRowScanner) Scan(...any) error { return fmt.Errorf("column mismatch") }
