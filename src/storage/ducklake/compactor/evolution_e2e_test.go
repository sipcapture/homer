package compactor

import (
	"strings"
	"testing"
)

// Force legacy-only, mixed and current-only batches in one partition swap.
// The first output must get all four types from the catalog, including JSON.
func TestNativeCompactionAddedColumnsAcrossBatches(t *testing.T) {
	f := newLakeFixture(t)
	for i := 0; i < 3; i++ {
		f.insertBatch(t, "2026-01-05", 1, 3)
	}
	f.mustExec(t, `ALTER TABLE lake.calls ADD COLUMN label VARCHAR DEFAULT NULL`)
	f.mustExec(t, `ALTER TABLE lake.calls ALTER COLUMN label SET DEFAULT 'future'`)
	f.mustExec(t, `ALTER TABLE lake.calls ADD COLUMN attempts INTEGER`)
	f.mustExec(t, `ALTER TABLE lake.calls ADD COLUMN answered BOOLEAN`)
	f.mustExec(t, `ALTER TABLE lake.calls ADD COLUMN details JSON`)
	for i := 0; i < 3; i++ {
		f.mustExec(t, `INSERT INTO lake.calls VALUES
			(DATE '2026-01-05', 3, 'BYE', 'a', 'new', 2, true, '{"ok":true}'),
			(DATE '2026-01-05', 4, 'BYE', 'b', '', 0, false, NULL)`)
	}
	if err := f.compactCallPairs(t, [][]int{{0, 1}, {2, 3}, {4, 5}}); err != nil {
		t.Fatal(err)
	}
	f.assertCallSnapshot(t, 3)
}

// A newer input supplies the missing field to the union schema. Projecting
// NULL into the older input would silently replace its initial default.
func TestNativeCompactionRejectsMixedNonNullDefault(t *testing.T) {
	f := newLakeFixture(t)
	f.insertBatch(t, "2026-01-05", 1, 3)
	f.mustExec(t, `ALTER TABLE lake.calls ADD COLUMN attempts INTEGER DEFAULT 7`)
	f.mustExec(t, `ALTER TABLE lake.calls ALTER COLUMN attempts DROP DEFAULT`)
	for i := 0; i < 3; i++ {
		f.mustExec(t, `INSERT INTO lake.calls VALUES (DATE '2026-01-05', 3, 'BYE', 'new', 1)`)
	}
	// A current-only batch can merge. Failure in the mixed batch must also
	// discard the first output without swapping any files.
	err := f.compactCallPairs(t, [][]int{{1, 2}, {0, 3}})
	if err == nil || !strings.Contains(err.Error(), `cannot fill missing column "attempts" with NULL`) {
		t.Fatalf("expected rejection of non-NULL initial default, got %v", err)
	}
	f.assertCallSnapshot(t, 4)
	if got := countParquetOnDisk(t, f.dataPath); got != 4 {
		t.Fatalf("found %d files on disk, want only the 4 inputs", got)
	}
}

// No input contains any of the new fields. Check registration and then
// compact again with a current writer file, so an incompatible physical
// type cannot hide behind an all-NULL column.
func TestNativeCompactionPaddingTypes(t *testing.T) {
	f := newLakeFixture(t)
	f.insertBatch(t, "2026-01-05", 1, 3)
	f.insertBatch(t, "2026-01-05", 3, 5)
	for _, def := range []string{
		"flag BOOLEAN", "i8 TINYINT", "i16 SMALLINT", "i32 INTEGER", "i64 BIGINT",
		"u8 UTINYINT", "u16 USMALLINT", "u32 UINTEGER", "u64 UBIGINT", "f32 FLOAT", "f64 DOUBLE",
		"day_col DATE", "clock_col TIME", "ts TIMESTAMP", "ts_s TIMESTAMP_S", "ts_ms TIMESTAMP_MS",
		"ts_ns TIMESTAMP_NS", "ts_tz TIMESTAMPTZ", "label VARCHAR", "body BLOB", "uid UUID", "details JSON",
		"small DECIMAL(6,1)", "price DECIMAL(12,2)", "big DECIMAL(30,6)",
	} {
		f.mustExec(t, "ALTER TABLE lake.calls ADD COLUMN "+def)
	}
	if err := f.compactCallPairs(t, [][]int{{0, 1}}); err != nil {
		t.Fatal(err)
	}
	f.assertCallSnapshot(t, 1)
	f.mustExec(t, `INSERT INTO lake.calls (d, id, method, payload, uid, details, small, price, big)
		VALUES (DATE '2026-01-05', 5, 'BYE', 'a', uuid(), '{}', 0.1, 12.34, -9.123456)`)
	if err := f.compactCallPairs(t, [][]int{{0, 1}}); err != nil {
		t.Fatal(err)
	}
	f.assertCallSnapshot(t, 1)
}

func (f *lakeFixture) compactCallPairs(t *testing.T, batches [][]int) error {
	t.Helper()
	const day = "2026-01-05"
	ctx := t.Context()
	f.mustExec(t, `CREATE OR REPLACE TEMP TABLE expected AS SELECT * FROM lake.calls`)
	meta, ok, err := readTableMeta(ctx, f.db, f.lake, f.table)
	if err != nil || !ok {
		t.Fatalf("table metadata: found=%v err=%v", ok, err)
	}
	groups, err := activeFilesByPartition(ctx, f.db, f.lake, meta.tableID)
	if err != nil {
		t.Fatal(err)
	}
	files := groups[day]
	if wantFiles := 2 * len(batches); len(files) != wantFiles {
		t.Fatalf("got %d input files, want %d", len(files), wantFiles)
	}
	_, err = compactPartition(ctx, f.options(), meta, f.table, day, files, batches)
	return err
}

func (f *lakeFixture) assertCallSnapshot(t *testing.T, wantFiles int64) {
	t.Helper()
	f.assertCatalogHealthy(t)
	if got := f.activeFiles(t); got != wantFiles {
		t.Errorf("active files = %d, want %d", got, wantFiles)
	}
	var diff int
	err := f.db.QueryRow(`SELECT count(*) FROM (
		(SELECT * FROM expected EXCEPT ALL SELECT * FROM lake.calls)
		UNION ALL
		(SELECT * FROM lake.calls EXCEPT ALL SELECT * FROM expected)
	)`).Scan(&diff)
	if err != nil || diff != 0 {
		t.Fatalf("row differences=%d err=%v", diff, err)
	}
}
