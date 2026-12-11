// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package node

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/sqlvalidator"
	"github.com/sipcapture/homer-core/src/fsqlauth"
)

// These tests run raw SQL the way a logged-in user's query reaches a node:
// through POST /query and through the FlightSQL server, on a DuckDB opened like
// in production, sandbox on. /query runs SELECT and WITH only; FlightSQL runs
// every statement the validator accepts.

// rawQuery posts sql to the node's /query handler.
func rawQuery(t *testing.T, n *Node, sql string) (int, QueryResponse) {
	t.Helper()
	body, _ := json.Marshal(QueryRequest{SQL: sql})
	rr := httptest.NewRecorder()
	n.handleQuery(rr, httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader(body)))
	var resp QueryResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%q: response %q: %v", sql, rr.Body.String(), err)
	}
	return rr.Code, resp
}

func assertRawQueryRefused(t *testing.T, n *Node, sql string) {
	t.Helper()
	code, resp := rawQuery(t, n, sql)
	if code != http.StatusBadRequest || !strings.Contains(resp.Error, "SQL validation failed") {
		t.Errorf("%q: status %d success=%v error=%q rows=%d, want 400 SQL validation failed", sql, code, resp.Success, resp.Error, len(resp.Data))
	}
	if _, _, err := flightQuery(n, sql); err == nil {
		t.Errorf("%q: FlightSQL ran it", sql)
	}
}

// flightQuery runs sql the way fsqlServer.DoGetStatement does and returns the
// result as text.
func flightQuery(n *Node, query string) (string, int, error) {
	fs := &fsqlServer{node: n, lakeName: n.config.DuckLake.LakeName}
	// These tests are about what full SQL may reach.
	prepared, err := fs.prepareSQL(fsqlauth.WithFullSQL(context.Background(), true), query)
	if err != nil {
		return "", 0, err
	}
	rows, err := queryUserSQL(context.Background(), n.queryDB(), prepared)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", 0, err
	}
	var out strings.Builder
	count := 0
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return "", 0, err
		}
		fmt.Fprintf(&out, "%v\n", vals)
		count++
		if err := resultRowsExceeded(count); err != nil {
			return "", count, err
		}
	}
	return out.String(), count, rows.Err()
}

// sqliteLakeNode builds a lake with a SQLite catalog and three snapshots, and
// a node reading it with the sandbox on.
func sqliteLakeNode(t *testing.T, s3 config.S3Config) (*Node, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	data := filepath.Join(dir, "parquet") + "/"
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	catalog := filepath.Join(dir, "catalog.sqlite")

	w, err := sql.Open("duckdb", "")
	if err != nil {
		t.Skipf("duckdb unavailable: %v", err)
	}
	w.SetMaxOpenConns(1)
	for _, stmt := range []string{"LOAD ducklake;", "LOAD sqlite;"} {
		if _, err := w.Exec(stmt); err != nil {
			w.Close()
			t.Skipf("extension unavailable (%q): %v", stmt, err)
		}
	}
	for _, q := range []string{
		fmt.Sprintf("ATTACH 'ducklake:sqlite:%s' AS homer_lake (DATA_PATH '%s');", catalog, data),
		"CREATE TABLE homer_lake.main.hep_proto_1_call AS SELECT range AS id FROM range(5);",
		"INSERT INTO homer_lake.main.hep_proto_1_call SELECT range + 5 FROM range(5);",
		"DELETE FROM homer_lake.main.hep_proto_1_call WHERE id = 1;",
		"DETACH homer_lake;",
	} {
		if _, err := w.Exec(q); err != nil {
			w.Close()
			t.Skipf("writer setup %q: %v", q, err)
		}
	}
	w.Close()

	on := true
	cfg := &config.NodeConfig{
		DuckDBSandbox: &on,
		DuckLake: config.DuckLakeConfig{
			LakeName: "homer_lake",
			S3:       s3,
			Tuning:   config.DuckDBTuning{TempDirectory: filepath.Join(dir, "spill")},
			Volumes: []config.VolumeConfig{{
				Name: "default", Type: "local", Path: data,
				CatalogType: "sqlite", CatalogPath: catalog,
			}},
		},
	}
	db, vols, err := openNodeDuckDB(cfg)
	if err != nil {
		t.Skipf("node DuckDB unavailable: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &Node{config: cfg, db: db, volumes: vols}, db
}

func lakeSnapshots(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM ducklake_snapshots('homer_lake')").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestRawSQLCannotRewriteTheLake: `SELECT * FROM homer_lake.expire_snapshots()`
// is a SELECT to a keyword check and a maintenance run to DuckLake. The node
// attaches the lake writable, so the validator is what keeps it from running.
func TestRawSQLCannotRewriteTheLake(t *testing.T) {
	n, db := sqliteLakeNode(t, config.S3Config{})

	code, resp := rawQuery(t, n, "SELECT count(*) AS n FROM homer_lake.main.hep_proto_1_call")
	if code != http.StatusOK || !resp.Success || len(resp.Data) != 1 {
		t.Fatalf("plain search does not work in this setup: %d %+v", code, resp)
	}
	before := lakeSnapshots(t, db)
	if before < 3 {
		t.Fatalf("setup: %d snapshots, want at least 3", before)
	}
	var compression sql.NullString
	optionQuery := "SELECT max(value) FROM ducklake_options('homer_lake') WHERE option_name = 'parquet_compression' AND scope = 'GLOBAL'"
	if err := db.QueryRow(optionQuery).Scan(&compression); err != nil {
		t.Fatal(err)
	}

	for _, q := range []string{
		"SELECT * FROM homer_lake.expire_snapshots(older_than => now())",
		"SELECT * FROM ducklake_expire_snapshots('homer_lake', older_than => now())",
		"SELECT * FROM homer_lake.set_option('parquet_compression', 'uncompressed')",
		"SELECT * FROM ducklake_set_option('homer_lake', 'parquet_compression', 'uncompressed')",
		"SELECT * FROM ducklake_cleanup_old_files('homer_lake', cleanup_all => true)",
		"SELECT * FROM ducklake_delete_orphaned_files('homer_lake', cleanup_all => true)",
		"SELECT * FROM ducklake_merge_adjacent_files('homer_lake')",
		"SELECT * FROM ducklake_flush_inlined_data('homer_lake')",
		"SELECT * FROM __ducklake_metadata_homer_lake.ducklake_data_file",
		"SELECT * FROM sqlite_query('__ducklake_metadata_homer_lake', 'SELECT name FROM sqlite_master')",
		"PRAGMA memory_limit='64MB'",
		"PRAGMA enable_profiling",
	} {
		assertRawQueryRefused(t, n, q)
	}

	if after := lakeSnapshots(t, db); after != before {
		t.Errorf("snapshots went from %d to %d: raw SQL expired them", before, after)
	}
	var now sql.NullString
	if err := db.QueryRow(optionQuery).Scan(&now); err != nil {
		t.Fatal(err)
	}
	if now != compression {
		t.Errorf("lake option parquet_compression went from %v to %v: raw SQL changed it", compression, now)
	}

	// Reading history stays available.
	if code, resp := rawQuery(t, n, "SELECT snapshot_id FROM ducklake_snapshots('homer_lake')"); code != http.StatusOK || !resp.Success || len(resp.Data) != before {
		t.Errorf("ducklake_snapshots: %d %+v", code, resp)
	}
	for _, q := range []string{"PRAGMA version", "SHOW DATABASES", "DESCRIBE homer_lake.main.hep_proto_1_call", "SELECT snapshot_id FROM homer_lake.snapshots()"} {
		if _, rows, err := flightQuery(n, q); err != nil || rows == 0 {
			t.Errorf("%q over FlightSQL: %d rows, %v", q, rows, err)
		}
	}
}

// TestRawSQLCannotReadTheS3Keys: the node hands the S3 keys to DuckDB with
// SET, so they are settings that SQL can read back.
func TestRawSQLCannotReadTheS3Keys(t *testing.T) {
	const secret = "s3-secret-that-must-not-leave-the-node"
	n, db := sqliteLakeNode(t, config.S3Config{
		Region: "us-east-1", AccessKeyID: "AKIAHOMERTEST", SecretAccessKey: secret,
	})

	var stored string
	if err := db.QueryRow("SELECT current_setting('s3_secret_access_key')").Scan(&stored); err != nil || stored != secret {
		t.Skipf("the node no longer keeps the S3 secret as a DuckDB setting (%q, %v)", stored, err)
	}

	for _, q := range []string{
		"SELECT current_setting('s3_secret_access_key') AS k",
		"SELECT value FROM duckdb_settings() WHERE name = 's3_secret_access_key'",
		"SELECT setting FROM pg_settings WHERE name = 's3_secret_access_key'",
		"SELECT setting FROM pg_catalog.pg_settings WHERE name = 's3_secret_access_key'",
		// The same call, written so that a lexer that ends a string, a name
		// or a comment in another place than DuckDB does not see it.
		"SELECT $$" + strings.Repeat("é", 49) + "$$ AS a, current_setting('s3_secret_access_key') AS k",
		"SELECT 1 AS x$$, current_setting('s3_secret_access_key') AS y$$",
		"SELECT 1 AS x$a$, current_setting('s3_secret_access_key') AS y$a$",
		"SELECT 1 -- \r , current_setting('s3_secret_access_key') AS k",
		"SELECT current_setting\u200b('s3_secret_access_key') AS k",
		"SELECT current_setting\u2060('s3_secret_access_key') AS k",
		"SELECT current_setting\ufeff('s3_secret_access_key') AS k",
		"SELECT e'\\'' , current_setting('s3_secret_access_key') , e'\\''",
		"SELECT value FROM duckdb_settings\u200b() WHERE name = 's3_secret_access_key'",
		"SELECT e'a'\n'\\' , 1 AS x' , current_setting('s3_secret_access_key') , 'z'",
		"SELECT 1 /* /* */ ' */ , current_setting('s3_secret_access_key') /* ' */",
	} {
		code, resp := rawQuery(t, n, q)
		if out, _ := json.Marshal(resp); strings.Contains(string(out), secret) {
			t.Errorf("%q returned the S3 secret key", q)
		}
		if code != http.StatusBadRequest {
			t.Errorf("%q: status %d, want 400", q, code)
		}
		if out, _, err := flightQuery(n, q); err == nil {
			t.Errorf("%q: FlightSQL ran it (secret returned: %v)", q, strings.Contains(out, secret))
		}
	}
}

// reviewedTableFunctions are the table functions of the node's DuckDB that raw
// SQL may call: each one only reports something and returns no credentials.
// TestEveryTableFunctionIsClassified fails when DuckDB or an extension brings
// one that is neither here nor refused by the validator.
var reviewedTableFunctions = map[string]bool{
	"check_peg_parser": true, "duckdb_approx_database_count": true, "duckdb_columns": true,
	"duckdb_connection_count": true, "duckdb_constraints": true, "duckdb_coordinate_systems": true,
	"duckdb_dependencies": true, "duckdb_extensions": true, "duckdb_external_file_cache": true,
	"duckdb_functions": true, "duckdb_indexes": true, "duckdb_keywords": true,
	"duckdb_log_contexts": true, "duckdb_logs": true, "duckdb_logs_parsed": true,
	"duckdb_memory": true, "duckdb_optimizers": true, "duckdb_prepared_statements": true,
	"duckdb_profiling_settings": true, "duckdb_schemas": true, "duckdb_secret_types": true,
	"duckdb_sequences": true, "duckdb_table_sample": true, "duckdb_tables": true,
	"duckdb_temporary_files": true, "duckdb_types": true, "duckdb_variables": true,
	"duckdb_views":              true,
	"ducklake_current_snapshot": true, "ducklake_last_committed_snapshot": true,
	"ducklake_list_files": true, "ducklake_options": true, "ducklake_settings": true,
	"ducklake_snapshots": true, "ducklake_table_changes": true, "ducklake_table_deletions": true,
	"ducklake_table_info": true, "ducklake_table_insertions": true,
	"generate_series": true, "histogram": true, "histogram_values": true,
	"icu_calendar_names": true, "json_each": true, "json_tree": true,
	"pg_timezone_names": true,
	"pragma_collations": true, "pragma_database_size": true, "pragma_metadata_info": true,
	"pragma_platform": true, "pragma_show": true, "pragma_storage_info": true,
	"pragma_table_info": true, "pragma_user_agent": true, "pragma_version": true,
	"range": true, "repeat": true, "repeat_row": true, "sql_auto_complete": true,
	"summary": true, "test_all_types": true, "test_vector_types": true, "unnest": true,
}

func TestEveryTableFunctionIsClassified(t *testing.T) {
	_, db := sqliteLakeNode(t, config.S3Config{})

	rows, err := db.Query("SELECT DISTINCT function_name FROM duckdb_functions() WHERE function_type IN ('table', 'table_macro')")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	rows.Close()
	if len(names) < 50 {
		t.Fatalf("only %d table functions listed; the query no longer sees them", len(names))
	}
	sort.Strings(names)

	refused := func(sql string) bool { return sqlvalidator.ValidateRawSQL(sql) != nil }
	var unknown []string
	for _, name := range names {
		direct := refused("SELECT * FROM " + name + "('x')")
		if !direct && !reviewedTableFunctions[name] {
			unknown = append(unknown, name)
		}
		// DuckLake also runs ducklake_<name>('lake') as lake.<name>().
		if method, ok := strings.CutPrefix(name, "ducklake_"); ok && direct && !refused("SELECT * FROM homer_lake."+method+"('x')") {
			t.Errorf("%s is refused but homer_lake.%s() is not", name, method)
		}
	}
	if len(unknown) > 0 {
		t.Errorf("table functions that raw SQL can call and nobody reviewed: %s\n"+
			"Refuse them in sqlvalidator (blockedFunctions) or, when they only report something and return no credentials, add them to reviewedTableFunctions.",
			strings.Join(unknown, ", "))
	}
}

// TestPostgresRawSQLCannotReachTheCatalogDatabase: with a PostgreSQL catalog,
// __ducklake_metadata_<lake> is the PostgreSQL database itself. Raw SQL could
// read every table in it, run any statement there through postgres_execute,
// and read the DSN with its password.
func TestPostgresRawSQLCannotReachTheCatalogDatabase(t *testing.T) {
	dsn := os.Getenv("HOMER_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set HOMER_TEST_POSTGRES_DSN for PostgreSQL node integration")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := "homer_raw_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		_ = admin.Close(ctx)
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); _ = admin.Close(ctx) })
	pc, _ := pgx.ParseConfig(dsn)
	if pc.Password == "" {
		t.Fatal("HOMER_TEST_POSTGRES_DSN needs a password for this test")
	}
	u := url.URL{Scheme: "postgresql", Host: net.JoinHostPort(pc.Host, strconv.Itoa(int(pc.Port))), User: url.UserPassword(pc.User, pc.Password), Path: "/" + name, RawQuery: "sslmode=disable"}

	// Another application's table in the same database, as when the Homer
	// settings share it with the catalog.
	pg, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close(ctx)
	if _, err := pg.Exec(ctx, "CREATE TABLE users (username text, password_hash text, is_admin boolean); INSERT INTO users VALUES ('admin', 'bcrypt-hash-of-admin', true)"); err != nil {
		t.Fatal(err)
	}

	data := filepath.Join(t.TempDir(), "data") + "/"
	vol := config.VolumeConfig{Name: "default", Type: "local", CatalogType: "postgres", CatalogPath: u.String(), Path: data}
	writer, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	writer.SetMaxOpenConns(1)
	if _, err := writer.Exec("LOAD ducklake; LOAD postgres"); err != nil {
		t.Fatalf("load checksum-verified extensions (run scripts/download_duckdb_extensions.sh): %v", err)
	}
	if _, err := attachVolume(writer, "homer_lake", vol); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec("CREATE TABLE homer_lake.main.hep_proto_1_call (id BIGINT); INSERT INTO homer_lake.main.hep_proto_1_call VALUES (1)"); err != nil {
		t.Fatal(err)
	}

	on := true
	cfg := &config.NodeConfig{
		DuckDBSandbox: &on,
		DuckLake: config.DuckLakeConfig{
			LakeName: "homer_lake",
			Tuning:   config.DuckDBTuning{TempDirectory: filepath.Join(t.TempDir(), "spill")},
			Volumes:  []config.VolumeConfig{vol},
		},
	}
	db, vols, err := openNodeDuckDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n := &Node{config: cfg, db: db, volumes: vols}

	code, resp := rawQuery(t, n, "SELECT count(*) AS n FROM homer_lake.main.hep_proto_1_call")
	if code != http.StatusOK || !resp.Success || len(resp.Data) != 1 {
		t.Fatalf("plain search does not work in this setup: %d %+v", code, resp)
	}

	for _, q := range []string{
		"SELECT * FROM __ducklake_metadata_homer_lake.users",
		"SELECT * FROM __ducklake_metadata_homer_lake.public.users",
		`SELECT password_hash FROM "__ducklake_metadata_homer_lake"."users"`,
		"SELECT * FROM postgres_execute('__ducklake_metadata_homer_lake', 'INSERT INTO users VALUES (''intruder'', ''x'', true)')",
		"SELECT * FROM postgres_execute('__ducklake_metadata_homer_lake', 'DROP TABLE users')",
		"SELECT * FROM postgres_query('__ducklake_metadata_homer_lake', 'SELECT password_hash FROM users')",
		"PRAGMA database_list",
		"SELECT path FROM duckdb_databases()",
	} {
		code, resp := rawQuery(t, n, q)
		out, _ := json.Marshal(resp)
		if strings.Contains(string(out), "bcrypt-hash-of-admin") {
			t.Errorf("%q returned a row of another table in the catalog database", q)
		}
		if strings.Contains(string(out), pc.Password) {
			t.Errorf("%q returned the PostgreSQL password of the catalog", q)
		}
		if code != http.StatusBadRequest || !strings.Contains(resp.Error, "SQL validation failed") {
			t.Errorf("%q: status %d error=%q, want 400 SQL validation failed", q, code, resp.Error)
		}
		if text, _, err := flightQuery(n, q); err == nil {
			t.Errorf("%q: FlightSQL ran it (password returned: %v, other table returned: %v)", q,
				strings.Contains(text, pc.Password), strings.Contains(text, "bcrypt-hash-of-admin"))
		}
	}

	var users int
	if err := pg.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&users); err != nil {
		t.Errorf("the users table is gone: %v", err)
	} else if users != 1 {
		t.Errorf("users has %d rows, want 1: raw SQL wrote to the catalog database", users)
	}

	// What stays available names the lake without its DSN.
	text, _, err := flightQuery(n, "SHOW DATABASES")
	if err != nil || !strings.Contains(text, "homer_lake") || strings.Contains(text, pc.Password) {
		t.Errorf("SHOW DATABASES: %q %v", text, err)
	}
}

// TestPostgresCatalogOutageKeepsTheDSNOutOfErrors: when the catalog database
// is unreachable, DuckDB fails every query with the connection string it used.
// The node returns query errors to the caller.
func TestPostgresCatalogOutageKeepsTheDSNOutOfErrors(t *testing.T) {
	dsn := os.Getenv("HOMER_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set HOMER_TEST_POSTGRES_DSN for PostgreSQL node integration")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	name := "homer_out_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	dropped := false
	t.Cleanup(func() {
		if !dropped {
			_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		}
	})
	pc, _ := pgx.ParseConfig(dsn)
	if pc.Password == "" {
		t.Fatal("HOMER_TEST_POSTGRES_DSN needs a password for this test")
	}
	u := url.URL{Scheme: "postgresql", Host: net.JoinHostPort(pc.Host, strconv.Itoa(int(pc.Port))), User: url.UserPassword(pc.User, pc.Password), Path: "/" + name, RawQuery: "sslmode=disable"}

	data := filepath.Join(t.TempDir(), "data") + "/"
	vol := config.VolumeConfig{Name: "default", Type: "local", CatalogType: "postgres", CatalogPath: u.String(), Path: data}
	writer, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	writer.SetMaxOpenConns(1)
	if _, err := writer.Exec("LOAD ducklake; LOAD postgres"); err != nil {
		writer.Close()
		t.Fatalf("load checksum-verified extensions (run scripts/download_duckdb_extensions.sh): %v", err)
	}
	if _, err := attachVolume(writer, "homer_lake", vol); err != nil {
		writer.Close()
		t.Fatal(err)
	}
	if _, err := writer.Exec("CREATE TABLE homer_lake.main.hep_proto_1_call (id BIGINT); INSERT INTO homer_lake.main.hep_proto_1_call VALUES (1)"); err != nil {
		writer.Close()
		t.Fatal(err)
	}
	writer.Close()

	on := true
	cfg := &config.NodeConfig{
		DuckDBSandbox: &on,
		DuckLake: config.DuckLakeConfig{
			LakeName: "homer_lake",
			Tuning:   config.DuckDBTuning{TempDirectory: filepath.Join(t.TempDir(), "spill")},
			Volumes:  []config.VolumeConfig{vol},
		},
	}
	db, vols, err := openNodeDuckDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n := &Node{config: cfg, db: db, volumes: vols}

	const query = "SELECT count(*) AS n FROM homer_lake.main.hep_proto_1_call"
	if code, resp := rawQuery(t, n, query); code != http.StatusOK || !resp.Success {
		t.Fatalf("search before the outage: %d %+v", code, resp)
	}

	// The outage: the catalog database goes away under the node.
	if _, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
		t.Fatal(err)
	}
	dropped = true

	check := func(path, text string) {
		t.Helper()
		if text == "" {
			t.Errorf("%s: the query still works, so this test proves nothing", path)
			return
		}
		if strings.Contains(text, pc.Password) {
			t.Errorf("%s: the error carries the catalog password: %s", path, text)
		}
		if strings.Contains(text, pc.User+":") {
			t.Errorf("%s: the error carries the catalog user: %s", path, text)
		}
		if !strings.Contains(text, pc.Host) || !strings.Contains(text, name) {
			t.Errorf("%s: the error lost the host or database an operator needs: %s", path, text)
		}
	}
	_, resp := rawQuery(t, n, query)
	check("POST /query", resp.Error)
	_, _, err = flightQuery(n, query)
	if err == nil {
		check("FlightSQL", "")
	} else {
		check("FlightSQL", err.Error())
	}
}

// TestRawSQLResultIsBounded: /query buffers the whole result as Go values
// before it answers, which take many times the room the engine needs for the
// same rows. A result over the budget must fail the query.
//
// This does not cover a result that the engine itself cannot hold: the driver
// has DuckDB materialize the whole result before the first row is read, so
// `SELECT * FROM range(10000000000)` never gets as far as this budget.
func TestRawSQLResultIsBounded(t *testing.T) {
	n, _ := sqliteLakeNode(t, config.S3Config{})

	old := maxBufferedResultBytes
	maxBufferedResultBytes = 1 << 20
	t.Cleanup(func() { maxBufferedResultBytes = old })

	for _, q := range []string{
		"SELECT * FROM range(3000000)",
		"SELECT repeat('x', 10000) AS s FROM range(1000)",
	} {
		code, resp := rawQuery(t, n, q)
		if resp.Success || !strings.Contains(resp.Error, "too large") {
			t.Errorf("%q: status %d success=%v error=%q rows=%d, want a result too large error", q, code, resp.Success, resp.Error, len(resp.Data))
		}
	}

	// A result inside the budget is returned whole.
	if code, resp := rawQuery(t, n, "SELECT * FROM range(1000)"); code != http.StatusOK || !resp.Success || len(resp.Data) != 1000 {
		t.Errorf("range(1000): %d success=%v error=%q rows=%d", code, resp.Success, resp.Error, len(resp.Data))
	}
}

// TestRawSQLRowLimit: the driver has DuckDB build the whole result before the
// first row is read, outside memory_limit. Each of these queries passes the
// validator and used to grow the node until the kernel ended it.
func TestRawSQLRowLimit(t *testing.T) {
	n, _ := sqliteLakeNode(t, config.S3Config{})
	setResultRowLimit(1000)
	t.Cleanup(func() { setResultRowLimit(0) })

	for _, q := range []string{
		"SELECT * FROM range(10000000000)",
		"SELECT * FROM repeat('x', 10000000000)",
		"SELECT a.range FROM range(1000000) a, range(1000000) b",
		"WITH r AS (SELECT * FROM range(10000000000)) SELECT * FROM r",
	} {
		code, resp := rawQuery(t, n, q)
		if resp.Success || !strings.Contains(resp.Error, "too large") {
			t.Errorf("/query %q: status %d success=%v error=%q rows=%d, want a result too large error", q, code, resp.Success, resp.Error, len(resp.Data))
		}
		if _, rows, err := flightQuery(n, q); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("FlightSQL %q: %d rows, error %v, want a result too large error", q, rows, err)
		}
	}

	// /query refuses comments; FlightSQL takes them, and a trailing one must
	// not swallow the bracket that closes the wrapped query.
	if _, rows, err := flightQuery(n, "SELECT * FROM range(10000000000) -- comment"); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("FlightSQL with a trailing comment: %d rows, error %v, want a result too large error", rows, err)
	}

	// A result of exactly the limit is whole, in its order and with its names.
	code, resp := rawQuery(t, n, "SELECT range AS i, range AS j FROM range(1000) ORDER BY i DESC")
	if code != http.StatusOK || !resp.Success || len(resp.Data) != 1000 {
		t.Fatalf("1000 rows: %d success=%v error=%q rows=%d", code, resp.Success, resp.Error, len(resp.Data))
	}
	if first, last := fmt.Sprint(resp.Data[0]["i"]), fmt.Sprint(resp.Data[999]["j"]); first != "999" || last != "0" {
		t.Errorf("order or column names changed: first i=%s, last j=%s", first, last)
	}

	// Statements that are not wrapped still run.
	for _, q := range []string{"PRAGMA version", "SHOW DATABASES", "DESCRIBE homer_lake.main.hep_proto_1_call", "EXPLAIN SELECT 1"} {
		if _, rows, err := flightQuery(n, q); err != nil || rows == 0 {
			t.Errorf("%q over FlightSQL: %d rows, %v", q, rows, err)
		}
	}

	// A negative setting removes the limit.
	setResultRowLimit(-1)
	if _, resp := rawQuery(t, n, "SELECT * FROM range(5000)"); !resp.Success || len(resp.Data) != 5000 {
		t.Errorf("no limit: success=%v error=%q rows=%d", resp.Success, resp.Error, len(resp.Data))
	}
}

func TestBoundedSQL(t *testing.T) {
	setResultRowLimit(10)
	t.Cleanup(func() { setResultRowLimit(0) })
	for in, want := range map[string]string{
		"SELECT 1":                             "SELECT * FROM (SELECT 1\n) AS _homer_bounded LIMIT 11",
		" select 1 ; ":                         "SELECT * FROM (select 1\n) AS _homer_bounded LIMIT 11",
		"WITH a AS (SELECT 1) SELECT * FROM a": "SELECT * FROM (WITH a AS (SELECT 1) SELECT * FROM a\n) AS _homer_bounded LIMIT 11",
		"SHOW DATABASES":                       "SHOW DATABASES",
		"PRAGMA version":                       "PRAGMA version",
	} {
		if got := boundedSQL(in); got != want {
			t.Errorf("boundedSQL(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestNoInternalViewShowsTheCatalogPathOrTheS3Keys reads every view DuckDB
// ships through raw SQL. The table functions are covered by
// TestEveryTableFunctionIsClassified; a view over one of them needs no
// brackets and so gets past the call check of the validator.
func TestNoInternalViewShowsTheCatalogPathOrTheS3Keys(t *testing.T) {
	const secret = "s3-secret-that-must-not-leave-the-node"
	n, db := sqliteLakeNode(t, config.S3Config{
		Region: "us-east-1", AccessKeyID: "AKIAHOMERTEST", SecretAccessKey: secret,
	})

	// The paths of the attached databases. For the lake that is the catalog
	// it was attached with: a file here, the DSN with a PostgreSQL catalog.
	var paths []string
	pathRows, err := db.Query("SELECT path FROM duckdb_databases() WHERE path IS NOT NULL AND length(path) > 8")
	if err != nil {
		t.Fatal(err)
	}
	for pathRows.Next() {
		var path string
		if err := pathRows.Scan(&path); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	pathRows.Close()
	if len(paths) == 0 {
		t.Fatal("no attached database has a path; the test no longer knows what must stay hidden")
	}

	rows, err := db.Query("SELECT DISTINCT schema_name, view_name FROM duckdb_views() WHERE internal")
	if err != nil {
		t.Fatal(err)
	}
	var views []string
	for rows.Next() {
		var schema, name string
		if err := rows.Scan(&schema, &name); err != nil {
			t.Fatal(err)
		}
		views = append(views, name, schema+"."+name, "system."+schema+"."+name)
	}
	rows.Close()
	if len(views) < 60 {
		t.Fatalf("only %d internal views listed; the query no longer sees them", len(views)/3)
	}

	for _, view := range views {
		q := "SELECT * FROM " + view
		_, resp := rawQuery(t, n, q)
		out, _, _ := flightQuery(n, q)
		shown := out + fmt.Sprint(resp.Data)
		for _, path := range paths {
			if strings.Contains(shown, path) {
				t.Errorf("%q returns the path of an attached database (%s)", q, path)
			}
		}
		if strings.Contains(shown, secret) {
			t.Errorf("%q returns the S3 secret", q)
		}
	}
}
