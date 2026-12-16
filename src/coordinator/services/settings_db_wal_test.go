// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package services

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
)

const walChildEnv = "HOMER_WAL_CHILD"

// createLegacyUsersDB builds a pre-11.0.391 users table (no session_epoch)
// and checkpoints so the main file is clean.
func createLegacyUsersDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("duckdb", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmts := []string{
		`CREATE SEQUENCE users_id_seq`,
		`CREATE TABLE users (
			id BIGINT PRIMARY KEY DEFAULT nextval('users_id_seq'),
			username VARCHAR,
			password_hash VARCHAR,
			email VARCHAR,
			is_admin BOOLEAN,
			is_active BOOLEAN,
			created_at TIMESTAMP,
			updated_at TIMESTAMP
		)`,
		`CHECKPOINT`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func TestEnsureSettingsSchemaCheckpointsMigration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.duckdb")
	createLegacyUsersDB(t, path)

	db, err := OpenSettingsDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := EnsureSettingsSchema(db); err != nil {
		t.Fatal(err)
	}

	walPath := path + ".wal"
	fi, err := os.Stat(walPath)
	if err == nil && fi.Size() > 0 {
		t.Fatalf("expected no pending WAL after CHECKPOINT, %s is %d bytes", walPath, fi.Size())
	}
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// TestWALChildHelper is re-exec'd by TestOpenSettingsDBRecoversUnreplayableWAL.
// It leaves ALTER ADD COLUMN in the WAL by exiting without Close.
func TestWALChildHelper(t *testing.T) {
	path := os.Getenv(walChildEnv)
	if path == "" {
		return
	}
	db, err := sql.Open("duckdb", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE users ADD COLUMN IF NOT EXISTS session_epoch BIGINT`); err != nil {
		t.Fatal(err)
	}
	// Intentionally no Close / CHECKPOINT — leave DDL in the WAL.
	os.Exit(0)
}

func TestOpenSettingsDBRecoversUnreplayableWAL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.duckdb")
	createLegacyUsersDB(t, path)

	cmd := exec.Command(os.Args[0], "-test.run=^TestWALChildHelper$")
	cmd.Env = append(os.Environ(), walChildEnv+"="+path)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("WAL child helper: %v", err)
	}
	if _, err := os.Stat(path + ".wal"); err != nil {
		t.Fatalf("child did not leave a WAL: %v", err)
	}

	db, err := OpenSettingsDB(path)
	if err != nil {
		t.Fatalf("OpenSettingsDB after broken WAL: %v", err)
	}
	defer db.Close()

	matches, err := filepath.Glob(path + ".wal.unreplayable-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("want one quarantined WAL, got %v", matches)
	}

	if err := EnsureSettingsSchema(db); err != nil {
		t.Fatal(err)
	}

	var n int
	err = db.QueryRow(`
		SELECT COUNT(*) FROM information_schema.columns
		WHERE table_name = 'users' AND column_name = 'session_epoch'
	`).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("session_epoch column missing after recovery (count=%d)", n)
	}

	// Sanity: quarantine name prefix is as documented.
	base := filepath.Base(matches[0])
	if !strings.HasPrefix(base, "settings.duckdb.wal.unreplayable-") {
		t.Fatalf("unexpected quarantine name: %s", base)
	}
}
