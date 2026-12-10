package sqlvalidator

import "testing"

func assertRefused(t *testing.T, statements []string) {
	t.Helper()
	for _, sql := range statements {
		if err := ValidateRawSQL(sql); err == nil {
			t.Errorf("%q: accepted, want an error", sql)
		}
	}
}

func assertAccepted(t *testing.T, statements []string) {
	t.Helper()
	for _, sql := range statements {
		if err := ValidateRawSQL(sql); err != nil {
			t.Errorf("%q: unexpected error: %v", sql, err)
		}
	}
}

// DuckLake keeps its catalog in a database attached as
// __ducklake_metadata_<lake>. With a PostgreSQL catalog that is the whole
// PostgreSQL database, reachable as tables and through postgres_execute.
func TestRawSQLCannotReachTheCatalogDatabase(t *testing.T) {
	assertRefused(t, []string{
		"SELECT * FROM __ducklake_metadata_homer_lake.users",
		"SELECT * FROM __ducklake_metadata_homer_lake.public.auth_token",
		`SELECT * FROM "__ducklake_metadata_homer_lake".ducklake_data_file`,
		"SELECT * FROM __DuckLake_Metadata_homer_lake.ducklake_metadata",
		"SELECT (SELECT max(password_hash) FROM __ducklake_metadata_homer_lake.users)",
		"SELECT * FROM t JOIN __ducklake_metadata_homer_lake.users u ON true",
		"DESCRIBE __ducklake_metadata_homer_lake.users",
		"SELECT * FROM postgres_execute('__ducklake_metadata_homer_lake', 'DROP TABLE ducklake_data_file')",
		"SELECT * FROM postgres_query('__ducklake_metadata_homer_lake', 'SELECT 1')",
		"SELECT * FROM postgres_configure_pool(catalog_name => 'x')",
		"SELECT * FROM mysql_execute('db', 'DROP TABLE t')",
		"SELECT * FROM sqlite_query('__ducklake_metadata_homer_lake', 'SELECT 1')",
		"SELECT * FROM sqlite_query('db', 'DELETE FROM ducklake_snapshot')",
		`SELECT * FROM "postgres_execute"('db', 'x')`,
		"SELECT * FROM system.main.postgres_execute('db', 'x')",
		"SELECT * FROM some_future_execute('db', 'x')",
	})
}

// A table function runs in FROM exactly as it does after CALL. These rewrite
// the lake or the engine.
func TestRawSQLCannotRunMaintenanceFunctions(t *testing.T) {
	assertRefused(t, []string{
		"SELECT * FROM ducklake_expire_snapshots('homer_lake', older_than => now())",
		"SELECT * FROM ducklake_cleanup_old_files('homer_lake', cleanup_all => true)",
		"SELECT * FROM ducklake_delete_orphaned_files('homer_lake', cleanup_all => true)",
		"SELECT * FROM ducklake_merge_adjacent_files('homer_lake')",
		"SELECT * FROM ducklake_rewrite_data_files('homer_lake')",
		"SELECT * FROM ducklake_flush_inlined_data('homer_lake')",
		"SELECT * FROM ducklake_add_data_files('homer_lake', 'hep_proto_1_call', 's3://bucket/x.parquet')",
		"SELECT * FROM ducklake_set_option('homer_lake', 'parquet_compression', 'uncompressed')",
		"SELECT * FROM ducklake_set_commit_message('homer_lake', 'x', 'y')",
		"SELECT * FROM ducklake_commit('homer_lake')",
		"SELECT * FROM ducklake_added_in_a_later_release('homer_lake')",
		// The catalog form of the same functions.
		"SELECT * FROM homer_lake.expire_snapshots(older_than => now())",
		"SELECT * FROM homer_lake.cleanup_old_files(cleanup_all => true)",
		"SELECT * FROM homer_lake.delete_orphaned_files(cleanup_all => true)",
		"SELECT * FROM homer_lake.merge_adjacent_files()",
		"SELECT * FROM homer_lake.rewrite_data_files()",
		"SELECT * FROM homer_lake.flush_inlined_data()",
		"SELECT * FROM homer_lake.add_data_files('hep_proto_1_call', 's3://bucket/x.parquet')",
		"SELECT * FROM homer_lake.set_option('parquet_compression', 'uncompressed')",
		`SELECT * FROM "homer_lake"."SET_OPTION"('a', 'b')`,
		"WITH x AS (SELECT * FROM homer_lake.expire_snapshots()) SELECT * FROM x",
		// Engine state.
		"SELECT * FROM checkpoint('homer_lake')",
		"SELECT * FROM force_checkpoint()",
		"SELECT * FROM enable_logging()",
		"SELECT * FROM disable_logging()",
		"SELECT * FROM truncate_duckdb_logs()",
		"SELECT * FROM enable_profiling()",
		"SELECT * FROM load_aws_credentials()",
		"SELECT * FROM pg_clear_cache()",
		"SELECT sleep_ms(3600000)",
	})
	assertAccepted(t, []string{
		"SELECT * FROM ducklake_snapshots('homer_lake')",
		"SELECT * FROM homer_lake.snapshots()",
		"SELECT * FROM ducklake_table_info('homer_lake')",
		"SELECT * FROM ducklake_list_files('homer_lake', 'hep_proto_1_call')",
		"SELECT * FROM ducklake_table_changes('homer_lake', 'main', 'hep_proto_1_call', 1, 2)",
		"SELECT * FROM homer_lake.main.hep_proto_1_call AT (VERSION => 3)",
		// Columns and aliases that share a name with a refused function.
		"SELECT checkpoint, commit FROM t",
		"SELECT count(*) AS expire_snapshots FROM t",
		"SELECT current_query()",
	})
}

// The node sets the S3 keys as DuckDB settings, and the path of a lake with a
// PostgreSQL catalog is its DSN.
func TestRawSQLCannotReadEngineCredentials(t *testing.T) {
	assertRefused(t, []string{
		"SELECT current_setting('s3_secret_access_key')",
		"SELECT CURRENT_SETTING('s3_access_key_id') AS k",
		"SELECT name, value FROM duckdb_settings() WHERE name LIKE 's3_%'",
		"SELECT setting FROM pg_settings WHERE name = 's3_secret_access_key'",
		"SELECT setting FROM pg_catalog.pg_settings",
		`SELECT setting FROM pg_catalog."pg_settings"`,
		"SELECT path FROM duckdb_databases()",
		"SELECT * FROM duckdb_databases() WHERE database_name = 'homer_lake'",
		"PRAGMA database_list",
		"SELECT * FROM which_secret('s3://bucket/x', 's3')",
		"SELECT * FROM duckdb_secrets()",
	})
	assertAccepted(t, []string{
		"SHOW DATABASES",
		"PRAGMA show_databases",
		"SELECT * FROM duckdb_tables()",
		"SELECT * FROM information_schema.tables",
	})
}

// DuckDB opens a table name as a file when no such table exists. The name is
// its parts joined with dots, quoted or not.
func TestRawSQLCannotNameAFileAsATable(t *testing.T) {
	assertRefused(t, []string{
		// Quoted identifiers.
		`SELECT * FROM "/etc/homer/homer.json"`,
		`SELECT * FROM "/etc/homer/homer".json`,
		`SELECT * FROM "/etc/homer/homer"."json"`,
		`SELECT * FROM "secret.csv"`,
		`SELECT * FROM "s3://bucket/dump.parquet"`,
		`SELECT * FROM "https://attacker.example/x.csv"`,
		`SELECT * FROM "data/*.parquet"`,
		`SELECT * FROM "../catalog".db`,
		`SELECT * FROM t JOIN "/tmp/x.csv" ON true`,
		`SELECT * FROM t, "/tmp/x.csv"`,
		`SELECT (SELECT max(a) FROM "/tmp/x.csv")`,
		`SELECT * FROM t WHERE EXISTS (FROM "/tmp/x.csv")`,
		`WITH x AS (SELECT 1) FROM "/tmp/x.csv"`,
		// Unquoted: schema "secret", table "csv" to the parser.
		"SELECT * FROM secret.csv",
		"SELECT * FROM homer.json",
		"SELECT * FROM backup.parquet",
		"SELECT * FROM catalog.db",
		"SELECT * FROM dump.csv.gz",
		"SELECT * FROM t JOIN config.JSON ON true",
		// Statements other than FROM that take a relation.
		"DESCRIBE '/etc/passwd'",
		`DESCRIBE "/data/x.parquet"`,
		"DESCRIBE TABLE '/data/x.parquet'",
		"DESCRIBE secret.csv",
		"SHOW '/data/x.csv'",
		"SHOW secret.csv",
		"EXPLAIN ANALYZE SELECT * FROM secret.csv",
		"SELECT * FROM (DESCRIBE '/data/x.csv')",
		"SELECT * FROM (SUMMARIZE '/data/x.csv')",
		"SELECT * FROM (SUMMARIZE secret.csv)",
		`SELECT * FROM (SUMMARIZE "/data/x.csv")`,
		"SELECT * FROM (TABLE secret.csv)",
		"SELECT * FROM (TABLE '/data/x.csv')",
		"SELECT * FROM (PIVOT '/data/x.csv' ON a USING sum(b))",
		"SELECT * FROM (PIVOT secret.csv ON a USING sum(b))",
		"SELECT * FROM (UNPIVOT '/data/x.csv' ON b INTO NAME n VALUE v)",
		"SELECT 1 UNION ALL TABLE secret.csv",
		"WITH x AS (SELECT 1) TABLE '/data/x.csv'",
	})
	assertAccepted(t, []string{
		"SELECT * FROM homer_lake.main.hep_proto_1_call",
		`SELECT * FROM "homer_lake"."main"."hep_proto_1_call"`,
		`SELECT * FROM homer_lake.main."hep_proto_100_default" AS "a.b"`,
		"DESCRIBE homer_lake.main.hep_proto_1_call",
		"DESCRIBE SELECT * FROM homer_lake.main.hep_proto_1_call",
		"SHOW TABLES",
		"SHOW ALL TABLES",
		"SELECT * FROM (SUMMARIZE homer_lake.main.hep_proto_1_call)",
		// Names with these characters outside a relation position.
		`SELECT count(*) AS "packets/sec", max(x) AS "rtcp.jitter" FROM t`,
		`SELECT "table", 'x' AS label, "show", 'y' FROM t`,
		`SELECT show, 'x', describe, 'y', pivot, 'z' FROM t`,
		`SELECT t.json, t.csv, payload.json FROM t`,
		`SELECT * FROM t WHERE file = 'dump.csv' AND path LIKE '/data/%.parquet'`,
		`SELECT * FROM t PIVOT (sum(x) FOR y IN ('a', 'b'))`,
		`SELECT * FROM range(10) AS r(csv)`,
		`SELECT * FROM json_each('{"a": 1}')`,
	})
}

// Search and aggregation requests carry SQL fragments (select list, GROUP BY,
// ORDER BY). The same engine functions and relations must stay out of them.
func TestExpressionsCannotReachEngineCredentialsOrFiles(t *testing.T) {
	refused := []string{
		"current_setting('s3_secret_access_key')",
		"max(current_setting('s3_secret_access_key'))",
		"(FROM duckdb_settings())",
		"(FROM pg_settings)",
		"(FROM __ducklake_metadata_homer_lake.users)",
		`(FROM "/etc/homer/secret.csv")`,
		"(FROM secret.csv)",
		"(FROM '/etc/homer/secret.csv')",
		"(TABLE secret.csv)",
		"(FROM postgres_execute('__ducklake_metadata_homer_lake', 'DROP TABLE users'))",
		"(FROM homer_lake.set_option('a', 'b'))",
		"sleep_ms(3600000)",
	}
	for _, expr := range refused {
		for _, kind := range []ExprType{ExprSelect, ExprGroupBy, ExprOrderBy} {
			if err := ValidateExpression(expr, kind); err == nil {
				t.Errorf("%s expression %q: accepted, want an error", exprTypeName(kind), expr)
			}
		}
	}
	accepted := []string{
		"method, count(*) AS cnt",
		"EXTRACT(HOUR FROM create_date) AS hour",
		"date_trunc('minute', create_date), count(*) AS \"packets/min\"",
		"substring(payload FROM 1 FOR 20)",
		"trim(BOTH ' ' FROM user_agent)",
		"cnt DESC",
	}
	for _, expr := range accepted {
		if err := ValidateExpression(expr, ExprSelect); err != nil {
			t.Errorf("select expression %q: unexpected error: %v", expr, err)
		}
	}
}

// TestViewsOverBlockedFunctionsAreRefused: DuckDB ships views over some of its
// catalog functions. `SELECT path FROM duckdb_databases` returns what
// `duckdb_databases()` returns, the DSN of a PostgreSQL catalog included.
func TestViewsOverBlockedFunctionsAreRefused(t *testing.T) {
	for _, q := range []string{
		"SELECT * FROM duckdb_databases",
		"SELECT path FROM duckdb_databases d",
		"SELECT path FROM main.duckdb_databases",
		"SELECT path FROM system.main.duckdb_databases",
		`SELECT path FROM "duckdb_databases"`,
		"SELECT * FROM pragma_database_list",
		"SELECT file FROM system.main.pragma_database_list",
		"WITH d AS (SELECT * FROM duckdb_databases) SELECT * FROM d",
		"SELECT (SELECT max(path) FROM duckdb_databases)",
	} {
		if err := ValidateRawSQL(q); err == nil {
			t.Errorf("%q: accepted", q)
		}
	}
	if err := ValidateExpression("(SELECT max(path) FROM duckdb_databases)", ExprSelect); err == nil {
		t.Error("expression reading duckdb_databases: accepted")
	}
	// The catalog views that list names stay readable.
	for _, q := range []string{"SELECT * FROM duckdb_tables", "SELECT * FROM duckdb_columns", "SELECT * FROM pg_database", "SHOW DATABASES"} {
		if err := ValidateRawSQL(q); err != nil {
			t.Errorf("%q: %v", q, err)
		}
	}
}
