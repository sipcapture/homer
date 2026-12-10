package sqlvalidator

import "testing"

// PRAGMA is how DuckDB changes settings. Raw SQL is open to every logged-in
// user, so only the PRAGMA statements that report something may pass.
func TestRawSQLPragmaIsReadOnly(t *testing.T) {
	allowed := []string{
		"pragma show_tables",
		"PRAGMA show_tables_expanded",
		"PRAGMA show_databases",
		"PRAGMA database_size",
		"PRAGMA version",
		"PRAGMA table_info('hep_proto_1_call')",
		"PRAGMA table_info(homer_lake.main.hep_proto_1_call)",
		"PRAGMA storage_info('hep_proto_1_call')",
		"PRAGMA table_info('hep_proto_1_call') -- columns",
	}
	for _, sql := range allowed {
		if err := ValidateRawSQL(sql); err != nil {
			t.Errorf("%q: unexpected error: %v", sql, err)
		}
	}

	refused := []string{
		// Instance-wide settings: they hold until the node restarts.
		"PRAGMA memory_limit='64MB'",
		"PRAGMA threads=1",
		"PRAGMA max_temp_directory_size='1KB'",
		"PRAGMA enable_external_file_cache=false",
		"PRAGMA default_order='DESC'",
		// Makes every later query on the connection write to a chosen path.
		"PRAGMA enable_profiling",
		"PRAGMA enable_profiling='json'",
		"PRAGMA profiling_output='/var/lib/homer/catalog.sqlite'",
		"PRAGMA enable_profile",
		// Other statements with side effects.
		"PRAGMA force_checkpoint",
		"PRAGMA disable_optimizer",
		"PRAGMA enable_object_cache",
		"PRAGMA enable_verification",
		"PRAGMA disable_checkpoint_on_shutdown",
		// Spellings of the same thing.
		`PRAGMA "memory_limit"='64MB'`,
		"PRAGMA /* x */ memory_limit = '64MB'",
		"PRAGMA\tMEMORY_LIMIT='64MB'",
		// Its file column is the catalog DSN, with the PostgreSQL password.
		"PRAGMA database_list",
		// A read-only name does not make the assignment form acceptable.
		"PRAGMA table_info = 'hep_proto_1_call'",
		"PRAGMA show_databases = 1",
		"PRAGMA table_info('t') = 1",
		"PRAGMA table_info(1 + 1)",
		"PRAGMA table_info((SELECT 1))",
		"PRAGMA table_info('t'",
		"PRAGMA",
		"PRAGMA 'show_tables'",
	}
	for _, sql := range refused {
		if err := ValidateRawSQL(sql); err == nil {
			t.Errorf("%q: accepted, want an error", sql)
		}
	}
}
