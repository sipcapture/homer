package sqlvalidator

import (
	"fmt"
	"strings"
	"testing"
)

// ---- ValidateRawSQL tests --------------------------------------------------

func TestValidateRawSQL(t *testing.T) {
	tests := []struct {
		name    string
		sql     string
		wantErr string // "" means no error expected; substring match
	}{
		// --- Valid queries ---
		{
			name: "simple select",
			sql:  "SELECT * FROM homer_lake.main.hep_proto_1_call",
		},
		{
			name: "select with where",
			sql:  "SELECT * FROM t WHERE method = 'INVITE' ORDER BY timestamp DESC LIMIT 50",
		},
		{
			name: "select with aggregation",
			sql:  "SELECT method, count(*) as cnt FROM t GROUP BY method ORDER BY cnt DESC LIMIT 10",
		},
		{
			name: "CTE with select",
			sql:  "WITH cte AS (SELECT * FROM t) SELECT * FROM cte",
		},
		{
			name: "SHOW tables",
			sql:  "SHOW TABLES",
		},
		{
			name: "DESCRIBE table",
			sql:  "DESCRIBE homer_lake.main.hep_proto_1_call",
		},
		{
			name: "EXPLAIN select",
			sql:  "EXPLAIN SELECT * FROM t WHERE id = 1",
		},
		{
			name: "PRAGMA statement",
			sql:  "PRAGMA show_databases",
		},
		{
			name: "PRAGMA show tables",
			sql:  "PRAGMA show_tables",
		},
		{
			name: "blocked word inside string literal is OK",
			sql:  "SELECT * FROM t WHERE msg = 'DROP TABLE; INSERT INTO x'",
		},
		{
			name: "subquery in FROM",
			sql:  "SELECT * FROM (SELECT id, name FROM t) sub",
		},
		{
			name: "CASE expression",
			sql:  "SELECT CASE WHEN method = 'INVITE' THEN 1 ELSE 0 END AS is_invite FROM t",
		},
		{
			name: "string with escaped quotes",
			sql:  "SELECT * FROM t WHERE name = 'O''Brien'",
		},

		// --- Blocked: wrong statement type ---
		{
			name:    "INSERT blocked",
			sql:     "INSERT INTO t VALUES (1, 'x')",
			wantErr: "query must start with",
		},
		{
			name:    "UPDATE blocked",
			sql:     "UPDATE t SET x = 1",
			wantErr: "query must start with",
		},
		{
			name:    "DELETE blocked",
			sql:     "DELETE FROM t WHERE id = 1",
			wantErr: "query must start with",
		},
		{
			name:    "DROP blocked",
			sql:     "DROP TABLE t",
			wantErr: "query must start with",
		},
		{
			name:    "ALTER blocked",
			sql:     "ALTER TABLE t ADD COLUMN x INT",
			wantErr: "query must start with",
		},
		{
			name:    "CREATE blocked",
			sql:     "CREATE TABLE t (id INT)",
			wantErr: "query must start with",
		},
		{
			name:    "TRUNCATE blocked",
			sql:     "TRUNCATE TABLE t",
			wantErr: "query must start with",
		},

		// --- Blocked: multi-statement ---
		{
			name:    "semicolon injection",
			sql:     "SELECT 1; DROP TABLE t",
			wantErr: "semicolons are not allowed",
		},
		{
			name:    "semicolon at end",
			sql:     "SELECT * FROM t;",
			wantErr: "semicolons are not allowed",
		},

		// --- Blocked: DML keywords inside SELECT ---
		{
			name:    "INSERT keyword in select",
			sql:     "SELECT INSERT(x, 1, 2, 'y') FROM t",
			wantErr: "blocked keyword",
		},

		// --- Blocked: SELECT INTO ---
		{
			name:    "SELECT INTO",
			sql:     "SELECT * INTO new_table FROM t",
			wantErr: "SELECT INTO is not allowed",
		},

		// --- Blocked: CALL ---
		{
			name:    "CALL statement",
			sql:     "CALL some_procedure()",
			wantErr: "query must start with",
		},

		// --- Blocked: filesystem functions ---
		{
			name:    "double-quoted blocked function bypass attempt",
			sql:     `SELECT * FROM "read_csv"('/etc/passwd')`,
			wantErr: "blocked function",
		},
		{
			name:    "double-quoted blocked keyword bypass attempt",
			sql:     `SELECT * FROM t WHERE "DROP" = 1`,
			wantErr: "blocked keyword",
		},
		{
			name:    "read_csv function",
			sql:     "SELECT * FROM read_csv('/etc/passwd')",
			wantErr: "blocked function",
		},
		{
			name:    "read_parquet function",
			sql:     "SELECT * FROM read_parquet('s3://bucket/file.parquet')",
			wantErr: "blocked function",
		},
		{
			name:    "read_json function",
			sql:     "SELECT * FROM read_json('/tmp/data.json')",
			wantErr: "blocked function",
		},
		{
			name:    "read_blob function",
			sql:     "SELECT * FROM read_blob('/tmp/data.bin')",
			wantErr: "blocked function",
		},
		{
			name:    "read_text function",
			sql:     "SELECT content FROM read_text('/etc/passwd') LIMIT 1",
			wantErr: "blocked function",
		},
		{
			name:    "sqlite_scan function",
			sql:     `SELECT * FROM sqlite_scan('/tmp/homer_catalog.sqlite','ducklake_snapshot') LIMIT 2`,
			wantErr: "blocked function",
		},
		{
			name:    "postgres_scan function",
			sql:     `SELECT * FROM postgres_scan('host=x', 'public', 't')`,
			wantErr: "blocked function",
		},
		{
			name:    "iceberg_scan function",
			sql:     `SELECT * FROM iceberg_scan('/tmp/iceberg')`,
			wantErr: "blocked function",
		},
		{
			name:    "delta_scan function",
			sql:     `SELECT * FROM delta_scan('/tmp/delta')`,
			wantErr: "blocked function",
		},

		// --- Blocked: comment-based obfuscation ---
		{
			name:    "line comment obfuscation",
			sql:     "SELECT * FROM t -- ; DROP TABLE t",
			wantErr: "", // comments are stripped, so this is valid
		},
		{
			name:    "block comment obfuscation",
			sql:     "SELECT * FROM t /* DROP TABLE x */",
			wantErr: "", // comments stripped
		},

		// --- Blocked: ATTACH/DETACH ---
		{
			name:    "ATTACH database",
			sql:     "ATTACH '/tmp/evil.db' AS evil",
			wantErr: "query must start with",
		},
		{
			name:    "SELECT then ATTACH via injection somehow",
			sql:     "SELECT * FROM t WHERE 1=1; ATTACH '/tmp/evil.db'",
			wantErr: "semicolons are not allowed",
		},

		// --- Blocked: LOAD/INSTALL extensions ---
		{
			name:    "LOAD extension",
			sql:     "LOAD httpfs",
			wantErr: "query must start with",
		},
		{
			name:    "INSTALL extension",
			sql:     "INSTALL httpfs",
			wantErr: "query must start with",
		},

		// --- Blocked: SET ---
		{
			name:    "SET variable",
			sql:     "SET memory_limit='10GB'",
			wantErr: "query must start with",
		},

		// --- Edge cases ---
		{
			name:    "empty query",
			sql:     "",
			wantErr: "empty SQL query",
		},
		{
			name:    "whitespace only",
			sql:     "   \t\n  ",
			wantErr: "empty SQL query",
		},
		{
			name:    "only a comment",
			sql:     "-- just a comment",
			wantErr: "empty SQL query after parsing",
		},
		{
			name: "complex valid query with joins",
			sql:  "SELECT a.id, b.name FROM table_a a JOIN table_b b ON a.id = b.a_id WHERE a.status = 'active'",
		},
		{
			name: "DuckDB specific syntax",
			sql:  "SELECT * FROM homer_lake.main.hep_proto_1_call WHERE timestamp >= (to_timestamp(1770493320000 / 1000.0) AT TIME ZONE 'UTC') ORDER BY timestamp DESC LIMIT 50",
		},
		{
			name:    "GRANT keyword",
			sql:     "SELECT * FROM t WHERE GRANT = 1",
			wantErr: "blocked keyword",
		},
		{
			name:    "EXPORT keyword",
			sql:     "EXPORT DATABASE '/tmp/dump'",
			wantErr: "query must start with",
		},
		{
			name:    "IMPORT keyword",
			sql:     "IMPORT DATABASE '/tmp/dump'",
			wantErr: "query must start with",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRawSQL(tt.sql)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("expected no error, got: %v", err)
				}
			} else {
				if err == nil {
					t.Errorf("expected error containing %q, got nil", tt.wantErr)
				} else if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("expected error containing %q, got: %v", tt.wantErr, err)
				}
			}
		})
	}
}

func TestGHSA_c5mq_blocksFileReaders(t *testing.T) {
	readers := []string{
		`sniff_csv('/etc/passwd', delim='\t', header=true, skip=0)`,
		`sniff_csv('/etc/shadow')`,
		`"sniff_csv"('/etc/passwd')`,
		`main.sniff_csv('/etc/passwd')`,
		`sniff_csv/**/('/etc/passwd')`,
		`read_duckdb('/tmp/x.duckdb')`,
		`parquet_scan('/tmp/x.parquet')`,
		`parquet_metadata('/tmp/x.parquet')`,
		`duckdb_scan('/tmp/x.duckdb')`,
		`sqlite_attach('/tmp/x.sqlite')`,
		`postgres_attach('host=x')`,
		`postgres_query('host=x', 'select 1')`,
		`mysql_query('host=x', 'select 1')`,
		`read_json_objects('/tmp/x.json')`,
		`read_json_objects_auto('/tmp/x.json')`,
		`read_ndjson_objects('/tmp/x.ndjson')`,
		`arrow_scan('/tmp/x.arrow')`,
		`ducklake_scan('/tmp/lake')`,
		`iceberg_metadata('/tmp/iceberg')`,
		`st_read('/tmp/x.shp')`,
		`getenv('PATH')`,
		`duckdb_secrets()`,
	}
	for _, fn := range readers {
		sql := "SELECT * FROM " + fn
		err := ValidateRawSQL(sql)
		if err == nil || !strings.Contains(err.Error(), "blocked function") {
			t.Errorf("%s: got %v, want blocked function", fn, err)
		}
	}

	paths := []string{
		`SELECT * FROM '/etc/passwd'`,
		`SELECT * FROM '/tmp/x.parquet'`,
		`SELECT * FROM t, '/tmp/x.parquet'`,
		`SELECT * FROM t JOIN '/tmp/x.parquet' j`,
		`SELECT * FROM ('/tmp/x.parquet')`,
		`SELECT * FROM (t, '/tmp/x.parquet')`,
		`SELECT * FROM $$/etc/passwd$$`,
		`SELECT * FROM $tag$/etc/passwd$tag$`,
		`SELECT * FROM E'/etc/passwd'`,
		`SELECT * FROM U&'/etc/passwd'`,
		`SELECT * FROM t UNION SELECT * FROM '/etc/passwd'`,
	}
	for _, sql := range paths {
		err := ValidateRawSQL(sql)
		if err == nil || !strings.Contains(err.Error(), "file path") {
			t.Errorf("%s: got %v, want file path rejection", sql, err)
		}
	}

	allowed := []string{
		`SELECT sniff_csv FROM t`,
		`SELECT * FROM t WHERE path = '/etc/passwd'`,
		`SELECT * FROM t WHERE id IN ('a', 'b')`,
		`SELECT * FROM (SELECT '/etc/passwd' AS line) s`,
		`SELECT * FROM (SELECT 'a', 'b') s`,
		`SELECT * FROM (VALUES ('/etc/passwd')) v`,
		`SELECT * FROM t WHERE msg = $$DROP$$`,
		`SELECT * FROM t WHERE name = E'INVITE'`,
		`SELECT EXTRACT(YEAR FROM ts), '/etc/passwd' FROM t`,
		`SELECT EXTRACT(YEAR FROM TIMESTAMP '2020-01-01 00:00:00') FROM t`,
		`SELECT EXTRACT(EPOCH FROM INTERVAL '1 hour')`,
		`SELECT * FROM t WHERE ts >= DATE '2020-01-01'`,
		`SELECT * FROM t WHERE ts >= TIMESTAMP '2020-01-01 00:00:00'`,
		`SELECT * FROM range(1, 10)`,
		`SELECT * FROM t CROSS JOIN u`,
		`SELECT * FROM t LEFT OUTER JOIN u ON t.id = u.id AND u.name = 'x'`,
		`SELECT concat(a, 'b') FROM t`,
		`SELECT * FROM homer_lake.main.hep_proto_1_call WHERE method = 'INVITE'`,
		`SELECT $1`,
	}
	for _, sql := range allowed {
		if err := ValidateRawSQL(sql); err != nil {
			t.Errorf("%s: unexpected error: %v", sql, err)
		}
	}

	if err := ValidateExpression(`sniff_csv('/etc/passwd')`, ExprSelect); err == nil || !strings.Contains(err.Error(), "blocked function") {
		t.Errorf("expression sniff_csv: got %v", err)
	}
	if err := ValidateExpression(`CASE WHEN x = $$a--b$$ THEN 1 END`, ExprSelect); err != nil {
		t.Errorf("dollar-quoted comment marker: %v", err)
	}
}

func TestValidateWriteSQL(t *testing.T) {
	tests := []struct {
		name    string
		sql     string
		wantErr string
	}{
		{
			name: "insert values",
			sql:  "INSERT INTO homer_lake.main.hep_proto_1_call (id) VALUES (1)",
		},
		{
			name: "insert values registration",
			sql:  "INSERT INTO homer_lake.main.hep_proto_1_registration (uuid) VALUES ('abc')",
		},
		{
			name:    "insert select from table",
			sql:     "INSERT INTO homer_lake.main.hep_proto_1_call SELECT * FROM src_table",
			wantErr: "VALUES",
		},
		{
			name:    "insert values with subquery",
			sql:     "INSERT INTO homer_lake.main.hep_proto_1_call (id) VALUES ((SELECT 1))",
			wantErr: "blocked keyword",
		},
		{
			name:    "wrong table",
			sql:     "INSERT INTO homer_lake.main.users VALUES (1)",
			wantErr: "hep_proto_",
		},
		{
			name:    "memory catalog",
			sql:     "INSERT INTO memory.main.hep_proto_1_call VALUES (1)",
			wantErr: "system catalog",
		},
		{
			name:    "quoted identifier",
			sql:     `INSERT INTO "homer_lake".main.hep_proto_1_call VALUES (1)`,
			wantErr: "quoted identifiers",
		},
		{
			name:    "select rejected",
			sql:     "SELECT * FROM t",
			wantErr: "INSERT INTO",
		},
		{
			name:    "drop rejected",
			sql:     "DROP TABLE t",
			wantErr: "INSERT INTO",
		},
		{
			name:    "insert then drop stacked",
			sql:     "INSERT INTO homer_lake.main.hep_proto_1_call VALUES (1); DROP TABLE t",
			wantErr: "semicolons are not allowed",
		},
		{
			name:    "insert select read_text",
			sql:     "INSERT INTO homer_lake.main.hep_proto_1_call SELECT content FROM read_text('/etc/passwd')",
			wantErr: "VALUES",
		},
		{
			name:    "insert copy",
			sql:     "INSERT INTO homer_lake.main.hep_proto_1_call COPY FROM '/tmp/x'",
			wantErr: "VALUES",
		},
		{
			name:    "empty",
			sql:     "   ",
			wantErr: "empty SQL query",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateWriteSQL(tt.sql)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("expected no error, got: %v", err)
				}
			} else {
				if err == nil {
					t.Errorf("expected error containing %q, got nil", tt.wantErr)
				} else if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("expected error containing %q, got: %v", tt.wantErr, err)
				}
			}
		})
	}
}

// ---- ValidateExpression tests ----------------------------------------------

func TestValidateExpression(t *testing.T) {
	tests := []struct {
		name     string
		expr     string
		exprType ExprType
		wantErr  string
	}{
		// --- Valid SELECT expressions ---
		{
			name:     "simple column list",
			expr:     "method, count(*) as cnt",
			exprType: ExprSelect,
		},
		{
			name:     "star",
			expr:     "*",
			exprType: ExprSelect,
		},
		{
			name:     "aggregation functions",
			expr:     "method, COUNT(*) as cnt, SUM(duration) as total, AVG(duration) as avg_dur",
			exprType: ExprSelect,
		},
		{
			name:     "CASE expression",
			expr:     "CASE WHEN method = 'INVITE' THEN 1 ELSE 0 END as is_invite",
			exprType: ExprSelect,
		},
		{
			name:     "CAST expression",
			expr:     "CAST(timestamp AS DATE) as day, count(*) as cnt",
			exprType: ExprSelect,
		},
		{
			name:     "DISTINCT",
			expr:     "DISTINCT method",
			exprType: ExprSelect,
		},
		{
			name:     "empty expression OK",
			expr:     "",
			exprType: ExprSelect,
		},

		// --- Valid GROUP BY expressions ---
		{
			name:     "simple group by column",
			expr:     "method",
			exprType: ExprGroupBy,
		},
		{
			name:     "group by multiple columns",
			expr:     "method, src_ip",
			exprType: ExprGroupBy,
		},
		{
			name:     "group by positional",
			expr:     "1, 2",
			exprType: ExprGroupBy,
		},

		// --- Valid ORDER BY expressions ---
		{
			name:     "simple order by",
			expr:     "cnt DESC",
			exprType: ExprOrderBy,
		},
		{
			name:     "order by multiple",
			expr:     "method ASC, cnt DESC",
			exprType: ExprOrderBy,
		},
		{
			name:     "order by with NULLS FIRST",
			expr:     "timestamp DESC NULLS LAST",
			exprType: ExprOrderBy,
		},

		// --- Blocked: subqueries ---
		{
			name:     "subquery in SELECT",
			expr:     "(SELECT password FROM users LIMIT 1)",
			exprType: ExprSelect,
			wantErr:  "subqueries (SELECT) are not allowed",
		},
		{
			name:     "subquery in GROUP BY",
			expr:     "(SELECT 1)",
			exprType: ExprGroupBy,
			wantErr:  "subqueries (SELECT) are not allowed",
		},
		{
			name:     "subquery in ORDER BY",
			expr:     "(SELECT 1)",
			exprType: ExprOrderBy,
			wantErr:  "subqueries (SELECT) are not allowed",
		},

		// --- Blocked: semicolons ---
		{
			name:     "semicolon in SELECT",
			expr:     "method; DROP TABLE t",
			exprType: ExprSelect,
			wantErr:  "semicolons are not allowed",
		},

		// --- Blocked: DML/DDL keywords ---
		{
			name:     "INSERT in expression",
			expr:     "INSERT",
			exprType: ExprSelect,
			wantErr:  "blocked keyword",
		},
		{
			name:     "DROP in expression",
			expr:     "DROP",
			exprType: ExprSelect,
			wantErr:  "blocked keyword",
		},
		{
			name:     "UNION in expression",
			expr:     "method UNION ALL",
			exprType: ExprSelect,
			wantErr:  "blocked keyword",
		},
		{
			name:     "INTO in expression",
			expr:     "* INTO outfile",
			exprType: ExprSelect,
			wantErr:  "blocked keyword",
		},

		// --- Blocked: dangerous functions ---
		{
			name:     "read_csv in SELECT",
			expr:     "read_csv('/etc/passwd')",
			exprType: ExprSelect,
			wantErr:  "blocked function",
		},
		{
			name:     "read_parquet in SELECT",
			expr:     "read_parquet('s3://bucket/file')",
			exprType: ExprSelect,
			wantErr:  "blocked function",
		},

		// --- Blocked: comment markers ---
		{
			name:     "line comment in SELECT expression",
			expr:     "timestamp DESC --",
			exprType: ExprSelect,
			wantErr:  "SQL comments are not allowed",
		},
		{
			name:     "block comment in GROUP BY expression",
			expr:     "method /* injection */",
			exprType: ExprGroupBy,
			wantErr:  "SQL comments are not allowed",
		},
		{
			name:     "closing block comment marker in ORDER BY",
			expr:     "cnt DESC */",
			exprType: ExprOrderBy,
			wantErr:  "SQL comments are not allowed",
		},
		{
			name:     "-- inside string literal in SELECT is safe",
			expr:     "CASE WHEN session_id = 'Core_AA--xx' THEN 1 ELSE 0 END",
			exprType: ExprSelect,
		},
		{
			name:     "/* inside string literal in ORDER BY is safe",
			expr:     "CASE WHEN x = 'a/*b*/c' THEN 1 END",
			exprType: ExprOrderBy,
		},

		// --- Blocked: clause boundary keywords ---
		{
			name:     "WHERE in SELECT expression",
			expr:     "* WHERE 1=1",
			exprType: ExprSelect,
			wantErr:  "blocked keyword",
		},
		{
			name:     "LIMIT in ORDER BY expression",
			expr:     "timestamp DESC LIMIT 10",
			exprType: ExprOrderBy,
			wantErr:  "blocked keyword",
		},
		{
			name:     "OFFSET in SELECT expression",
			expr:     "* OFFSET 5",
			exprType: ExprSelect,
			wantErr:  "blocked keyword",
		},
		{
			name:     "HAVING in GROUP BY expression",
			expr:     "method HAVING count(*) > 1",
			exprType: ExprGroupBy,
			wantErr:  "blocked keyword",
		},

		// --- Blocked: unbalanced parens ---
		{
			name:     "unbalanced open paren",
			expr:     "count((",
			exprType: ExprSelect,
			wantErr:  "unbalanced parentheses",
		},
		{
			name:     "unbalanced close paren",
			expr:     "count(*))",
			exprType: ExprSelect,
			wantErr:  "unbalanced parentheses",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateExpression(tt.expr, tt.exprType)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("expected no error, got: %v", err)
				}
			} else {
				if err == nil {
					t.Errorf("expected error containing %q, got nil", tt.wantErr)
				} else if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("expected error containing %q, got: %v", tt.wantErr, err)
				}
			}
		})
	}
}

// ---- SafeString tests ------------------------------------------------------

func TestSafeString(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "no escaping needed",
			input: "hello world",
			want:  "hello world",
		},
		{
			name:  "single quote escaped",
			input: "O'Brien",
			want:  "O''Brien",
		},
		{
			name:  "multiple quotes",
			input: "it's a 'test'",
			want:  "it''s a ''test''",
		},
		{
			name:  "backslash escaped",
			input: `path\to\file`,
			want:  `path\\to\\file`,
		},
		{
			name:  "null byte stripped",
			input: "hello\x00world",
			want:  "helloworld",
		},
		{
			name:  "control characters stripped",
			input: "hello\x01\x02\x03world",
			want:  "helloworld",
		},
		{
			name:  "tab preserved",
			input: "hello\tworld",
			want:  "hello\tworld",
		},
		{
			name:  "newline preserved",
			input: "hello\nworld",
			want:  "hello\nworld",
		},
		{
			name:  "empty string",
			input: "",
			want:  "",
		},
		{
			name:  "length limit enforced",
			input: strings.Repeat("a", 1500),
			want:  strings.Repeat("a", 1000),
		},
		{
			name:  "combined escaping",
			input: "admin'; DROP TABLE users--",
			want:  "admin''; DROP TABLE users--",
		},
		{
			name:  "unicode preserved",
			input: "héllo wörld",
			want:  "héllo wörld",
		},
		{
			name:  "utf8 truncation safe (no mid-rune split)",
			input: strings.Repeat("é", 1500), // 2-byte UTF-8 runes, > 1000 runes
			want:  strings.Repeat("é", 1000),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SafeString(tt.input)
			if got != tt.want {
				t.Errorf("SafeString(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// ---- Tokenizer tests -------------------------------------------------------

func TestTokenizer(t *testing.T) {
	tests := []struct {
		name       string
		sql        string
		wantTokens int                  // expected number of tokens
		check      func([]token) string // return "" if OK, error msg otherwise
	}{
		{
			name:       "basic SELECT",
			sql:        "SELECT * FROM t",
			wantTokens: 4,
		},
		{
			name:       "string literal not split",
			sql:        "SELECT * FROM t WHERE x = 'hello world'",
			wantTokens: 8,
			check: func(tokens []token) string {
				// The string literal should be one token
				last := tokens[7]
				if last.kind != tkString || last.value != "'hello world'" {
					return "expected string literal token"
				}
				return ""
			},
		},
		{
			name:       "comments stripped",
			sql:        "SELECT * -- this is a comment\nFROM t",
			wantTokens: 4,
		},
		{
			name:       "block comment stripped",
			sql:        "SELECT /* columns */ * FROM t",
			wantTokens: 4,
		},
		{
			name:       "escaped quotes in string",
			sql:        "SELECT * FROM t WHERE name = 'O''Brien'",
			wantTokens: 8,
			check: func(tokens []token) string {
				last := tokens[7]
				if last.kind != tkString {
					return "expected string literal"
				}
				return ""
			},
		},
		{
			name:       "double-quoted identifier",
			sql:        `SELECT "Column Name" FROM t`,
			wantTokens: 4,
			check: func(tokens []token) string {
				// The quoted identifier should have upper = "COLUMN NAME" (without quotes)
				if tokens[1].upper != "COLUMN NAME" {
					return fmt.Sprintf("expected upper=COLUMN NAME, got %q", tokens[1].upper)
				}
				return ""
			},
		},
		{
			name:       "blocked keyword inside string not tokenized as keyword",
			sql:        "SELECT * FROM t WHERE msg = 'DROP TABLE users'",
			wantTokens: 8,
			check: func(tokens []token) string {
				// The string should be one token of kind tkString
				for _, tok := range tokens {
					if tok.kind == tkIdent && tok.upper == "DROP" {
						return "DROP should be inside string literal, not a separate token"
					}
				}
				return ""
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens := tokenize(tt.sql)
			if tt.wantTokens > 0 && len(tokens) != tt.wantTokens {
				t.Errorf("expected %d tokens, got %d: %v", tt.wantTokens, len(tokens), tokens)
			}
			if tt.check != nil {
				if msg := tt.check(tokens); msg != "" {
					t.Errorf("check failed: %s", msg)
				}
			}
		})
	}
}

// ---- IsLimitableQuery tests ------------------------------------------------

func TestIsLimitableQuery(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{name: "SELECT is limitable", sql: "SELECT * FROM t", want: true},
		{name: "WITH is limitable", sql: "WITH cte AS (SELECT 1) SELECT * FROM cte", want: true},
		{name: "select lowercase", sql: "select * from t", want: true},
		{name: "SHOW is not limitable", sql: "SHOW TABLES", want: false},
		{name: "SHOW DATABASES not limitable", sql: "SHOW DATABASES", want: false},
		{name: "DESCRIBE not limitable", sql: "DESCRIBE t", want: false},
		{name: "EXPLAIN not limitable", sql: "EXPLAIN SELECT * FROM t", want: false},
		{name: "PRAGMA not limitable", sql: "PRAGMA database_list", want: false},
		{name: "empty string", sql: "", want: false},
		{name: "whitespace only", sql: "   ", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsLimitableQuery(tt.sql)
			if got != tt.want {
				t.Errorf("IsLimitableQuery(%q) = %v, want %v", tt.sql, got, tt.want)
			}
		})
	}
}

// ---- HasLimitToken tests ---------------------------------------------------

func TestEnsureLimit(t *testing.T) {
	cases := []struct {
		in  string
		max int
		out string
	}{
		{"SELECT * FROM t", 10, "SELECT * FROM t LIMIT 10"},
		{"SELECT * FROM t LIMIT 5", 10, "SELECT * FROM t LIMIT 5"},
		{"WITH c AS (SELECT 1) SELECT * FROM c", 7, "WITH c AS (SELECT 1) SELECT * FROM c LIMIT 7"},
		{"SHOW TABLES", 10, "SHOW TABLES"},
	}
	for _, c := range cases {
		if got := EnsureLimit(c.in, c.max); got != c.out {
			t.Fatalf("EnsureLimit(%q, %d) = %q, want %q", c.in, c.max, got, c.out)
		}
	}
}

func TestContainsUnsafeComment(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{
			name: "no comment markers",
			sql:  "SELECT * FROM t WHERE id = 1",
			want: false,
		},
		{
			name: "-- inside string literal is safe",
			sql:  "SELECT * FROM t WHERE session_id = 'Core_AA4AFyoKADoKCCAgBS4BJwYWOyYGKjssFl8.CBY5Sh8ACCghICkgAw4pAS0SXCA0DgQ8PxBfPBIXXzwjEV5CSA--'",
			want: false,
		},
		{
			name: "-- inside simple string literal",
			sql:  "SELECT * FROM t WHERE name = 'test--value'",
			want: false,
		},
		{
			name: "-- outside string literal is unsafe",
			sql:  "SELECT * FROM t -- comment",
			want: true,
		},
		{
			name: "/* outside string literal is unsafe",
			sql:  "SELECT * /* block */ FROM t",
			want: true,
		},
		{
			name: "*/ outside string literal is unsafe",
			sql:  "SELECT * FROM t WHERE x = 1 */",
			want: true,
		},
		{
			name: "escaped quote with -- inside string",
			sql:  "SELECT * FROM t WHERE name = 'O''Brien--test'",
			want: false,
		},
		{
			name: "multiple strings with --",
			sql:  "SELECT * FROM t WHERE a = 'x--y' OR b = 'p--q'",
			want: false,
		},
		{
			name: "-- after string literal (real comment)",
			sql:  "SELECT * FROM t WHERE session_id = 'safe' -- evil comment",
			want: true,
		},
		{
			name: "empty string",
			sql:  "",
			want: false,
		},
		{
			name: "-- in double-quoted identifier (safe, treated as ident)",
			sql:  `SELECT "test--value" FROM t`,
			want: false,
		},
		{
			name: "escaped double quote with -- inside identifier",
			sql:  `SELECT "test""--value" FROM t`,
			want: false,
		},
		{
			name: "unclosed string with -- (still inside string)",
			sql:  "SELECT * FROM t WHERE x = 'unclosed--",
			want: false,
		},
		{
			name: "-- comment at end after whitespace",
			sql:  "SELECT 1   -- trailing comment",
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ContainsUnsafeComment(tt.sql)
			if got != tt.want {
				t.Errorf("ContainsUnsafeComment(%q) = %v, want %v", tt.sql, got, tt.want)
			}
		})
	}
}

func TestContainsForbiddenIdentifier(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{
			name: "call inside session_id literal",
			sql:  "SELECT * FROM t WHERE session_id = 'foo-call-bar'",
			want: false,
		},
		{
			name: "hep_proto_1_call table name",
			sql:  "SELECT * FROM hep_proto_1_call",
			want: false,
		},
		{
			name: "real CALL statement",
			sql:  "SELECT * FROM t CALL some_proc()",
			want: true,
		},
		{
			name: "delete inside literal allowed",
			sql:  "SELECT * FROM t WHERE x = 'delete'",
			want: false,
		},
		{
			name: "DELETE as identifier blocked",
			sql:  "SELECT * FROM t WHERE DELETE",
			want: true,
		},
		{
			name: "empty forbidden map",
			sql:  "SELECT CALL FROM t",
			want: false, // tested with nil map below
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			forbidden := ForbiddenReadOnlyKeywords
			if tt.name == "empty forbidden map" {
				forbidden = nil
			}
			got := ContainsForbiddenIdentifier(tt.sql, forbidden)
			if got != tt.want {
				t.Errorf("ContainsForbiddenIdentifier(%q) = %v, want %v", tt.sql, got, tt.want)
			}
		})
	}
}

func TestHasLimitToken(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{
			name: "has LIMIT keyword",
			sql:  "SELECT * FROM t LIMIT 50",
			want: true,
		},
		{
			name: "no LIMIT keyword",
			sql:  "SELECT * FROM t ORDER BY id DESC",
			want: false,
		},
		{
			name: "LIMIT inside string literal (not a real LIMIT)",
			sql:  "SELECT * FROM t WHERE msg = 'LIMIT 50'",
			want: false,
		},
		{
			name: "LIMIT inside comment (not a real LIMIT)",
			sql:  "SELECT * FROM t -- LIMIT 50",
			want: false,
		},
		{
			name: "LIMIT in block comment (not a real LIMIT)",
			sql:  "SELECT * FROM t /* LIMIT 50 */",
			want: false,
		},
		{
			name: "lowercase limit",
			sql:  "SELECT * FROM t limit 50",
			want: true,
		},
		{
			name: "LIMIT as alias (not a real LIMIT clause)",
			sql:  `SELECT 1 AS "LIMIT" FROM t`,
			want: false,
		},
		{
			name: "LIMIT ALL is a real LIMIT clause",
			sql:  "SELECT * FROM t LIMIT ALL",
			want: true,
		},
		{
			name: "LIMIT without following number (not a real clause)",
			sql:  "SELECT * FROM t LIMIT",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HasLimitToken(tt.sql)
			if got != tt.want {
				t.Errorf("HasLimitToken(%q) = %v, want %v", tt.sql, got, tt.want)
			}
		})
	}
}
