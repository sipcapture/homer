package compactor

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

// newRetentionFixture builds a table shaped like a HEP table: partitioned by date
// but also carrying the timestamp column retention actually filters on.
func newRetentionFixture(t *testing.T) *lakeFixture {
	t.Helper()
	f := newLakeFixture(t)
	f.mustExec(t, `CREATE TABLE lake.hep (
	    date DATE, "timestamp" TIMESTAMP, id BIGINT, payload VARCHAR)`)
	f.mustExec(t, `ALTER TABLE lake.hep SET PARTITIONED BY (date)`)
	// Two days, several files each, timestamps spread across each day.
	for _, day := range []string{"2026-05-29", "2026-05-30"} {
		for i := int64(0); i < 3; i++ {
			f.mustExec(t, fmt.Sprintf(
				`INSERT INTO lake.hep
				 SELECT DATE '%[1]s',
				        TIMESTAMP '%[1]s 00:00:00' + INTERVAL (i * 3600) SECOND,
				        i, repeat('x', 100)
				   FROM range(%[2]d, %[3]d) tbl(i)`, day, i*8, i*8+8))
		}
	}
	return f
}

func (f *lakeFixture) activeDeleteFiles(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.db.QueryRow(
		`SELECT COUNT(*) FROM __ducklake_metadata_lake.ducklake_delete_file
		  WHERE end_snapshot IS NULL`).Scan(&n); err != nil {
		t.Fatalf("count delete files: %v", err)
	}
	return n
}

// TestRetentionMidDayCutoffOnlyBlocksItsOwnPartition covers how retention and the
// native engine interact. Retention runs `DELETE ... WHERE timestamp < cutoff`
// while the table is partitioned by date, so a cutoff inside a day removes part of
// a file's rows and DuckLake records a row-level delete file. That partition
// cannot be retired wholesale, but every other partition still compacts — which is
// what keeps retention and native compaction usable together.
func TestRetentionMidDayCutoffOnlyBlocksItsOwnPartition(t *testing.T) {
	f := newRetentionFixture(t)
	if got := f.activeDeleteFiles(t); got != 0 {
		t.Fatalf("fixture already has %d delete files", got)
	}

	// Mirrors runRetention with a cutoff that lands inside 2026-05-29.
	f.mustExec(t, `DELETE FROM lake.hep WHERE "timestamp" < TIMESTAMP '2026-05-29 01:30:00'`)

	deletes := f.activeDeleteFiles(t)
	t.Logf("active row-level delete files after a mid-day cutoff: %d", deletes)
	if deletes == 0 {
		t.Skip("this DuckLake version retired whole files instead of recording " +
			"row-level deletes, so there is nothing to block")
	}
	rowsBefore := f.countTable(t, "hep")

	res, err := CompactTable(context.Background(), f.options(), "hep")
	if err != nil {
		t.Fatalf("CompactTable: %v", err)
	}
	if res.Skipped {
		t.Fatalf("whole table was skipped over one partition: %s", res.SkipReason)
	}
	if res.PartitionsSkippedDeletes != 1 {
		t.Errorf("the partition holding the cutoff was not left alone: %+v", res)
	}
	if res.PartitionsCompacted != 1 {
		t.Errorf("the partition retention did not touch was not compacted: %+v", res)
	}
	if got := f.countTable(t, "hep"); got != rowsBefore {
		t.Errorf("row count = %d, want %d", got, rowsBefore)
	}
	// Rows retention removed must not come back.
	var expired int64
	if err := f.db.QueryRow(
		`SELECT COUNT(*) FROM lake.hep WHERE "timestamp" < TIMESTAMP '2026-05-29 01:30:00'`).
		Scan(&expired); err != nil {
		t.Fatal(err)
	}
	if expired != 0 {
		t.Errorf("%d expired rows came back after compaction", expired)
	}
	// The delete file here is intentional, so only the snapshot invariants apply.
	f.assertSnapshotsHealthy(t)
}

func (f *lakeFixture) countTable(t *testing.T, table string) int64 {
	t.Helper()
	var n int64
	if err := f.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM lake.%s`, quoteIdent(table))).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// TestRetentionDayAlignedCutoffKeepsCompactionWorking checks the other end: when
// the cutoff falls on a partition boundary the delete covers whole files, so no
// row-level delete file is produced and the remaining data still compacts. This is
// what makes a date-aligned retention cutoff compatible with the native engine.
func TestRetentionDayAlignedCutoffKeepsCompactionWorking(t *testing.T) {
	f := newRetentionFixture(t)

	f.mustExec(t, `DELETE FROM lake.hep WHERE "timestamp" < TIMESTAMP '2026-05-30 00:00:00'`)

	if got := f.activeDeleteFiles(t); got != 0 {
		t.Errorf("day-aligned cutoff produced %d row-level delete files, expected none", got)
	}

	var rows int64
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM lake.hep`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 24 {
		t.Errorf("rows after retention = %d, want 24 (only 2026-05-30 remains)", rows)
	}

	res, err := CompactTable(context.Background(), f.options(), "hep")
	if err != nil {
		t.Fatalf("CompactTable: %v", err)
	}
	if res.Skipped {
		t.Fatalf("compaction was skipped after a day-aligned retention: %s", res.SkipReason)
	}
	if res.PartitionsCompacted != 1 {
		t.Errorf("remaining partition was not compacted: %+v", res)
	}

	var after int64
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM lake.hep`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != rows {
		t.Errorf("row count changed by compaction: %d -> %d", rows, after)
	}
	f.assertCatalogHealthy(t)
}

// A later retention pass retires the rest of a partially deleted file.
// Its delete marker can outlive it until the post-merge snapshot cleanup.
func TestRetentionCrossesFileBoundary(t *testing.T) {
	for _, tc := range []struct {
		cutoff             string
		rows, files        int64
		compacted, blocked int
	}{
		{"08:00:00", 40, 2, 2, 0}, // same day, two clean files left
		{"09:30:00", 38, 3, 1, 1}, // next file partially deleted
	} {
		t.Run(tc.cutoff, func(t *testing.T) {
			f := newRetentionFixture(t)
			cleanup := func() {
				f.mustExec(t, "CALL ducklake_expire_snapshots('lake', older_than => NOW() + INTERVAL 1 DAY)")
				f.mustExec(t, "CALL ducklake_cleanup_old_files('lake', cleanup_all => true)")
			}
			f.mustExec(t, `DELETE FROM lake.hep WHERE "timestamp" < TIMESTAMP '2026-05-29 01:30:00'`)
			cleanup()
			var previous int64
			if err := f.db.QueryRow("SELECT * FROM ducklake_current_snapshot('lake')").Scan(&previous); err != nil {
				t.Fatal(err)
			}
			f.mustExec(t, `DELETE FROM lake.hep WHERE "timestamp" < CAST(? AS TIMESTAMP)`, "2026-05-29 "+tc.cutoff)
			if got := f.countTable(t, "hep"); got != tc.rows {
				t.Fatalf("retention left %d rows, want %d", got, tc.rows)
			}
			f.mustExec(t, "CREATE TEMP TABLE expected AS FROM lake.hep")
			checkRows := func() {
				t.Helper()
				var diff int
				err := f.db.QueryRow(`SELECT count(*) FROM (
                    (FROM expected EXCEPT ALL FROM lake.hep)
                    UNION ALL (FROM lake.hep EXCEPT ALL FROM expected))`).Scan(&diff)
				if err != nil || diff != 0 {
					t.Fatalf("row differences=%d err=%v", diff, err)
				}
				f.assertSnapshotsHealthy(t)
			}
			res, err := CompactTable(t.Context(), f.options(), "hep")
			if err != nil || res.Skipped || res.PartitionsCompacted != tc.compacted ||
				res.PartitionsSkippedDeletes != tc.blocked || f.activeFiles(t) != tc.files {
				t.Fatalf("unexpected merge before snapshot cleanup: %+v err=%v", res, err)
			}
			checkRows()
			// The old delete marker still matters for readers of the previous snapshot.
			var historical int64
			q := fmt.Sprintf("SELECT count(*) FROM lake.hep AT (VERSION => %d)", previous)
			if err := f.db.QueryRow(q).Scan(&historical); err != nil || historical != 46 {
				t.Fatalf("previous snapshot: rows=%d want 46, err=%v", historical, err)
			}
			cleanup()
			checkRows()
			assertEveryActiveFileExists(t, f)
		})
	}
}

// Use ordinary in-memory tables to exercise broken references without
// modifying a real DuckLake catalog or depending on its cleanup timing.
func TestUnattributedDeleteFiles(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	f := &lakeFixture{db: db}
	f.mustExec(t, "CREATE SCHEMA __ducklake_metadata_probe")
	f.mustExec(t, "CREATE TABLE __ducklake_metadata_probe.ducklake_snapshot AS SELECT 10 AS snapshot_id")
	f.mustExec(t, `CREATE TABLE __ducklake_metadata_probe.ducklake_data_file AS
		SELECT * FROM (VALUES (1, 1, 3, NULL), (2, 1, 3, 10), (3, 1, 3, 7), (4, 1, 3, 11))
		AS df(data_file_id, table_id, begin_snapshot, end_snapshot)`)
	f.mustExec(t, `CREATE TABLE __ducklake_metadata_probe.ducklake_delete_file
		(data_file_id INTEGER, table_id INTEGER, begin_snapshot INTEGER, end_snapshot INTEGER)`)
	for _, tc := range []struct {
		name               string
		file, table, begin int
		want               int64
	}{
		{"active", 1, 1, 5, 0},
		{"retired at latest snapshot", 2, 1, 5, 0},
		{"retired earlier", 3, 1, 5, 0},
		{"other table", 2, 2, 5, 1},
		{"missing file", 99, 1, 5, 1},
		{"before creation", 2, 1, 2, 1},
		{"at retirement", 3, 1, 7, 1},
		{"after retirement", 3, 1, 8, 1},
		{"future retirement", 4, 1, 5, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.mustExec(t, "DELETE FROM __ducklake_metadata_probe.ducklake_delete_file")
			f.mustExec(t, "INSERT INTO __ducklake_metadata_probe.ducklake_delete_file VALUES (?, ?, ?, NULL)",
				tc.file, tc.table, tc.begin)
			got, err := unattributedDeleteFiles(t.Context(), db, "probe", int64(tc.table))
			if err != nil || got != tc.want {
				t.Fatalf("unattributed=%d want %d err=%v", got, tc.want, err)
			}
		})
	}
}
