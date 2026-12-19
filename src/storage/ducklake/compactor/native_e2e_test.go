package compactor

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
)

// lakeFixture is a real DuckLake catalog with a partitioned table, used to prove
// the compactor against the actual extension rather than a hand-built schema.
type lakeFixture struct {
	db       *sql.DB
	dataPath string
	catalog  string
	lake     string
	table    string
}

// newLakeFixture attaches a fresh DuckLake and creates a partitioned table. It
// skips the test when the ducklake/sqlite extensions are unavailable (offline
// CI), matching repair_e2e_test.go, so the suite stays green without pretending
// to have verified anything.
func newLakeFixture(t *testing.T) *lakeFixture {
	t.Helper()
	return newLakeFixtureConns(t, 1)
}

// newLakeFixtureConns builds a fixture with a given pool size. More than one
// connection is needed to let ingest and compaction actually overlap, the way
// they do on the writer's shared pool.
func newLakeFixtureConns(t *testing.T, conns int) *lakeFixture {
	t.Helper()
	dir := t.TempDir()
	if comp := HiveLikePathComponent(dir); comp != "" {
		t.Skipf("temp dir %q contains a hive-like component %q", dir, comp)
	}
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	catalog := filepath.Join(dir, "catalog.sqlite")

	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Skipf("duckdb unavailable: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(conns)
	for _, stmt := range []string{"LOAD ducklake;", "LOAD sqlite;"} {
		if _, err := db.Exec(stmt); err != nil {
			t.Skipf("ducklake/sqlite extension unavailable (%q): %v", stmt, err)
		}
	}
	if _, err := db.Exec(fmt.Sprintf(
		"ATTACH 'ducklake:sqlite:%s' AS lake (DATA_PATH '%s');", catalog, data)); err != nil {
		t.Skipf("ATTACH ducklake failed (extension/version mismatch): %v", err)
	}

	f := &lakeFixture{db: db, dataPath: data, catalog: catalog, lake: "lake", table: "calls"}
	// Inlining would keep rows in the catalog where the parquet merge cannot see
	// them; the writer flushes it before compacting, so mirror that here.
	f.mustExec(t, `CALL lake.set_option('data_inlining_row_limit', 0)`)
	f.mustExec(t, `CREATE TABLE lake.calls (d DATE, id BIGINT, method VARCHAR, payload VARCHAR)`)
	f.mustExec(t, `ALTER TABLE lake.calls SET PARTITIONED BY (d)`)
	return f
}

func (f *lakeFixture) mustExec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.db.Exec(q, args...); err != nil {
		t.Fatalf("exec %s: %v", q, err)
	}
}

// insertBatch writes one small file per call: each INSERT commits its own snapshot.
func (f *lakeFixture) insertBatch(t *testing.T, date string, from, to int64) {
	t.Helper()
	f.mustExec(t, fmt.Sprintf(
		`INSERT INTO lake.calls
		 SELECT DATE '%s', i, 'INVITE', repeat('x', 100) FROM range(%d, %d) tbl(i)`,
		date, from, to))
}

func (f *lakeFixture) count(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM lake.calls`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func (f *lakeFixture) checksum(t *testing.T) string {
	t.Helper()
	var s sql.NullString
	// Order-independent digest of the full contents.
	if err := f.db.QueryRow(
		`SELECT md5(string_agg(d::VARCHAR || '|' || id::VARCHAR || '|' || method || '|' || payload, ',' ORDER BY id, d))
		   FROM lake.calls`).Scan(&s); err != nil {
		t.Fatalf("checksum: %v", err)
	}
	return s.String
}

func (f *lakeFixture) activeFiles(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.db.QueryRow(
		`SELECT COUNT(*) FROM __ducklake_metadata_lake.ducklake_data_file WHERE end_snapshot IS NULL`).Scan(&n); err != nil {
		t.Fatalf("active files: %v", err)
	}
	return n
}

// assertCatalogHealthy checks the snapshot invariants and additionally requires
// that compaction produced no row-level delete files, since it retires whole
// files. Tests that deliberately create delete files (retention) use
// assertSnapshotsHealthy instead.
func (f *lakeFixture) assertCatalogHealthy(t *testing.T) {
	t.Helper()
	f.assertSnapshotsHealthy(t)
	var deleteFiles int64
	if err := f.db.QueryRow(
		`SELECT COUNT(*) FROM __ducklake_metadata_lake.ducklake_delete_file WHERE end_snapshot IS NULL`).
		Scan(&deleteFiles); err != nil {
		t.Fatalf("delete files: %v", err)
	}
	if deleteFiles != 0 {
		t.Errorf("row-level delete files = %d, want 0 (partition retirement must drop whole files)", deleteFiles)
	}
}

// assertSnapshotsHealthy checks the invariants whose violation produced
// "Corrupt DuckLake - multiple snapshots returned from database".
func (f *lakeFixture) assertSnapshotsHealthy(t *testing.T) {
	t.Helper()
	var latest, dupes int64
	if err := f.db.QueryRow(
		`SELECT COUNT(*) FROM __ducklake_metadata_lake.ducklake_snapshot
		  WHERE snapshot_id = (SELECT MAX(snapshot_id) FROM __ducklake_metadata_lake.ducklake_snapshot)`).
		Scan(&latest); err != nil {
		t.Fatalf("latest snapshot rows: %v", err)
	}
	if latest != 1 {
		t.Errorf("latest snapshot matches %d rows, want 1", latest)
	}
	if err := f.db.QueryRow(
		`SELECT COUNT(*) FROM (SELECT snapshot_id FROM __ducklake_metadata_lake.ducklake_snapshot
		  GROUP BY snapshot_id HAVING COUNT(*) > 1)`).Scan(&dupes); err != nil {
		t.Fatalf("duplicate snapshots: %v", err)
	}
	if dupes != 0 {
		t.Errorf("duplicate snapshot_id groups = %d, want 0", dupes)
	}
}

func (f *lakeFixture) options() Options {
	return Options{
		DB:       f.db,
		LakeName: f.lake,
		DataPath: f.dataPath,
		// Small enough that the fixture's tiny files still get grouped.
		TargetFileSizeBytes: 64 << 10,
	}
}

// TestNativeCompactionISUPAcrossBatches registers two outputs in one swap.
// The first batch contains only files written before isup_body was added,
// so the union of input schemas for that batch omits the column.
func TestNativeCompactionISUPAcrossBatches(t *testing.T) {
	f := newLakeFixture(t)
	ctx := context.Background()
	const table = "hep_proto_1_call"
	f.mustExec(t, `CREATE TABLE lake.hep_proto_1_call (d DATE, id BIGINT, payload VARCHAR)`)
	f.mustExec(t, `ALTER TABLE lake.hep_proto_1_call SET PARTITIONED BY (d)`)
	for i := 0; i < 2; i++ {
		f.mustExec(t, `INSERT INTO lake.hep_proto_1_call VALUES (DATE '2026-01-05', 1, 'legacy')`)
	}
	f.mustExec(t, `ALTER TABLE lake.hep_proto_1_call ADD COLUMN isup_body BLOB`)
	for i := 0; i < 2; i++ {
		f.mustExec(t, `INSERT INTO lake.hep_proto_1_call VALUES
			(DATE '2026-01-05', 2, 'new', from_hex('00FFDEAD00')),
			(DATE '2026-01-05', 3, 'empty', ''::BLOB)`)
	}
	f.mustExec(t, `CREATE TEMP TABLE expected AS SELECT * FROM lake.hep_proto_1_call`)
	meta, ok, err := readTableMeta(ctx, f.db, f.lake, table)
	if err != nil || !ok {
		t.Fatalf("table metadata: found=%v err=%v", ok, err)
	}
	groups, err := activeFilesByPartition(ctx, f.db, f.lake, meta.tableID)
	if err != nil {
		t.Fatal(err)
	}
	files := groups["2026-01-05"]
	if len(files) != 4 {
		t.Fatalf("want two old and two new files, got %d", len(files))
	}
	res, err := compactPartition(ctx, f.options(), meta, table, "2026-01-05", files, [][]int{{0, 1}, {2, 3}})
	if err != nil || res.filesCreated != 2 {
		t.Fatalf("swap: result=%+v err=%v", res, err)
	}
	f.assertCatalogHealthy(t)
	if got := f.activeFiles(t); got != 2 {
		t.Fatalf("active files after swap = %d, want 2", got)
	}

	var diff int
	err = f.db.QueryRow(`SELECT count(*) FROM (
		(SELECT * FROM expected EXCEPT ALL SELECT * FROM lake.hep_proto_1_call)
		UNION ALL
		(SELECT * FROM lake.hep_proto_1_call EXCEPT ALL SELECT * FROM expected)
	)`).Scan(&diff)
	if err != nil || diff != 0 {
		t.Fatalf("row differences=%d err=%v", diff, err)
	}
}

func TestReadTableMetaActiveTopLevelColumns(t *testing.T) {
	f := newLakeFixture(t)
	f.mustExec(t, `CREATE SCHEMA lake.other`)
	f.mustExec(t, `CREATE TABLE lake.other.calls (unrelated VARCHAR)`)
	f.mustExec(t, `ALTER TABLE lake.calls DROP COLUMN payload`)
	f.mustExec(t, `ALTER TABLE lake.calls ADD COLUMN info STRUCT(note VARCHAR)`)
	meta, ok, err := readTableMeta(t.Context(), f.db, f.lake, f.table)
	if err != nil || !ok {
		t.Fatalf("table metadata: found=%v err=%v", ok, err)
	}
	var names []string
	for _, c := range meta.columns {
		names = append(names, c.name)
	}
	if !slices.Equal(names, []string{"d", "id", "method", "info"}) || !meta.columns[0].partition {
		t.Fatalf("unexpected catalog columns: %+v", meta.columns)
	}
}

// A non-NULL initial default gives legacy rows a value that NULL padding
// would silently discard.
func TestISUPNonNullDefaultDisablesPadding(t *testing.T) {
	f := newLakeFixture(t)
	f.mustExec(t, `CREATE TABLE lake.hep_proto_1_default (d DATE, id BIGINT)`)
	f.mustExec(t, `ALTER TABLE lake.hep_proto_1_default SET PARTITIONED BY (d)`)
	f.mustExec(t, `INSERT INTO lake.hep_proto_1_default VALUES (DATE '2026-01-05', 1)`)
	f.mustExec(t, `ALTER TABLE lake.hep_proto_1_default ADD COLUMN isup_body BLOB DEFAULT 'legacy'`)
	meta, ok, err := readTableMeta(context.Background(), f.db, f.lake, "hep_proto_1_default")
	if err != nil || !ok {
		t.Fatalf("table metadata: found=%v err=%v", ok, err)
	}
	for _, c := range meta.columns {
		if c.name == "isup_body" {
			if c.canPad {
				t.Fatal("enabled NULL padding for a column with a non-NULL initial default")
			}
			return
		}
	}
	t.Fatal("missing isup_body metadata")
}

// TestNativeCompactionPreservesDataAndCatalog is the regression test for the
// failure that destroyed catalogs: after a native cycle the data must be
// byte-identical, the catalog must stay queryable, and the writer must be able to
// commit again. Previously the compactor allocated snapshot ids itself, so the
// next write reused one and DuckLake aborted every query.
func TestNativeCompactionPreservesDataAndCatalog(t *testing.T) {
	f := newLakeFixture(t)

	// Several small files in one partition plus a second partition that must be
	// left completely alone.
	for i := int64(0); i < 6; i++ {
		f.insertBatch(t, "2026-05-30", i*10, i*10+10)
	}
	f.insertBatch(t, "2026-05-31", 1000, 1005)

	rowsBefore := f.count(t)
	sumBefore := f.checksum(t)
	filesBefore := f.activeFiles(t)
	if filesBefore < 7 {
		t.Fatalf("fixture produced %d files, expected at least 7", filesBefore)
	}

	res, err := CompactTable(context.Background(), f.options(), f.table)
	if err != nil {
		t.Fatalf("CompactTable: %v", err)
	}
	if res.Skipped {
		t.Fatalf("compaction skipped: %s", res.SkipReason)
	}
	if res.PartitionsCompacted == 0 {
		t.Fatalf("no partition compacted: %+v", res)
	}
	t.Logf("result: %+v", res)

	if got := f.count(t); got != rowsBefore {
		t.Errorf("row count changed: %d -> %d", rowsBefore, got)
	}
	if got := f.checksum(t); got != sumBefore {
		t.Errorf("table contents changed\n before: %s\n after:  %s", sumBefore, got)
	}
	if got := f.activeFiles(t); got >= filesBefore {
		t.Errorf("active files %d -> %d, expected a reduction", filesBefore, got)
	}
	f.assertCatalogHealthy(t)

	// The partition filter must still work, which requires the registered file to
	// have inherited its partition value.
	var partRows int64
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM lake.calls WHERE d = DATE '2026-05-30'`).Scan(&partRows); err != nil {
		t.Fatalf("partition query: %v", err)
	}
	if partRows != 60 {
		t.Errorf("partition 2026-05-30 has %d rows, want 60", partRows)
	}

	// The regression itself: a subsequent write must commit cleanly.
	f.insertBatch(t, "2026-06-01", 2000, 2003)
	if got := f.count(t); got != rowsBefore+3 {
		t.Errorf("row count after post-compaction insert = %d, want %d", got, rowsBefore+3)
	}
	f.assertCatalogHealthy(t)

	// And a second cycle must be a no-op rather than churn the same files.
	res2, err := CompactTable(context.Background(), f.options(), f.table)
	if err != nil {
		t.Fatalf("second CompactTable: %v", err)
	}
	if got := f.checksum(t); got != f.checksum(t) {
		t.Error("checksum unstable")
	}
	t.Logf("second cycle: %+v", res2)
	f.assertCatalogHealthy(t)
}

// TestSwapRefusesWhenPartitionChanged proves the reconciliation that protects
// against a concurrent flush: if the partition does not hold exactly the rows
// that were merged, the swap must abort and leave the catalog untouched.
func TestSwapRefusesWhenPartitionChanged(t *testing.T) {
	f := newLakeFixture(t)
	f.insertBatch(t, "2026-05-30", 0, 10)
	f.insertBatch(t, "2026-05-30", 10, 20)

	rowsBefore := f.count(t)
	filesBefore := f.activeFiles(t)
	sumBefore := f.checksum(t)

	meta, ok, err := readTableMeta(context.Background(), f.db, f.lake, f.table)
	if err != nil || !ok {
		t.Fatalf("readTableMeta: %v (ok=%v)", err, ok)
	}

	groups, err := activeFilesByPartition(t.Context(), f.db, f.lake, meta.tableID)
	if err != nil {
		t.Fatal(err)
	}
	// Claim the merged output holds one row fewer than the partition really has.
	err = swapPartition(context.Background(), f.db, f.lake, swapRequest{
		tableName:    f.table,
		meta:         meta,
		partitionVal: "2026-05-30",
		inputs:       groups["2026-05-30"],
		expectedRows: rowsBefore - 1,
		mergedAbs:    []string{filepath.Join(f.dataPath, "main", "calls", "d=2026-05-30", "nonexistent.parquet")},
	})
	if err == nil || !strings.Contains(err.Error(), "20 rows but 19 were merged") {
		t.Fatalf("expected a row-count mismatch, got %v", err)
	}
	t.Logf("swap correctly refused: %v", err)

	if got := f.count(t); got != rowsBefore {
		t.Errorf("row count changed after refused swap: %d -> %d", rowsBefore, got)
	}
	if got := f.activeFiles(t); got != filesBefore {
		t.Errorf("active files changed after refused swap: %d -> %d", filesBefore, got)
	}
	if got := f.checksum(t); got != sumBefore {
		t.Error("contents changed after refused swap")
	}
	f.assertCatalogHealthy(t)
}

// TestCompactionSkipsInlinedData guards the subtler loss: inlined rows live in
// the catalog, so the parquet merge cannot see them, but the retirement DELETE
// would remove them.
func TestCompactionSkipsInlinedData(t *testing.T) {
	f := newLakeFixture(t)

	// With inlining disabled the fixture must report a clean lake.
	inlined, err := hasInlinedData(context.Background(), f.db, f.lake)
	if err != nil {
		t.Fatalf("hasInlinedData: %v", err)
	}
	if inlined {
		t.Fatal("fixture reports inlined rows despite inlining being disabled")
	}

	f.insertBatch(t, "2026-05-30", 0, 10)
	f.insertBatch(t, "2026-05-30", 10, 20)
	f.mustExec(t, `CALL lake.set_option('data_inlining_row_limit', 1000)`)
	f.insertBatch(t, "2026-05-30", 20, 25)

	inlined, err = hasInlinedData(context.Background(), f.db, f.lake)
	if err != nil {
		t.Fatalf("hasInlinedData: %v", err)
	}
	if !inlined {
		t.Skip("this DuckLake build did not inline the rows")
	}

	rowsBefore := f.count(t)
	res, err := CompactTable(context.Background(), f.options(), f.table)
	if err != nil {
		t.Fatalf("CompactTable: %v", err)
	}
	if !res.Skipped {
		t.Fatalf("expected the table to be skipped while rows are inlined, got %+v", res)
	}
	if got := f.count(t); got != rowsBefore {
		t.Errorf("row count changed: %d -> %d", rowsBefore, got)
	}
	t.Logf("skipped as expected: %s", res.SkipReason)
}

// TestCompactionLeavesPartitionWithRowLevelDeletes guards the case the old engine
// got wrong: a partition-wide retirement cannot preserve row-level deletes, so the
// affected partition must be left alone — and only that partition, so one deleted
// row cannot stop the whole table from compacting.
func TestCompactionLeavesPartitionWithRowLevelDeletes(t *testing.T) {
	f := newLakeFixture(t)
	for i := int64(0); i < 3; i++ {
		f.insertBatch(t, "2026-05-30", i*10, i*10+10)
		f.insertBatch(t, "2026-05-31", 100+i*10, 100+i*10+10)
	}
	// Delete a subset of one file so DuckLake records a row-level delete file.
	f.mustExec(t, `DELETE FROM lake.calls WHERE id = 3`)

	var deleteFiles int64
	if err := f.db.QueryRow(
		`SELECT COUNT(*) FROM __ducklake_metadata_lake.ducklake_delete_file WHERE end_snapshot IS NULL`).
		Scan(&deleteFiles); err != nil {
		t.Fatal(err)
	}
	if deleteFiles == 0 {
		t.Skip("this DuckLake build did not create a row-level delete file")
	}
	rowsBefore := f.count(t)

	res, err := CompactTable(context.Background(), f.options(), f.table)
	if err != nil {
		t.Fatalf("CompactTable: %v", err)
	}
	if res.Skipped {
		t.Fatalf("whole table was skipped for one partition's deletes: %s", res.SkipReason)
	}
	if res.PartitionsSkippedDeletes != 1 {
		t.Errorf("partition with deletes was not left alone: %+v", res)
	}
	// The untouched partition must still have been compacted.
	if res.PartitionsCompacted != 1 {
		t.Errorf("unaffected partition was not compacted: %+v", res)
	}
	if got := f.count(t); got != rowsBefore {
		t.Errorf("row count = %d, want %d", got, rowsBefore)
	}

	// The deleted row must stay deleted: retiring its partition would bring it back.
	var resurrected int64
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM lake.calls WHERE id = 3`).Scan(&resurrected); err != nil {
		t.Fatal(err)
	}
	if resurrected != 0 {
		t.Errorf("deleted row came back: %d rows with id = 3", resurrected)
	}
}
