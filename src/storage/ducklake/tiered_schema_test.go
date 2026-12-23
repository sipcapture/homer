// Copyright (C) 2026 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

// Regression tests for sipcapture/homer#1188: a column added to the hot
// tables by an upgrade (isup_body in 11.0.376) never reached an existing
// cold table, so every partition move failed with a column-count mismatch
// (duckdb engine) or silently read the column as NULL (native engine).
// MovePartition now adds missing destination columns before each copy and
// inserts BY NAME; native moves of files that predate the ADD COLUMN fall
// back to INSERT.

package ducklake

import (
	"bytes"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sipcapture/homer-core/src/internal/maintenancelock"
)

// guardedTestDB wraps the tiering connection the way MovePartition does, but
// without a lease (none is needed for a direct unit call).
func guardedTestDB(tsm *TieredStorageManager) maintenancelock.DB {
	return maintenancelock.DB{Raw: tsm.GetDB()}
}

// moveEngines are the two MovePartition code paths under test.
var moveEngines = []string{"duckdb", "native"}

// startSchemaTieredFixture starts a hot+cold local tiered manager with the
// given move engine and parquet-only storage (no inlined rows). Skips when
// the ducklake/sqlite extensions are unavailable, matching
// startTieredFixture's convention.
func startSchemaTieredFixture(t *testing.T, engine string) (*TieredStorageManager, *Volume, *Volume) {
	t.Helper()
	dir := t.TempDir()
	tsm, err := NewTieredStorageManager(TieredStorageConfig{
		CatalogPath: filepath.Join(dir, "homer_catalog.sqlite"),
		MoveEngine:  engine,
		Volumes: []Volume{
			{Name: "hot", Type: VolumeTypeLocal, Path: filepath.Join(dir, "hot") + "/", Priority: 0, LakeName: "homer_lake_hot"},
			{Name: "cold", Type: VolumeTypeLocal, Path: filepath.Join(dir, "cold") + "/", Priority: 1, LakeName: "homer_lake_cold"},
		},
		TuningThreads:     1,
		TuningMemoryLimit: "256MB",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tsm.Start(); err != nil {
		if strings.Contains(err.Error(), "extension") {
			t.Skipf("ducklake/sqlite extension unavailable: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tsm.Stop() })

	mustExecAllSchema(t, tsm.GetDB(),
		"CALL homer_lake_hot.set_option('data_inlining_row_limit', 0)",
		"CALL homer_lake_cold.set_option('data_inlining_row_limit', 0)",
	)

	var hot, cold *Volume
	for _, v := range tsm.GetVolumes() {
		switch v.Name {
		case "hot":
			hot = v
		case "cold":
			cold = v
		}
	}
	if hot == nil || cold == nil {
		t.Fatal("hot/cold volume not found")
	}
	return tsm, hot, cold
}

func mustExecAllSchema(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func partitionCount(t *testing.T, db *sql.DB, tableFQN, date string) int64 {
	t.Helper()
	var n int64
	if err := db.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE date = ?", tableFQN), date).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", tableFQN, err)
	}
	return n
}

func tableColumnNames(t *testing.T, db *sql.DB, lake, table string) []string {
	t.Helper()
	rows, err := db.Query(`
		SELECT column_name FROM information_schema.columns
		WHERE table_catalog = ? AND table_schema = 'main' AND table_name = ?
		ORDER BY ordinal_position`, lake, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return cols
}

// TestMovePartition_ColdMissingNewColumn is the exact #1188 failure: the hot
// table gained isup_body after the cold table was created. The move must add
// the column to cold, carry the BLOB bytes over and empty the hot partition.
func TestMovePartition_ColdMissingNewColumn(t *testing.T) {
	for _, engine := range moveEngines {
		t.Run(engine, func(t *testing.T) {
			tsm, hot, cold := startSchemaTieredFixture(t, engine)
			db := tsm.GetDB()
			mustExecAllSchema(t, db,
				"CREATE TABLE homer_lake_hot.main.hep_proto_1_call (date DATE, uuid VARCHAR, data_extra VARCHAR, isup_body BLOB)",
				"ALTER TABLE homer_lake_hot.main.hep_proto_1_call SET PARTITIONED BY (date)",
				"CREATE TABLE homer_lake_cold.main.hep_proto_1_call (date DATE, uuid VARCHAR, data_extra VARCHAR)",
				"ALTER TABLE homer_lake_cold.main.hep_proto_1_call SET PARTITIONED BY (date)",
			)
			isup := []byte{0x01, 0x00, 0xff, 0x42}
			if _, err := db.Exec(
				"INSERT INTO homer_lake_hot.main.hep_proto_1_call VALUES (DATE '2026-01-01', 'u1', 'x', ?)", isup); err != nil {
				t.Fatal(err)
			}

			if err := tsm.MovePartition("hep_proto_1_call", "2026-01-01", hot, cold); err != nil {
				t.Fatalf("MovePartition: %v", err)
			}

			if n := partitionCount(t, db, "homer_lake_cold.main.hep_proto_1_call", "2026-01-01"); n != 1 {
				t.Fatalf("cold rows = %d, want 1", n)
			}
			if n := partitionCount(t, db, "homer_lake_hot.main.hep_proto_1_call", "2026-01-01"); n != 0 {
				t.Fatalf("hot rows after move = %d, want 0", n)
			}
			var got []byte
			if err := db.QueryRow(
				"SELECT isup_body FROM homer_lake_cold.main.hep_proto_1_call WHERE uuid = 'u1'").Scan(&got); err != nil {
				t.Fatalf("read isup_body from cold: %v", err)
			}
			if !bytes.Equal(got, isup) {
				t.Fatalf("cold isup_body = %x, want %x", got, isup)
			}
		})
	}
}

// TestMovePartition_FilesPredatingAddColumn covers hot parquet files written
// before the ADD COLUMN. The duckdb engine reads them with isup_body NULL;
// the native engine cannot register them on the destination ("was not found
// in file") and must fall back to INSERT instead of sticking forever.
func TestMovePartition_FilesPredatingAddColumn(t *testing.T) {
	for _, engine := range moveEngines {
		t.Run(engine, func(t *testing.T) {
			tsm, hot, cold := startSchemaTieredFixture(t, engine)
			db := tsm.GetDB()
			mustExecAllSchema(t, db,
				"CREATE TABLE homer_lake_hot.main.hep_proto_1_call (date DATE, uuid VARCHAR)",
				"ALTER TABLE homer_lake_hot.main.hep_proto_1_call SET PARTITIONED BY (date)",
				"CREATE TABLE homer_lake_cold.main.hep_proto_1_call (date DATE, uuid VARCHAR)",
				"ALTER TABLE homer_lake_cold.main.hep_proto_1_call SET PARTITIONED BY (date)",
				"INSERT INTO homer_lake_hot.main.hep_proto_1_call VALUES (DATE '2026-01-01', 'old')",
				"ALTER TABLE homer_lake_hot.main.hep_proto_1_call ADD COLUMN isup_body BLOB",
			)

			if err := tsm.MovePartition("hep_proto_1_call", "2026-01-01", hot, cold); err != nil {
				t.Fatalf("MovePartition: %v", err)
			}

			if n := partitionCount(t, db, "homer_lake_cold.main.hep_proto_1_call", "2026-01-01"); n != 1 {
				t.Fatalf("cold rows = %d, want 1", n)
			}
			if n := partitionCount(t, db, "homer_lake_hot.main.hep_proto_1_call", "2026-01-01"); n != 0 {
				t.Fatalf("hot rows after move = %d, want 0", n)
			}
			var got sql.NullString
			if err := db.QueryRow(
				"SELECT CAST(isup_body AS VARCHAR) FROM homer_lake_cold.main.hep_proto_1_call WHERE uuid = 'old'").Scan(&got); err != nil {
				t.Fatalf("read isup_body from cold: %v", err)
			}
			if got.Valid {
				t.Fatalf("isup_body for a pre-ADD-COLUMN row must be NULL, got %q", got.String)
			}
		})
	}
}

// TestMovePartition_MixedOldAndNewFiles has one partition with a file written
// before and a file written after the ADD COLUMN: every row must arrive, the
// old one with NULL and the new one with its bytes.
func TestMovePartition_MixedOldAndNewFiles(t *testing.T) {
	for _, engine := range moveEngines {
		t.Run(engine, func(t *testing.T) {
			tsm, hot, cold := startSchemaTieredFixture(t, engine)
			db := tsm.GetDB()
			mustExecAllSchema(t, db,
				"CREATE TABLE homer_lake_hot.main.hep_proto_1_call (date DATE, uuid VARCHAR)",
				"ALTER TABLE homer_lake_hot.main.hep_proto_1_call SET PARTITIONED BY (date)",
				"CREATE TABLE homer_lake_cold.main.hep_proto_1_call (date DATE, uuid VARCHAR)",
				"ALTER TABLE homer_lake_cold.main.hep_proto_1_call SET PARTITIONED BY (date)",
				"INSERT INTO homer_lake_hot.main.hep_proto_1_call VALUES (DATE '2026-01-01', 'old')",
				"ALTER TABLE homer_lake_hot.main.hep_proto_1_call ADD COLUMN isup_body BLOB",
			)
			isup := []byte{0xde, 0xad, 0xbe, 0xef}
			if _, err := db.Exec(
				"INSERT INTO homer_lake_hot.main.hep_proto_1_call VALUES (DATE '2026-01-01', 'new', ?)", isup); err != nil {
				t.Fatal(err)
			}

			if err := tsm.MovePartition("hep_proto_1_call", "2026-01-01", hot, cold); err != nil {
				t.Fatalf("MovePartition: %v", err)
			}

			if n := partitionCount(t, db, "homer_lake_cold.main.hep_proto_1_call", "2026-01-01"); n != 2 {
				t.Fatalf("cold rows = %d, want 2", n)
			}
			if n := partitionCount(t, db, "homer_lake_hot.main.hep_proto_1_call", "2026-01-01"); n != 0 {
				t.Fatalf("hot rows after move = %d, want 0", n)
			}
			var oldBody []byte
			if err := db.QueryRow(
				"SELECT isup_body FROM homer_lake_cold.main.hep_proto_1_call WHERE uuid = 'old'").Scan(&oldBody); err != nil {
				t.Fatal(err)
			}
			if oldBody != nil {
				t.Fatalf("old row isup_body = %x, want NULL", oldBody)
			}
			var newBody []byte
			if err := db.QueryRow(
				"SELECT isup_body FROM homer_lake_cold.main.hep_proto_1_call WHERE uuid = 'new'").Scan(&newBody); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(newBody, isup) {
				t.Fatalf("new row isup_body = %x, want %x", newBody, isup)
			}
		})
	}
}

// TestMovePartition_ColumnOrderDiffers: same column set, different order.
// The old positional INSERT … SELECT * silently swapped the values; BY NAME
// must keep each value in its column.
func TestMovePartition_ColumnOrderDiffers(t *testing.T) {
	for _, engine := range moveEngines {
		t.Run(engine, func(t *testing.T) {
			tsm, hot, cold := startSchemaTieredFixture(t, engine)
			db := tsm.GetDB()
			mustExecAllSchema(t, db,
				"CREATE TABLE homer_lake_hot.main.hep_proto_1_call (date DATE, a INTEGER, b INTEGER)",
				"ALTER TABLE homer_lake_hot.main.hep_proto_1_call SET PARTITIONED BY (date)",
				"CREATE TABLE homer_lake_cold.main.hep_proto_1_call (date DATE, b INTEGER, a INTEGER)",
				"ALTER TABLE homer_lake_cold.main.hep_proto_1_call SET PARTITIONED BY (date)",
				"INSERT INTO homer_lake_hot.main.hep_proto_1_call VALUES (DATE '2026-01-01', 1, 2)",
			)

			if err := tsm.MovePartition("hep_proto_1_call", "2026-01-01", hot, cold); err != nil {
				t.Fatalf("MovePartition: %v", err)
			}

			var a, b int
			if err := db.QueryRow(
				"SELECT a, b FROM homer_lake_cold.main.hep_proto_1_call WHERE date = DATE '2026-01-01'").Scan(&a, &b); err != nil {
				t.Fatal(err)
			}
			if a != 1 || b != 2 {
				t.Fatalf("cold (a, b) = (%d, %d), want (1, 2): values swapped", a, b)
			}
		})
	}
}

// TestMovePartition_RepeatAndDestinationOnlyColumn: a column that exists only
// on the destination must survive the sync (never dropped), moves into such a
// table must work, and a repeated move of the same partition must be a no-op.
func TestMovePartition_RepeatAndDestinationOnlyColumn(t *testing.T) {
	for _, engine := range moveEngines {
		t.Run(engine, func(t *testing.T) {
			tsm, hot, cold := startSchemaTieredFixture(t, engine)
			db := tsm.GetDB()
			mustExecAllSchema(t, db,
				"CREATE TABLE homer_lake_hot.main.hep_proto_1_call (date DATE, uuid VARCHAR)",
				"ALTER TABLE homer_lake_hot.main.hep_proto_1_call SET PARTITIONED BY (date)",
				"CREATE TABLE homer_lake_cold.main.hep_proto_1_call (date DATE, uuid VARCHAR, cold_only VARCHAR)",
				"ALTER TABLE homer_lake_cold.main.hep_proto_1_call SET PARTITIONED BY (date)",
				"INSERT INTO homer_lake_hot.main.hep_proto_1_call VALUES (DATE '2026-01-01', 'u1')",
			)

			for i := 0; i < 2; i++ {
				if err := tsm.MovePartition("hep_proto_1_call", "2026-01-01", hot, cold); err != nil {
					t.Fatalf("MovePartition attempt %d: %v", i+1, err)
				}
			}

			if n := partitionCount(t, db, "homer_lake_cold.main.hep_proto_1_call", "2026-01-01"); n != 1 {
				t.Fatalf("cold rows after repeated move = %d, want 1", n)
			}
			cols := tableColumnNames(t, db, "homer_lake_cold", "hep_proto_1_call")
			found := false
			for _, c := range cols {
				if c == "cold_only" {
					found = true
				}
			}
			if !found {
				t.Fatalf("destination-only column dropped by sync, cols = %v", cols)
			}
			var coldOnly sql.NullString
			if err := db.QueryRow(
				"SELECT cold_only FROM homer_lake_cold.main.hep_proto_1_call WHERE uuid = 'u1'").Scan(&coldOnly); err != nil {
				t.Fatal(err)
			}
			if coldOnly.Valid {
				t.Fatalf("cold_only must be NULL for moved rows, got %q", coldOnly.String)
			}
		})
	}
}

// TestSyncDestinationColumns_AddsMissingInOrder unit-tests the sync itself:
// both missing columns arrive on the destination, in the source's order,
// with the source's types, and a second run adds nothing.
func TestSyncDestinationColumns_AddsMissingInOrder(t *testing.T) {
	tsm, hot, cold := startSchemaTieredFixture(t, "duckdb")
	db := tsm.GetDB()
	mustExecAllSchema(t, db,
		"CREATE TABLE homer_lake_hot.main.hep_proto_1_call (date DATE, uuid VARCHAR, data_extra VARCHAR, isup_body BLOB)",
		"CREATE TABLE homer_lake_cold.main.hep_proto_1_call (date DATE, uuid VARCHAR)",
	)

	if err := tsm.syncDestinationColumns(guardedTestDB(tsm), "hep_proto_1_call", hot, cold); err != nil {
		t.Fatalf("syncDestinationColumns: %v", err)
	}
	got := tableColumnNames(t, db, "homer_lake_cold", "hep_proto_1_call")
	want := []string{"date", "uuid", "data_extra", "isup_body"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("cold columns = %v, want %v", got, want)
	}

	// Idempotent: a second sync must not fail or change anything.
	if err := tsm.syncDestinationColumns(guardedTestDB(tsm), "hep_proto_1_call", hot, cold); err != nil {
		t.Fatalf("second syncDestinationColumns: %v", err)
	}
	if again := tableColumnNames(t, db, "homer_lake_cold", "hep_proto_1_call"); strings.Join(again, ",") != strings.Join(want, ",") {
		t.Fatalf("cold columns after second sync = %v, want %v", again, want)
	}
}
