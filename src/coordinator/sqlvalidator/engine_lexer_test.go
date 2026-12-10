package sqlvalidator

import (
	"database/sql"
	"math/rand"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
)

// The validator reads a statement with its own lexer and DuckDB reads it with
// another. These tests ask DuckDB what it sees in a statement
// (json_serialize_sql returns the parsed tree) and compare.

// engineParser opens a DuckDB that only parses.
func engineParser(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Skipf("duckdb unavailable: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	var one int
	if err := db.QueryRow("SELECT 1").Scan(&one); err != nil {
		t.Skipf("duckdb unavailable: %v", err)
	}
	var tree string
	if err := db.QueryRow("SELECT json_serialize_sql('SELECT 1')::VARCHAR").Scan(&tree); err != nil {
		t.Fatalf("json_serialize_sql: %v", err)
	}
	return db
}

var (
	treeFunction = regexp.MustCompile(`"function_name":"([^"]*)"`)
	treeTable    = regexp.MustCompile(`"(?:table_name|schema_name|catalog_name)":"([^"]*)"`)
)

// engineSees parses query with DuckDB and returns the functions it calls and
// the tables it reads (each part of a table's name on its own). ok is false when DuckDB does not take it as one SELECT.
func engineSees(t *testing.T, db *sql.DB, query string) (functions, tables []string, ok bool) {
	t.Helper()
	var tree string
	stmt := "SELECT json_serialize_sql('" + strings.ReplaceAll(query, "'", "''") + "')::VARCHAR"
	if err := db.QueryRow(stmt).Scan(&tree); err != nil {
		return nil, nil, false
	}
	if strings.Contains(tree, `"error":true`) {
		return nil, nil, false
	}
	for _, m := range treeFunction.FindAllStringSubmatch(tree, -1) {
		functions = append(functions, m[1])
	}
	for _, m := range treeTable.FindAllStringSubmatch(tree, -1) {
		tables = append(tables, m[1])
	}
	return functions, tables, true
}

// hiddenFromValidator returns what DuckDB would run in query that the
// validator is there to refuse, when the validator accepts query.
func hiddenFromValidator(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	if ValidateRawSQL(query) != nil {
		return ""
	}
	functions, tables, ok := engineSees(t, db, query)
	if !ok {
		return ""
	}
	for _, name := range functions {
		if isBlockedRoutine(strings.ToUpper(name)) {
			return "function " + name
		}
	}
	for _, name := range tables {
		if strings.ContainsAny(name, "/.") {
			return "file " + name
		}
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, ducklakeMetadataPrefix) || blockedRelations[upper] {
			return "relation " + name
		}
	}
	return ""
}

// Each statement hides a blocked function from a lexer that ends a string, a
// name or a comment in a different place than DuckDB.
func TestRawSQLIsReadTheWayTheEngineReadsIt(t *testing.T) {
	db := engineParser(t)

	for name, query := range map[string]string{
		// The end of a dollar-quoted string was counted in bytes.
		"dollar string with multi-byte text": "SELECT $$" + strings.Repeat("é", 40) + "$$ AS a, current_setting('threads') AS leak___",
		// `$` continues a name: x$$ is an alias, not the start of a string.
		"name ending in $$":    "SELECT 1 AS x$$, current_setting('threads') AS y$$",
		"name ending in $tag$": "SELECT 1 AS x$a$, current_setting('threads') AS y$a$",
		// A line comment ends at CR too.
		"comment ended by CR": "SELECT 1 -- \r , current_setting('threads')",
		// DuckDB reads these as spaces, most of the time.
		"zero width space before (":   "SELECT current_setting\u200b('threads')",
		"word joiner before (":        "SELECT current_setting\u2060('threads')",
		"byte order mark before (":    "SELECT current_setting\ufeff('threads')",
		"no-break space before (":     "SELECT current_setting\u00a0('threads')",
		"em space before (":           "SELECT current_setting\u2003('threads')",
		"ideographic space before (":  "SELECT current_setting\u3000('threads')",
		"zero width space in FROM":    "SELECT * FROM duckdb_settings\u200b()",
		"file after zero width space": "SELECT * FROM\u200b'/etc/passwd.csv'",
		// In e'...' a backslash keeps the quote after it inside the string.
		"escape string":            "SELECT e'\\'' , current_setting('threads') , e'\\''",
		"escape string, capital E": "SELECT E'\\'' , current_setting('threads') , E'\\''",
		"escape string in FROM":    "SELECT e'\\'' AS a FROM duckdb_settings() WHERE name <> e'\\''",
		"settings behind x$$":      "SELECT 1 AS x$$ FROM pg_settings AS y$$",
		"catalog behind x$$":       "SELECT 1 AS x$$ FROM __ducklake_metadata_homer_lake.main.ducklake_snapshot AS y$$",
		"file behind x$$":          "SELECT 1 AS x$$ FROM '/etc/passwd.csv' AS y$$",
		// Block comments nest, so the first */ does not end this one.
		"nested comment": "SELECT 1 /* /* */ ' */ , current_setting('threads') /* ' */",
	} {
		functions, tables, ok := engineSees(t, db, query)
		if !ok {
			t.Errorf("%s: DuckDB does not parse %q, the case proves nothing", name, query)
			continue
		}
		if err := ValidateRawSQL(query); err == nil {
			t.Errorf("%s: accepted %q, DuckDB runs functions %v on tables %v", name, query, functions, tables)
		}
	}
}

// Statements built from the pieces the two lexers could read differently.
// None may be accepted while DuckDB finds a blocked function or a file in it.
func TestRawSQLHidesNothingFromTheValidator(t *testing.T) {
	db := engineParser(t)

	items := []string{
		"1", "'a'", "''", "$$a$$", "$t$a$t$", "e'a'", "E'\\\\'", "1 AS x", "2 AS y$", "\"q\"", "x'ab'",
		"1e5", "1.5", ".5", "'é'", "$$é$$", "[1, 2]", "(SELECT 1)", "upper('a')", "$1", "$p", "1e", "/*'*/ 1",
		"/*\"*/ 2", "/*$$*/ 3", "1 --'\n", "2 --\"\r", "/* /* */ */ 4",
		"e'a'\n'b'", "e'a' --c\n'b'", "'a'\n'b'", "1_0", "1_0e1_0", "1.5_0", "0b1", "0x1e",
		"current_setting('threads')", "current_setting('threads') AS z",
	}
	sources := []string{
		"", "", " FROM (SELECT 1) t", " FROM duckdb_settings()", " FROM 'f.csv'", " FROM range(3) r(i)",
		" FROM duckdb_settings() WHERE name = 'a'", " FROM \"f.csv\"", " FROM pg_settings",
		" FROM __ducklake_metadata_homer_lake.main.ducklake_snapshot", " FROM x.csv",
	}
	tricks := []string{
		"$", "$$", "$t$", "'", "''", "\\", "\\'", "\"", "--", "/*", "*/", "\r", "\n", " ", "\t", "\f", "\v",
		"\u200b", "\ufeff", "\u00a0", "\u2060", "\u2028", "\u0085", "\u200d", "é", "e", "E", "x", "1", ".",
		"u&", "U&", "b", "n", "(", ")", ",", ";", "#", "@", "\x7f", "\u212a", "ſ",
		"'\n'", "' --\n'", "'\r'", "e'", "E'\\", "_", "1_", "0b", "\\' , 1 AS x'",
	}

	iterations := 20000
	if v, err := strconv.Atoi(os.Getenv("HOMER_SQL_LEXER_ITERATIONS")); err == nil && v > 0 {
		iterations = v
	}
	maxTricks := 4
	if v, err := strconv.Atoi(os.Getenv("HOMER_SQL_LEXER_TRICKS")); err == nil && v > 0 {
		maxTricks = v
	}
	seed := int64(1)
	if v, err := strconv.ParseInt(os.Getenv("HOMER_SQL_LEXER_SEED"), 10, 64); err == nil {
		seed = v
	}
	rng := rand.New(rand.NewSource(seed))
	parsed := 0
	for n := 0; n < iterations; n++ {
		var b strings.Builder
		b.WriteString("SELECT ")
		for i, count := 0, 1+rng.Intn(4); i < count; i++ {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(items[rng.Intn(len(items))])
		}
		b.WriteString(sources[rng.Intn(len(sources))])
		runes := []rune(b.String())
		for i, count := 0, rng.Intn(maxTricks+1); i < count; i++ {
			at := len("SELECT ") + rng.Intn(len(runes)-len("SELECT ")+1)
			trick := []rune(tricks[rng.Intn(len(tricks))])
			runes = append(runes[:at:at], append(trick, runes[at:]...)...)
		}
		query := string(runes)

		if _, _, ok := engineSees(t, db, query); ok {
			parsed++
		}
		if hidden := hiddenFromValidator(t, db, query); hidden != "" {
			t.Fatalf("accepted %q, DuckDB finds %s in it", query, hidden)
		}
	}
	if parsed < iterations/20 {
		t.Fatalf("DuckDB parsed %d of %d statements, too few to compare", parsed, iterations)
	}
	t.Logf("DuckDB parsed %d of %d statements", parsed, iterations)
}
