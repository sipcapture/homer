package compactor

import (
	"testing"

	"github.com/apache/arrow-go/v18/parquet/file"
)

// Drop a middle column so the following payload must survive projection.
// Check duplicate rows in both a legacy-only pair and a mixed pair.
func TestNativeCompactionDroppedColumn(t *testing.T) {
	for _, tc := range []struct {
		name, replacement string
		value             any
	}{
		{"dropped", "", nil},
		{"same name and type", "VARCHAR", "BYE"},
		{"same name new type", "INTEGER", 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLakeFixture(t)
			for i := 0; i < 3; i++ {
				f.insertBatch(t, "2026-01-05", 1, 3)
			}
			f.mustExec(t, `ALTER TABLE lake.calls DROP COLUMN method`)
			if tc.replacement == "" {
				f.mustExec(t, `INSERT INTO lake.calls VALUES (DATE '2026-01-05', 3, 'new')`)
			} else {
				f.mustExec(t, `ALTER TABLE lake.calls ADD COLUMN method `+tc.replacement)
				f.mustExec(t, `INSERT INTO lake.calls VALUES (DATE '2026-01-05', 3, 'new', ?)`, tc.value)
			}
			if err := f.compactCallPairs(t, [][]int{{0, 1}, {2, 3}}); err != nil {
				t.Fatal(err)
			}
			f.assertCallSnapshot(t, 2)
			f.assertPhysicalCallFields(t, 2)
			if tc.replacement != "" {
				var oldNulls, current int
				err := f.db.QueryRow(`SELECT count(*) FILTER (WHERE id < 3 AND method IS NULL),
					count(*) FILTER (WHERE id = 3 AND method = ?) FROM lake.calls`, tc.value).Scan(&oldNulls, &current)
				if err != nil || oldNulls != 6 || current != 1 {
					t.Fatalf("legacy NULLs=%d, current values=%d, err=%v", oldNulls, current, err)
				}
			}
			if err := f.compactCallPairs(t, [][]int{{0, 1}}); err != nil {
				t.Fatal(err)
			}
			f.assertCallSnapshot(t, 1)
			f.assertPhysicalCallFields(t, 1)
		})
	}
}

// A SELECT from DuckLake hides retired fields even if the compactor copied
// them to the new Parquet files. Check each footer against the active IDs.
func (f *lakeFixture) assertPhysicalCallFields(t *testing.T, wantFiles int) {
	t.Helper()
	meta, ok, err := readTableMeta(t.Context(), f.db, f.lake, f.table)
	if err != nil || !ok {
		t.Fatalf("table metadata: found=%v err=%v", ok, err)
	}
	groups, err := activeFilesByPartition(t.Context(), f.db, f.lake, meta.tableID)
	if err != nil {
		t.Fatal(err)
	}
	files := groups["2026-01-05"]
	if len(files) != wantFiles {
		t.Fatalf("found %d output files, want %d", len(files), wantFiles)
	}
	for _, src := range files {
		r, err := file.OpenParquetFile(tableFileAbs(f.dataPath, meta.tablePath, src.path, src.pathIsRel), false)
		if err != nil {
			t.Fatal(err)
		}
		sc := r.MetaData().Schema
		want := make(map[string]int32)
		for _, c := range meta.columns {
			want[c.name] = c.id
		}
		for i := 0; i < sc.NumColumns(); i++ {
			col := sc.Column(i)
			if id, ok := want[col.Name()]; !ok || id != col.SchemaNode().FieldID() {
				t.Errorf("%s: unexpected field %s (ID %d)", src.path, col.Name(), col.SchemaNode().FieldID())
			}
			delete(want, col.Name())
		}
		_ = r.Close()
		delete(want, meta.partition.columnName)
		if len(want) > 0 {
			t.Errorf("%s: missing fields %v", src.path, want)
		}
	}
}

// An input may have no retained columns when the partition key comes
// from the path. Its row groups still contribute to the output.
func TestNativeCompactionAllPhysicalFieldsReplaced(t *testing.T) {
	f := newLakeFixture(t)
	for range 2 {
		f.insertBatch(t, "2026-01-05", 1, 3)
	}
	f.mustExec(t, "ALTER TABLE lake.calls ADD COLUMN replacement VARCHAR")
	for _, col := range []string{"method", "id", "payload"} {
		f.mustExec(t, "ALTER TABLE lake.calls DROP COLUMN "+col)
	}
	if err := f.compactCallPairs(t, [][]int{{0, 1}}); err != nil {
		t.Fatal(err)
	}
	f.assertCallSnapshot(t, 1)
	f.assertPhysicalCallFields(t, 1)
}

func TestRefuseUnrecognizedHistoricalField(t *testing.T) {
	f := newLakeFixture(t)
	f.insertBatch(t, "2026-01-05", 1, 3)
	f.mustExec(t, "ALTER TABLE lake.calls DROP COLUMN method")
	meta, ok, err := readTableMeta(t.Context(), f.db, f.lake, f.table)
	if err != nil || !ok {
		t.Fatalf("read metadata: %v, found=%v", err, ok)
	}
	parts, err := activeFilesByPartition(t.Context(), f.db, f.lake, meta.tableID)
	if err != nil {
		t.Fatal(err)
	}
	src := parts["2026-01-05"][0]
	path := tableFileAbs(f.dataPath, meta.tablePath, src.path, src.pathIsRel)
	// Simulate history that does not cover the ID stored in this file.
	meta.retired["method"] = []int32{99}
	r, err := file.OpenParquetFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, _, err := meta.inputSchema(r); err == nil {
		t.Fatal("accepted a retired name without a matching historical ID")
	}
}
