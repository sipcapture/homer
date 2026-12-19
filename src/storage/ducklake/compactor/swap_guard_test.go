package compactor

import (
	"database/sql"
	"strings"
	"testing"
)

// Commit after the merge has read the source files, just before the swap
// takes the writer lock. The expected rows include this intervening commit.
func (f *lakeFixture) compactAcrossChange(t *testing.T, table string, change func()) Result {
	t.Helper()
	opts := f.options()
	locks := 0
	opts.Lock = func() {
		locks++
		if locks == 2 {
			change()
			f.mustExec(t, "CREATE TEMP TABLE expected AS FROM lake."+quoteIdent(table))
		}
	}
	res, err := CompactTable(t.Context(), opts, table)
	if err != nil || locks < 2 {
		t.Fatalf("swap not reached or failed: locks=%d result=%+v err=%v", locks, res, err)
	}
	f.checkLiveRows(t, table)
	return res
}

func (f *lakeFixture) checkLiveRows(t *testing.T, table string) {
	t.Helper()
	ref := "lake." + quoteIdent(table)
	var diff int
	err := f.db.QueryRow("SELECT count(*) FROM ((FROM expected EXCEPT ALL FROM " + ref +
		") UNION ALL (FROM " + ref + " EXCEPT ALL FROM expected))").Scan(&diff)
	if err != nil || diff != 0 {
		t.Fatalf("live row differences=%d err=%v", diff, err)
	}
	f.assertSnapshotsHealthy(t)
}

func TestSwapPreservesSameCountChanges(t *testing.T) {
	for _, mode := range []string{"update", "replace files", "inline update"} {
		t.Run(mode, func(t *testing.T) {
			f := newLakeFixture(t)
			for i := int64(0); i < 6; i++ {
				f.insertBatch(t, "2026-05-30", i*10, i*10+10)
			}
			var wantFiles int
			res := f.compactAcrossChange(t, f.table, func() {
				switch mode {
				case "replace files":
					// Even the number of active files and their row counts match.
					f.mustExec(t, "DELETE FROM lake.calls WHERE d = DATE '2026-05-30'")
					for i := int64(0); i < 6; i++ {
						f.insertBatch(t, "2026-05-30", 100+i*10, 110+i*10)
					}
					if f.activeFiles(t) != 6 || f.activeDeleteFiles(t) != 0 {
						t.Fatal("expected a full replacement with six new files")
					}
				default:
					if mode == "inline update" {
						f.mustExec(t, "CALL lake.set_option('data_inlining_row_limit', 1000)")
					}
					f.mustExec(t, "UPDATE lake.calls SET method='BYE' WHERE id=1")
					inlined, err := hasInlinedData(t.Context(), f.db, f.lake)
					if err != nil || inlined != (mode == "inline update") {
						t.Fatalf("unexpected inlining: %v, err=%v", inlined, err)
					}
				}
				if f.count(t) != 60 {
					t.Fatal("test change must preserve the row count")
				}
				// One unregistered merge output is on disk at this point.
				wantFiles = countParquetOnDisk(t, f.dataPath) - 1
			})
			if res.PartitionsDeferred != 1 || res.PartitionsCompacted != 0 || res.FilesCreated != 0 {
				t.Fatalf("expected deferral, got %+v", res)
			}
			if got := countParquetOnDisk(t, f.dataPath); got != wantFiles {
				t.Fatalf("files after deferral: got %d want %d", got, wantFiles)
			}
			if mode == "replace files" {
				next, err := CompactTable(t.Context(), f.options(), f.table)
				if err != nil || next.PartitionsCompacted != 1 {
					t.Fatalf("fresh plan failed: %+v err=%v", next, err)
				}
				f.checkLiveRows(t, f.table)
			}
		})
	}
}

func TestRetentionDuringMerge(t *testing.T) {
	for _, tc := range []struct {
		cutoff    string
		remaining int64
	}{
		{"2026-05-29 01:30:00", 46},
		{"2026-05-30 00:00:00", 24},
	} {
		t.Run(tc.cutoff, func(t *testing.T) {
			f := newRetentionFixture(t)
			res := f.compactAcrossChange(t, "hep", func() {
				f.mustExec(t, `DELETE FROM lake.hep WHERE "timestamp" < CAST(? AS TIMESTAMP)`, tc.cutoff)
				if n := f.countTable(t, "hep"); n != tc.remaining {
					t.Fatalf("rows after retention: got %d want %d", n, tc.remaining)
				}
				if tc.remaining == 46 {
					// Two late arrivals offset the two expired rows in the same day.
					f.mustExec(t, `INSERT INTO lake.hep SELECT DATE '2026-05-29',
						TIMESTAMP '2026-05-29 21:00:00', 100+i, 'late' FROM range(2) t(i)`)
				}
			})
			if res.PartitionsDeferred != 1 || res.PartitionsCompacted != 1 {
				t.Fatalf("expected only the affected day to defer: %+v", res)
			}
			f.mustExec(t, "CALL ducklake_expire_snapshots('lake', older_than => NOW() + INTERVAL 1 DAY)")
			f.mustExec(t, "CALL ducklake_cleanup_old_files('lake', cleanup_all => true)")
			f.mustExec(t, "CALL ducklake_delete_orphaned_files('lake', cleanup_all => true)")
			f.checkLiveRows(t, "hep")
			assertEveryActiveFileExists(t, f)
		})
	}
}

// A newly added column can have the same name and type as a dropped one.
// The file and row counts stay unchanged, but registration would map the
// old field to its replacement by name.
func TestSwapDefersOnColumnReplacement(t *testing.T) {
	f := newLakeFixture(t)
	for range 2 {
		f.insertBatch(t, "2026-01-05", 1, 3)
	}
	res := f.compactAcrossChange(t, f.table, func() {
		f.mustExec(t, "ALTER TABLE lake.calls DROP COLUMN method")
		f.mustExec(t, "ALTER TABLE lake.calls ADD COLUMN method VARCHAR")
	})
	if res.PartitionsDeferred != 1 || res.FilesCreated != 0 || res.PartitionsCompacted != 0 {
		t.Fatalf("expected a stale schema to defer the swap, got %+v", res)
	}
	var leaked int
	if err := f.db.QueryRow("SELECT count(method) FROM lake.calls").Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("found %d stale values in the replacement column, err=%v", leaked, err)
	}
	if got := countParquetOnDisk(t, f.dataPath); got != 2 {
		t.Fatalf("expected only the two inputs after deferral, got %d files", got)
	}
}

func TestSwapRequiresCurrentSnapshot(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	f := &lakeFixture{db: db}
	// Simulate an extension with registration but no snapshot function.
	f.mustExec(t, "SET autoload_known_extensions=false")
	f.mustExec(t, "SET autoinstall_known_extensions=false")
	f.mustExec(t, "CREATE TEMP MACRO ducklake_add_data_files() AS TABLE SELECT 1")
	if ok, reason := SwapSupported(t.Context(), db); ok || !strings.Contains(reason, "ducklake_current_snapshot") {
		t.Fatalf("expected fallback without the snapshot function: supported=%v reason=%q", ok, reason)
	}
	f.mustExec(t, "CREATE TEMP MACRO ducklake_current_snapshot(lake_name) AS TABLE SELECT 1")
	if ok, reason := SwapSupported(t.Context(), db); !ok {
		t.Fatalf("expected both functions to be available: %s", reason)
	}
}

// Return a different snapshot inside the transaction to model an external
// commit during metadata validation without a timing-dependent race.
func TestSwapDefersOnSnapshotChange(t *testing.T) {
	f := newLakeFixture(t)
	for range 2 {
		f.insertBatch(t, "2026-01-05", 1, 3)
	}
	f.mustExec(t, "CREATE TEMP TABLE expected AS FROM lake.calls")
	f.mustExec(t, "CREATE TEMP SEQUENCE snapshots")
	f.mustExec(t, "CREATE TEMP MACRO ducklake_current_snapshot(lake_name) AS TABLE SELECT nextval('snapshots')")
	res, err := CompactTable(t.Context(), f.options(), f.table)
	if err != nil || res.PartitionsDeferred != 1 || res.FilesCreated != 0 || res.PartitionsCompacted != 0 {
		t.Fatalf("expected deferral when the transaction sees a different snapshot: %+v err=%v", res, err)
	}
	f.assertCallSnapshot(t, 2)
	if got := countParquetOnDisk(t, f.dataPath); got != 2 {
		t.Fatalf("expected two input files after deferral, got %d", got)
	}
}
