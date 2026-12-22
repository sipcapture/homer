// Package sqlvalidator provides SQL injection prevention for Homer's coordinator.
// It validates raw SQL queries, SQL expression fragments, and sanitizes string values.
package sqlvalidator

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ---- Token types -----------------------------------------------------------

type tokenKind int

const (
	tkIdent   tokenKind = iota // identifier or keyword
	tkString                   // single-quoted string literal
	tkNumber                   // numeric literal
	tkOp                       // operator or punctuation (+, -, *, /, =, <, >, etc.)
	tkSemi                     // semicolon
	tkLParen                   // (
	tkRParen                   // )
	tkComma                    // ,
	tkDot                      // .
	tkStar                     // * (outside of string)
	tkInvalid                  // a character or text that cannot be part of SQL
)

type token struct {
	kind  tokenKind
	value string // original text
	upper string // uppercased (for ident/keyword comparison)
	pos   int    // index of the first character, in runes
}

// ---- Lexer -----------------------------------------------------------------

// The lexer has to end every string, identifier and comment exactly where
// DuckDB ends it. Where it ends one later than DuckDB, the text in between is
// run by the engine and never checked here. The rules below follow DuckDB's
// scanner (libpg_query scan.l) and Parser::StripUnicodeSpaces:
//
//   - `$` continues an identifier, so `x$$` is a name and opens no string
//   - a line comment ends at LF or at CR
//   - block comments nest: `/* /* */ ' */` is one comment
//   - `e'...'` takes backslash escapes, `\'` included, and so does a string
//     joined to it on a later line (`e'a'<line break>'b\''`); every other
//     string ends at the first quote that is not doubled
//   - `1e` followed by anything but an exponent is the number 1 and the
//     start of the next token; `1_000` is one number
//   - `$1` is a parameter and ends at the last digit, `$name` ends before
//     the next `$`
//   - every character above ASCII continues an identifier
//
// Outside quotes, characters that have no place in SQL are returned as
// tkInvalid and the validators refuse the statement. The Unicode spaces
// (duckSpace) are among them. DuckDB turns them into spaces before parsing,
// but it finds the quoted parts of the statement with a scanner of its own,
// and that one loses track at the `$` closing a dollar-quoted string, in an
// escape string and in a block comment. Whether such a character ends up as a
// space or as part of a name cannot be told from here.

// duckSpace reports the characters DuckDB replaces with a space before
// parsing.
func duckSpace(r rune) bool {
	switch {
	case r == '\u00a0', r >= '\u2000' && r <= '\u200b', r == '\u202f',
		r == '\u205f', r == '\u2060', r == '\u3000', r == '\ufeff':
		return true
	}
	return false
}

func isSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f'
}

func isDigit(r rune) bool { return r >= '0' && r <= '9' }

// isIdentStart follows DuckDB for ASCII. Above ASCII DuckDB takes any byte;
// here letters, digits and combining marks are names and the rest is refused.
func isIdentStart(r rune) bool {
	if r < 0x80 {
		return r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
	}
	return !duckSpace(r) && (unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r))
}

func isIdentPart(r rune) bool {
	return isIdentStart(r) || isDigit(r) || r == '$'
}

// foldIdent gives the form names are compared in. Lower then upper maps the
// characters that only one direction folds to ASCII (K, ſ, ı, İ) to their
// ASCII letter, so a name cannot differ from a blocked one by such a character
// alone.
func foldIdent(s string) string {
	return strings.ToUpper(strings.ToLower(s))
}

// quotedEnd returns the index just after the quoted text opening at
// runes[i]. A doubled quote is part of the text, and with backslash set so is
// a backslash with the character after it. Unclosed text runs to the end and
// closed is false.
func quotedEnd(runes []rune, i int, backslash bool) (end int, closed bool) {
	quote := runes[i]
	n := len(runes)
	i++
	for i < n {
		switch {
		case backslash && runes[i] == '\\':
			i += 2
		case runes[i] == quote:
			if i+1 < n && runes[i+1] == quote {
				i += 2
				continue
			}
			return i + 1, true
		default:
			i++
		}
	}
	return n, false
}

// blockCommentEnd returns the index just after the block comment opening at
// runes[i]. Block comments nest. An unclosed one runs to the end and closed
// is false.
func blockCommentEnd(runes []rune, i int) (end int, closed bool) {
	n := len(runes)
	depth := 0
	for i+1 < n {
		switch {
		case runes[i] == '/' && runes[i+1] == '*':
			depth++
			i += 2
		case runes[i] == '*' && runes[i+1] == '/':
			depth--
			i += 2
			if depth == 0 {
				return i, true
			}
		default:
			i++
		}
	}
	return n, false
}

// continuedQuote reports whether the string that closed just before
// runes[i] goes on: SQL joins `'a'` and `'b'` when only whitespace with a
// line break lies between them, and line comments count as whitespace there.
// It returns the index of the quote that opens the next part and whether a
// comment was passed.
func continuedQuote(runes []rune, i int) (next int, comment, ok bool) {
	n := len(runes)
	lineComment := func() bool {
		if i+1 < n && runes[i] == '-' && runes[i+1] == '-' {
			for i < n && runes[i] != '\n' && runes[i] != '\r' {
				i++
			}
			return true
		}
		return false
	}
	// Up to the line break: blanks and comments.
	for i < n {
		if runes[i] == ' ' || runes[i] == '\t' || runes[i] == '\f' {
			i++
			continue
		}
		if lineComment() {
			comment = true
			continue
		}
		break
	}
	if i >= n || (runes[i] != '\n' && runes[i] != '\r') {
		return 0, false, false
	}
	// After it: any whitespace, and comments that end with a line break.
	for i < n {
		if isSpace(runes[i]) {
			i++
			continue
		}
		if lineComment() {
			comment = true
			if i >= n {
				return 0, false, false
			}
			continue
		}
		break
	}
	if i < n && runes[i] == '\'' {
		return i, comment, true
	}
	return 0, false, false
}

// digitsEnd returns the index just after the digits starting at runes[i].
// One underscore may stand between two digits.
func digitsEnd(runes []rune, i int) int {
	n := len(runes)
	for i < n && isDigit(runes[i]) {
		i++
		if i+1 < n && runes[i] == '_' && isDigit(runes[i+1]) {
			i++
		}
	}
	return i
}

// numberEnd returns the index just after the number starting at runes[i].
func numberEnd(runes []rune, i int) int {
	n := len(runes)
	i = digitsEnd(runes, i)
	if i < n && runes[i] == '.' && !(i+1 < n && runes[i+1] == '.') {
		i = digitsEnd(runes, i+1)
	}
	if i < n && (runes[i] == 'e' || runes[i] == 'E') {
		j := i + 1
		if j < n && (runes[j] == '+' || runes[j] == '-') {
			j++
		}
		if j < n && isDigit(runes[j]) {
			i = digitsEnd(runes, j)
		}
	}
	return i
}

// Values of a tkInvalid token that stands for more than one character.
const (
	invalidText      = "invalid text"
	unterminatedText = "unterminated"
)

// tokenize splits SQL into tokens, correctly handling string literals so that
// keywords inside strings are not flagged. Comments are stripped.
func tokenize(sql string) []token {
	tokens, _ := lex(sql)
	return tokens
}

// lex returns the tokens of sql and whether it holds a comment.
func lex(sql string) (tokens []token, comment bool) {
	// DuckDB takes the statement as a C string, so it stops at a NUL, and it
	// refuses text that is not UTF-8.
	if !utf8.ValidString(sql) || strings.ContainsRune(sql, 0) {
		tokens = append(tokens, token{kind: tkInvalid, value: invalidText})
	}

	i := 0
	runes := []rune(sql)
	n := len(runes)

	add := func(kind tokenKind, start, end int) {
		tokens = append(tokens, token{kind: kind, value: string(runes[start:end]), pos: start})
	}
	// A string, quoted name or comment without its end takes in whatever
	// follows. In a fragment that is put into a larger statement, that is
	// the rest of the statement.
	unclosed := func(closed bool, at int) {
		if !closed {
			tokens = append(tokens, token{kind: tkInvalid, value: unterminatedText, pos: at})
		}
	}

	for i < n {
		ch := runes[i]

		if isSpace(ch) {
			i++
			continue
		}

		// Line comment: -- up to the end of the line
		if ch == '-' && i+1 < n && runes[i+1] == '-' {
			comment = true
			for i < n && runes[i] != '\n' && runes[i] != '\r' {
				i++
			}
			continue
		}

		// Block comment: /* ... */, which may hold further block comments
		if ch == '/' && i+1 < n && runes[i+1] == '*' {
			comment = true
			end, closed := blockCommentEnd(runes, i)
			unclosed(closed, i)
			i = end
			continue
		}

		// Single-quoted string literal
		if ch == '\'' {
			end, closed := quotedEnd(runes, i, false)
			add(tkString, i, end)
			unclosed(closed, i)
			i = end
			continue
		}

		// Double-quoted identifier
		if ch == '"' {
			end, closed := quotedEnd(runes, i, false)
			innerEnd := end
			if closed {
				innerEnd = end - 1
			}
			tokens = append(tokens, token{
				kind: tkIdent, value: string(runes[i:end]), pos: i,
				upper: foldIdent(string(runes[i+1 : innerEnd])),
			})
			unclosed(closed, i)
			i = end
			continue
		}

		// Number
		if isDigit(ch) || (ch == '.' && i+1 < n && isDigit(runes[i+1])) {
			end := numberEnd(runes, i)
			add(tkNumber, i, end)
			i = end
			continue
		}

		// Dollar-quoted string: $$...$$ or $tag$...$tag$.
		// $1 and $name stay parameters.
		if ch == '$' {
			if end, closed, ok := tryDollarString(runes, i); ok {
				add(tkString, i, end)
				unclosed(closed, i)
				i = end
				continue
			}
			if i+1 < n && (isDigit(runes[i+1]) || isIdentStart(runes[i+1])) {
				end := i + 1
				if isDigit(runes[end]) {
					for end < n && isDigit(runes[end]) {
						end++
					}
				} else {
					for end < n && isIdentPart(runes[end]) && runes[end] != '$' {
						end++
					}
				}
				add(tkOp, i, end)
				i = end
				continue
			}
		}

		// Identifier or keyword
		if isIdentStart(ch) {
			start := i
			for i < n && isIdentPart(runes[i]) {
				i++
			}
			val := string(runes[start:i])
			tokens = append(tokens, token{kind: tkIdent, value: val, upper: foldIdent(val), pos: start})
			// e'...' is an escape string: a backslash keeps the next
			// character, a quote included, inside it. A part joined to
			// it on a later line is read the same way.
			if (val == "e" || val == "E") && i < n && runes[i] == '\'' {
				end, closed := quotedEnd(runes, i, true)
				for closed {
					next, passed, ok := continuedQuote(runes, end)
					if !ok {
						break
					}
					comment = comment || passed
					end, closed = quotedEnd(runes, next, true)
				}
				add(tkString, i, end)
				unclosed(closed, i)
				i = end
			}
			continue
		}

		// Special single characters
		switch ch {
		case ';':
			add(tkSemi, i, i+1)
			i++
		case '(':
			add(tkLParen, i, i+1)
			i++
		case ')':
			add(tkRParen, i, i+1)
			i++
		case ',':
			add(tkComma, i, i+1)
			i++
		case '.':
			add(tkDot, i, i+1)
			i++
		case '*':
			add(tkStar, i, i+1)
			i++
		default:
			if ch < 0x20 || ch >= 0x7f {
				add(tkInvalid, i, i+1)
				i++
				continue
			}
			// Operators and other punctuation: consume multi-char ops
			start := i
			i++
			// Multi-char operators. DuckDB reads -> and ->> as one
			// operator (JSON extraction), so they must be one token
			// here: as separate - and > tokens they would pass the
			// checks that refuse them by name.
			if i < n {
				pair := string(runes[start : i+1])
				switch pair {
				case "::", "<=", ">=", "!=", "<>", "||":
					i++
				case "->":
					i++
					if i < n && runes[i] == '>' {
						i++
					}
				}
			}
			add(tkOp, start, i)
		}
	}

	return tokens, comment
}

// invalidToken returns the first token that has no place in SQL.
func invalidToken(tokens []token) (token, bool) {
	for _, tok := range tokens {
		if tok.kind == tkInvalid {
			return tok, true
		}
	}
	return token{}, false
}

func invalidTokenError(tok token) error {
	switch tok.value {
	case invalidText:
		return fmt.Errorf("the query is not valid UTF-8 or holds a NUL character")
	case unterminatedText:
		return fmt.Errorf("a string, quoted name or comment has no end")
	}
	return fmt.Errorf("character %U is only allowed inside quotes", []rune(tok.value)[0])
}

// tryDollarString reports whether runes[i] opens a dollar-quoted string and,
// when it does, the index just after the closing delimiter. An unclosed quote
// consumes the rest of the input so its contents are not tokenized as SQL,
// and closed is false.
func tryDollarString(runes []rune, i int) (end int, closed, ok bool) {
	n := len(runes)
	if i >= n || runes[i] != '$' {
		return i, false, false
	}
	j := i + 1
	if j < n && runes[j] == '$' {
		end, closed = closeDollarString(runes, j+1, runes[i:j+1])
		return end, closed, true
	}
	if j >= n || !isIdentStart(runes[j]) {
		return i, false, false
	}
	k := j
	for k < n && isIdentPart(runes[k]) && runes[k] != '$' {
		k++
	}
	if k >= n || runes[k] != '$' {
		return i, false, false
	}
	end, closed = closeDollarString(runes, k+1, runes[i:k+1])
	return end, closed, true
}

// closeDollarString returns the index just after the first closer at or after
// bodyStart. Without one it returns the length of runes and false.
func closeDollarString(runes []rune, bodyStart int, closer []rune) (end int, closed bool) {
	for i := bodyStart; i+len(closer) <= len(runes); i++ {
		if slices.Equal(runes[i:i+len(closer)], closer) {
			return i + len(closer), true
		}
	}
	return len(runes), false
}

// ---- Blocked keyword sets --------------------------------------------------

// blockedDML contains DML/DDL keywords that must never appear as standalone tokens
// in user-submitted SQL (outside of string literals).
var blockedDML = map[string]bool{
	"INSERT":   true,
	"UPDATE":   true,
	"DELETE":   true,
	"DROP":     true,
	"ALTER":    true,
	"CREATE":   true,
	"TRUNCATE": true,
	"GRANT":    true,
	"REVOKE":   true,
	"EXEC":     true,
	"EXECUTE":  true,
	"COPY":     true,
	"EXPORT":   true,
	"IMPORT":   true,
	"ATTACH":   true,
	"DETACH":   true,
	"LOAD":     true,
	"INSTALL":  true,
	"SET":      true,
}

// blockedFunctions are DuckDB functions that access the filesystem or network.
var blockedFunctions = map[string]bool{
	"READ_CSV":          true,
	"READ_CSV_AUTO":     true,
	"READ_PARQUET":      true,
	"READ_JSON":         true,
	"READ_JSON_AUTO":    true,
	"READ_BLOB":         true,
	"READ_TEXT":         true,
	"READ_NDJSON":       true,
	"READ_NDJSON_AUTO":  true,
	"WRITE_CSV":         true,
	"WRITE_PARQUET":     true,
	"HTTPFS":            true,
	"HTTP_GET":          true,
	"HTTP_POST":         true,
	"GLOB":              true,
	"COPY":              true,
	"PG_TYPEOF":         true,
	"SYSTEM":            true,
	"SHELL":             true,
	"READ_PARQUET_FUNC": true,
	// External table scanners (GHSA-4687-q698-mccv / CVE-2026-62251 bypass).
	"SQLITE_SCAN":   true,
	"POSTGRES_SCAN": true,
	"MYSQL_SCAN":    true,
	"ICEBERG_SCAN":  true,
	"DELTA_SCAN":    true,
	"SPATIAL_SCAN":  true,
	// Remote query wrappers and host disclosure (GHSA-c5mq-r27x-v29v).
	"POSTGRES_QUERY": true,
	"MYSQL_QUERY":    true,
	"GETENV":         true,
	"DUCKDB_SECRETS": true,
	// Functions that run a SQL string. The string is a literal to this
	// validator, so anything inside it (read_text, getenv, ...) would
	// bypass the checks above.
	"QUERY":                       true,
	"QUERY_TABLE":                 true,
	"JSON_EXECUTE_SERIALIZED_SQL": true,
	// Table functions that change the engine instead of reading from it.
	// `SELECT * FROM f()` runs them like `CALL f()` does.
	"CHECKPOINT":           true,
	"FORCE_CHECKPOINT":     true,
	"ENABLE_LOGGING":       true,
	"DISABLE_LOGGING":      true,
	"TRUNCATE_DUCKDB_LOGS": true,
	"ENABLE_PROFILING":     true,
	"DISABLE_PROFILING":    true,
	"ENABLE_PEG_PARSER":    true,
	"DISABLE_PEG_PARSER":   true,
	"LOAD_AWS_CREDENTIALS": true,
	"PG_CLEAR_CACHE":       true,
	"WHICH_SECRET":         true,
	"WRITE_LOG":            true,
	"SLEEP_MS":             true,
	// Settings and attached databases carry credentials: the node sets the
	// S3 keys with SET s3_secret_access_key, and the path of a lake with a
	// PostgreSQL catalog is its DSN, password included.
	"CURRENT_SETTING":  true,
	"DUCKDB_SETTINGS":  true,
	"DUCKDB_DATABASES": true,
}

// blockedRelations are views over the functions above. A view is read without
// brackets (`SELECT path FROM duckdb_databases`), so the call check in
// isBlockedRoutine does not see it. The names are refused wherever they stand.
var blockedRelations = map[string]bool{
	"PG_SETTINGS":          true,
	"DUCKDB_DATABASES":     true,
	"PRAGMA_DATABASE_LIST": true,
}

// ducklakeReadOnly are the DuckLake functions that only report something.
// Every other ducklake_* function is refused: the rest of them rewrite the
// lake (expire snapshots, delete files, merge files, change options, register
// data files), and a function added by a later DuckLake release is refused
// until it is listed here.
var ducklakeReadOnly = map[string]bool{
	"DUCKLAKE_CURRENT_SNAPSHOT":        true,
	"DUCKLAKE_LAST_COMMITTED_SNAPSHOT": true,
	"DUCKLAKE_LIST_FILES":              true,
	"DUCKLAKE_OPTIONS":                 true,
	"DUCKLAKE_SETTINGS":                true,
	"DUCKLAKE_SNAPSHOTS":               true,
	"DUCKLAKE_TABLE_CHANGES":           true,
	"DUCKLAKE_TABLE_DELETIONS":         true,
	"DUCKLAKE_TABLE_INFO":              true,
	"DUCKLAKE_TABLE_INSERTIONS":        true,
}

// ducklakeMethods are the same functions in their catalog form:
// `homer_lake.expire_snapshots()` runs ducklake_expire_snapshots('homer_lake').
// The catalog form has no ducklake_ prefix, so the names are listed.
var ducklakeMethods = map[string]bool{
	"ADD_DATA_FILES":        true,
	"CLEANUP_OLD_FILES":     true,
	"COMMIT":                true,
	"DELETE_ORPHANED_FILES": true,
	"EXPIRE_SNAPSHOTS":      true,
	"FLUSH_INLINED_DATA":    true,
	"MERGE_ADJACENT_FILES":  true,
	"REWRITE_DATA_FILES":    true,
	"SCAN":                  true,
	"SET_COMMIT_MESSAGE":    true,
	"SET_OPTION":            true,
}

// ducklakeMetadataPrefix is the name DuckLake gives the catalog database of an
// attached lake (__ducklake_metadata_<lake>). With a PostgreSQL catalog it is
// the whole PostgreSQL database, not only the DuckLake tables.
const ducklakeMetadataPrefix = "__DUCKLAKE_METADATA_"

// isBlockedRoutine reports a DuckDB routine that can read or write files,
// open a network or external-database scan, or disclose host secrets.
// Prefixes and suffixes cover readers that are not spelled out above, so the
// next unlisted scanner does not reopen file access (GHSA-c5mq-r27x-v29v).
// Call sites still require '(', so a column that only shares the name is allowed.
func isBlockedRoutine(upper string) bool {
	if blockedFunctions[upper] || ducklakeMethods[upper] {
		return true
	}
	if strings.HasPrefix(upper, "DUCKLAKE_") {
		return !ducklakeReadOnly[upper]
	}
	switch {
	case strings.HasPrefix(upper, "READ_"),
		strings.HasPrefix(upper, "SNIFF_"),
		strings.HasPrefix(upper, "PARQUET_"),
		strings.HasPrefix(upper, "HTTP_"),
		strings.HasPrefix(upper, "ICEBERG_"),
		strings.HasPrefix(upper, "DELTA_"),
		strings.HasPrefix(upper, "ST_READ"),
		// arrow_scan and arrow_scan_dumb take memory addresses.
		strings.HasPrefix(upper, "ARROW_SCAN"),
		// Functions of the database scanners. postgres_execute and
		// sqlite_query run a SQL string in the attached database, and the
		// DuckLake catalog is one (GHSA-c5mq-r27x-v29v listed two of them).
		strings.HasPrefix(upper, "POSTGRES_"),
		strings.HasPrefix(upper, "MYSQL_"),
		strings.HasPrefix(upper, "SQLITE_"):
		return true
	}
	if upper == "CURRENT_QUERY" {
		return false
	}
	return strings.HasSuffix(upper, "_SCAN") || strings.HasSuffix(upper, "_ATTACH") ||
		strings.HasSuffix(upper, "_EXECUTE") || strings.HasSuffix(upper, "_QUERY")
}

// allowedStatementStarts are the only statement types allowed in raw SQL.
var allowedStatementStarts = map[string]bool{
	"SELECT":   true,
	"WITH":     true,
	"SHOW":     true,
	"DESCRIBE": true,
	"EXPLAIN":  true,
	"PRAGMA":   true,
}

// ---- ValidateRawSQL --------------------------------------------------------

// ValidateRawSQL validates a full SQL statement for safety.
// Returns nil if the SQL is safe to execute, or an error describing the violation.
func ValidateRawSQL(sql string) error {
	tokens, err := tokensForValidation(sql)
	if err != nil {
		return err
	}

	first := tokens[0]
	if first.kind != tkIdent || !allowedStatementStarts[first.upper] {
		return fmt.Errorf("query must start with SELECT, WITH, SHOW, DESCRIBE, EXPLAIN, or PRAGMA (got %q)", first.value)
	}
	if first.upper == "PRAGMA" {
		if err := requireReadOnlyPragma(tokens); err != nil {
			return err
		}
	}

	return rejectSQLHazards(tokens, nil)
}

// readOnlyPragmas are the PRAGMA statements raw SQL may run. Each one only
// reports catalog or build information. database_list is not one of them: its
// file column is the DSN of a PostgreSQL catalog, password included
// (SHOW DATABASES and PRAGMA show_databases list the names).
//
// Every other PRAGMA is a setting. `PRAGMA memory_limit='64MB'` and
// `PRAGMA threads=1` change the whole DuckDB instance until the node restarts.
// `PRAGMA enable_profiling` with `PRAGMA profiling_output='<path>'` makes each
// later query on that connection write a profile to <path>: without the query
// sandbox that overwrites any file the node can write, and with it every later
// query on the connection fails.
var readOnlyPragmas = map[string]bool{
	"COLLATIONS":           true,
	"DATABASE_SIZE":        true,
	"FUNCTIONS":            true,
	"METADATA_INFO":        true,
	"PLATFORM":             true,
	"SHOW_DATABASES":       true,
	"SHOW_TABLES":          true,
	"SHOW_TABLES_EXPANDED": true,
	"STORAGE_INFO":         true,
	"TABLE_INFO":           true,
	"USER_AGENT":           true,
	"VERSION":              true,
}

// requireReadOnlyPragma accepts `PRAGMA <name>` and `PRAGMA <name>(<args>)`
// for the names in readOnlyPragmas, with table names as the only arguments.
// The assignment form (`PRAGMA <name> = <value>`) is never accepted.
func requireReadOnlyPragma(tokens []token) error {
	if len(tokens) < 2 || tokens[1].kind != tkIdent || !readOnlyPragmas[tokens[1].upper] {
		name := ""
		if len(tokens) > 1 {
			name = tokens[1].value
		}
		return fmt.Errorf("PRAGMA %q is not allowed (only read-only PRAGMA statements such as show_databases, show_tables and table_info)", name)
	}
	rest := tokens[2:]
	if len(rest) == 0 {
		return nil
	}
	if len(rest) < 2 || rest[0].kind != tkLParen || rest[len(rest)-1].kind != tkRParen {
		return fmt.Errorf("PRAGMA %s takes no value (only PRAGMA %s or PRAGMA %s(<table>))", tokens[1].value, tokens[1].value, tokens[1].value)
	}
	for _, tok := range rest[1 : len(rest)-1] {
		switch tok.kind {
		case tkIdent, tkString, tkDot, tkComma:
		default:
			return fmt.Errorf("PRAGMA %s arguments must be table names", tokens[1].value)
		}
	}
	return nil
}

// hepProtoTableName is the only table name allowed on POST /exec (PCAP import).
// Matches LakeTableFQN: <catalog>.main.hep_proto_<proto>_<suffix>.
var hepProtoTableName = regexp.MustCompile(`(?i)^hep_proto_[0-9]+_[a-z][a-z0-9_]*$`)

var blockedWriteCatalogs = map[string]bool{
	"MEMORY":             true,
	"TEMP":               true,
	"SYSTEM":             true,
	"INFORMATION_SCHEMA": true,
	"PG_CATALOG":         true,
}

// ValidateWriteSQL validates coordinator-generated writes (PCAP import INSERT).
// Only INSERT INTO <catalog>.main.hep_proto_* (...) VALUES ... is allowed.
// SELECT/FROM, system catalogs, quoted identifiers, and DML/filesystem hazards stay blocked.
func ValidateWriteSQL(sql string) error {
	tokens, err := tokensForValidation(sql)
	if err != nil {
		return err
	}

	if err := requireInsertIntoHepProtoValues(tokens); err != nil {
		return err
	}

	return rejectSQLHazards(tokens, map[string]bool{"INSERT": true})
}

func requireInsertIntoHepProtoValues(tokens []token) error {
	for _, tok := range tokens {
		if tok.kind == tkSemi {
			return fmt.Errorf("semicolons are not allowed (prevents multi-statement injection)")
		}
		if tok.kind == tkIdent && strings.HasPrefix(tok.value, "\"") {
			return fmt.Errorf("quoted identifiers are not allowed in write SQL")
		}
		if tok.kind == tkOp && (tok.value == "[" || tok.value == "`") {
			return fmt.Errorf("quoted identifiers are not allowed in write SQL")
		}
	}

	if len(tokens) < 8 {
		return fmt.Errorf("write SQL must be INSERT INTO <catalog>.main.hep_proto_* VALUES ...")
	}
	if tokens[0].kind != tkIdent || tokens[0].upper != "INSERT" ||
		tokens[1].kind != tkIdent || tokens[1].upper != "INTO" {
		return fmt.Errorf("write SQL must start with INSERT INTO (got %q)", tokens[0].value)
	}
	if tokens[2].kind != tkIdent {
		return fmt.Errorf("write target catalog must be an identifier")
	}
	if blockedWriteCatalogs[tokens[2].upper] {
		return fmt.Errorf("system catalog %q is not allowed as write target", tokens[2].value)
	}
	if tokens[3].kind != tkDot ||
		tokens[4].kind != tkIdent || tokens[4].upper != "MAIN" ||
		tokens[5].kind != tkDot ||
		tokens[6].kind != tkIdent {
		return fmt.Errorf("write target must be <catalog>.main.hep_proto_<proto>_<name>")
	}
	if !hepProtoTableName.MatchString(tokens[6].value) {
		return fmt.Errorf("write target table must match hep_proto_<proto>_<name> (got %q)", tokens[6].value)
	}

	i := 7
	if i < len(tokens) && tokens[i].kind == tkLParen {
		depth := 0
		for i < len(tokens) {
			switch tokens[i].kind {
			case tkLParen:
				depth++
			case tkRParen:
				depth--
				i++
				if depth == 0 {
					goto afterCols
				}
				continue
			}
			i++
		}
		return fmt.Errorf("write SQL has an unclosed column list")
	}
afterCols:
	if i >= len(tokens) || tokens[i].kind != tkIdent || tokens[i].upper != "VALUES" {
		return fmt.Errorf("write SQL must use INSERT ... VALUES (SELECT/FROM is not allowed)")
	}

	for _, tok := range tokens {
		if tok.kind != tkIdent {
			continue
		}
		switch tok.upper {
		case "SELECT", "FROM", "JOIN", "UNION", "EXCEPT", "INTERSECT",
			"TABLE", "PIVOT", "UNPIVOT", "REPLACE", "OVERWRITE", "RETURNING":
			return fmt.Errorf("blocked keyword %q in write SQL", tok.value)
		}
	}
	return nil
}

func tokensForValidation(sql string) ([]token, error) {
	trimmed := strings.TrimSpace(sql)
	if trimmed == "" {
		return nil, fmt.Errorf("empty SQL query")
	}
	tokens := tokenize(trimmed)
	if len(tokens) == 0 {
		return nil, fmt.Errorf("empty SQL query after parsing")
	}
	return tokens, nil
}

// rejectSQLHazards applies the GHSA-rm5w-rqr7-2h54 checks shared by read and write SQL.
// skipDML lists keywords that may appear (the write path allows INSERT itself).
func rejectSQLHazards(tokens []token, skipDML map[string]bool) error {
	if tok, ok := invalidToken(tokens); ok {
		return invalidTokenError(tok)
	}

	for _, tok := range tokens {
		if tok.kind == tkSemi {
			return fmt.Errorf("semicolons are not allowed (prevents multi-statement injection)")
		}
	}

	for _, tok := range tokens {
		if tok.kind != tkIdent {
			continue
		}
		if skipDML[tok.upper] {
			continue
		}
		if blockedDML[tok.upper] {
			return fmt.Errorf("blocked keyword %q (DML/DDL operations are not allowed)", tok.value)
		}
	}

	for i, tok := range tokens {
		if tok.kind != tkIdent {
			continue
		}
		if strings.HasPrefix(tok.upper, ducklakeMetadataPrefix) {
			return fmt.Errorf("the DuckLake catalog database %q is not allowed", tok.value)
		}
		if blockedRelations[tok.upper] {
			return fmt.Errorf("%q is not allowed (engine settings hold credentials)", tok.value)
		}
		if isBlockedRoutine(tok.upper) {
			if i+1 < len(tokens) && tokens[i+1].kind == tkLParen {
				return fmt.Errorf("blocked function %q (file, network, external database and maintenance functions are not allowed)", tok.value)
			}
		}
	}

	if err := rejectFilePathRelations(tokens); err != nil {
		return err
	}

	selectSeen := false
	fromSeen := false
	for _, tok := range tokens {
		if tok.kind != tkIdent {
			continue
		}
		if tok.upper == "SELECT" {
			selectSeen = true
			fromSeen = false
		}
		if tok.upper == "FROM" {
			fromSeen = true
		}
		if tok.upper == "INTO" && selectSeen && !fromSeen {
			return fmt.Errorf("SELECT INTO is not allowed")
		}
	}

	for _, tok := range tokens {
		if tok.kind == tkIdent && tok.upper == "CALL" {
			return fmt.Errorf("CALL statements are not allowed")
		}
	}

	return nil
}

// rejectFilePathRelations rejects DuckDB replacement scans, which read a file
// when a string literal is used as a table: SELECT * FROM '/path/file.parquet'.
// There is no function name for the routine denylist to see (GHSA-c5mq-r27x-v29v).
func rejectFilePathRelations(tokens []token) error {
	depth := 0
	relationList := map[int]bool{}
	expecting := map[int]bool{}

	for i, tok := range tokens {
		switch tok.kind {
		case tkLParen:
			if expecting[depth] {
				expecting[depth+1] = true
			}
			depth++
		case tkRParen:
			delete(expecting, depth)
			delete(relationList, depth)
			if depth > 0 {
				depth--
			}
		case tkComma:
			if relationList[depth] {
				expecting[depth] = true
			}
		case tkString:
			if expecting[depth] {
				return fmt.Errorf("file path table references are not allowed")
			}
		case tkIdent:
			upper := tok.upper
			if upper == "FROM" || upper == "JOIN" {
				expecting[depth] = true
				relationList[depth] = true
				continue
			}
			if startsRelationStatement(tokens, i) {
				expecting[depth] = true
				continue
			}
			if isRelationNoise(upper) {
				continue
			}
			if relationList[depth] && isFromListEnd(upper) {
				relationList[depth] = false
				expecting[depth] = false
				continue
			}
			if upper == "ON" || upper == "USING" {
				expecting[depth] = false
				continue
			}
			if !expecting[depth] {
				continue
			}
			// EXTRACT(YEAR FROM TIMESTAMP '...') and similar typed literals are
			// values, not replacement-scan paths.
			if isTypedLiteralPrefix(upper) && i+1 < len(tokens) && tokens[i+1].kind == tkString {
				expecting[depth] = false
				continue
			}
			if isEscapeStringPrefix(upper) && i+1 < len(tokens) && tokens[i+1].kind == tkString {
				return fmt.Errorf("file path table references are not allowed")
			}
			if upper == "U" && i+2 < len(tokens) &&
				tokens[i+1].kind == tkOp && tokens[i+1].value == "&" &&
				tokens[i+2].kind == tkString {
				return fmt.Errorf("file path table references are not allowed")
			}
			if isFilePathName(tokens, i) {
				return fmt.Errorf("file path table references are not allowed")
			}
			if !startsSubquery(upper) {
				relationList[depth] = true
			}
			expecting[depth] = false
		}
	}
	return nil
}

// startsRelationStatement reports a keyword that, like FROM, is followed by a
// relation: DESCRIBE, SHOW, SUMMARIZE, TABLE, PIVOT and UNPIVOT read
// `'file.csv'` the way FROM does. Only the statement position counts (the
// start of the query or of a parenthesis, or after another such keyword), so a
// column that shares the name is left alone.
func startsRelationStatement(tokens []token, i int) bool {
	tok := tokens[i]
	if isQuotedIdent(tok) {
		return false
	}
	switch tok.upper {
	case "DESCRIBE", "SHOW", "SUMMARIZE", "TABLE", "PIVOT", "UNPIVOT", "PIVOT_WIDER", "PIVOT_LONGER":
	default:
		return false
	}
	if i == 0 {
		return true
	}
	prev := tokens[i-1]
	switch prev.kind {
	case tkLParen, tkRParen:
		return true
	case tkIdent:
		if isQuotedIdent(prev) {
			return false
		}
		switch prev.upper {
		case "DESCRIBE", "SHOW", "SUMMARIZE", "EXPLAIN", "ANALYZE",
			"UNION", "EXCEPT", "INTERSECT", "ALL", "DISTINCT", "NAME":
			return true
		}
	}
	return false
}

func isQuotedIdent(tok token) bool {
	return tok.kind == tkIdent && strings.HasPrefix(tok.value, "\"")
}

// fileNameExtensions are the endings DuckDB opens as a file when a table of
// that name does not exist. `FROM secret.csv` is schema "secret", table "csv"
// to the parser and the file ./secret.csv to the binder.
var fileNameExtensions = map[string]bool{
	"CSV": true, "TSV": true, "PARQUET": true, "JSON": true, "JSONL": true,
	"NDJSON": true, "GEOJSON": true, "GZ": true, "ZST": true, "XLSX": true,
	"DB": true, "DDB": true, "DUCKDB": true, "SQLITE": true, "SQLITE3": true,
	"AVRO": true, "ARROW": true, "ARROWS": true, "IPC": true,
}

// isFilePathName reports a table name at tokens[i] that DuckDB would open as a
// file. A replacement scan joins the parts of the name with dots, so
// "/etc/homer/homer".json and secret.csv are paths as much as
// "/etc/homer/homer.json" is.
func isFilePathName(tokens []token, i int) bool {
	parts := []token{tokens[i]}
	for j := i + 1; j+1 < len(tokens) && tokens[j].kind == tkDot && tokens[j+1].kind == tkIdent; j += 2 {
		parts = append(parts, tokens[j+1])
	}
	if end := i + 2*len(parts) - 1; end < len(tokens) && tokens[end].kind == tkLParen {
		return false // a function call; isBlockedRoutine decides
	}
	for _, part := range parts {
		if !isQuotedIdent(part) {
			continue
		}
		if strings.ContainsAny(part.upper, "/\\.:*?[]{}~") {
			return true
		}
	}
	return len(parts) > 1 && fileNameExtensions[parts[len(parts)-1].upper]
}

func isRelationNoise(upper string) bool {
	switch upper {
	case "AS", "LATERAL", "ONLY", "NATURAL", "INNER", "OUTER",
		"LEFT", "RIGHT", "FULL", "CROSS", "SEMI", "ANTI", "POSITIONAL":
		return true
	default:
		return false
	}
}

func isFromListEnd(upper string) bool {
	switch upper {
	case "WHERE", "GROUP", "ORDER", "LIMIT", "OFFSET", "HAVING",
		"QUALIFY", "WINDOW", "UNION", "EXCEPT", "INTERSECT", "FETCH":
		return true
	default:
		return false
	}
}

func startsSubquery(upper string) bool {
	switch upper {
	case "SELECT", "WITH", "VALUES":
		return true
	default:
		return false
	}
}

func isEscapeStringPrefix(upper string) bool {
	switch upper {
	case "E", "X", "B", "N":
		return true
	default:
		return false
	}
}

func isTypedLiteralPrefix(upper string) bool {
	switch upper {
	case "TIMESTAMP", "TIMESTAMPTZ", "DATE", "TIME", "INTERVAL",
		"VARCHAR", "CHAR", "CHARACTER", "BOOLEAN", "BOOL", "BLOB",
		"JSON", "UUID", "TINYINT", "SMALLINT", "INTEGER", "INT", "BIGINT",
		"HUGEINT", "FLOAT", "DOUBLE", "DECIMAL", "NUMERIC", "REAL":
		return true
	default:
		return false
	}
}

// ---- ExprType --------------------------------------------------------------

// ExprType identifies the kind of SQL expression being validated.
type ExprType int

const (
	ExprSelect  ExprType = iota // SELECT clause (columns, aggregations)
	ExprGroupBy                 // GROUP BY clause
	ExprOrderBy                 // ORDER BY clause
)

// ---- ValidateExpression ----------------------------------------------------

// blockedExprKeywords are keywords that should never appear in SQL expression fragments.
var blockedExprKeywords = map[string]bool{
	"INSERT":    true,
	"UPDATE":    true,
	"DELETE":    true,
	"DROP":      true,
	"ALTER":     true,
	"CREATE":    true,
	"TRUNCATE":  true,
	"GRANT":     true,
	"REVOKE":    true,
	"EXEC":      true,
	"EXECUTE":   true,
	"COPY":      true,
	"EXPORT":    true,
	"IMPORT":    true,
	"ATTACH":    true,
	"DETACH":    true,
	"LOAD":      true,
	"INSTALL":   true,
	"SET":       true,
	"INTO":      true,
	"CALL":      true,
	"UNION":     true,
	"EXCEPT":    true,
	"INTERSECT": true,
	// Clause boundary keywords that must not appear inside expression fragments.
	// They indicate the start of a new SQL clause and would corrupt the query
	// when concatenated into SELECT/GROUP BY/ORDER BY positions.
	// Note: FROM is intentionally omitted because it appears in EXTRACT(... FROM ...).
	"WHERE":  true,
	"LIMIT":  true,
	"OFFSET": true,
	"HAVING": true,
}

// ValidateExpression validates a SQL expression fragment (for SELECT, GROUP BY, ORDER BY).
// Returns nil if safe, or an error describing the violation.
func ValidateExpression(expr string, exprType ExprType) error {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil // empty is fine, caller uses default
	}

	// Reject SQL comment markers BEFORE tokenization, because the tokenizer
	// strips comments but callers concatenate the raw string into SQL.
	// A comment like "timestamp DESC --" would pass token validation but
	// comment out server-appended clauses (e.g. LIMIT) in the final SQL.
	// Use token-aware scanning so "--" / "/*" inside string literals or
	// double-quoted identifiers are not false-positives (same as node SQL).
	if ContainsUnsafeComment(trimmed) {
		return fmt.Errorf("SQL comments are not allowed in %s expression", exprTypeName(exprType))
	}

	tokens := tokenize(trimmed)
	if len(tokens) == 0 {
		return nil
	}
	if tok, ok := invalidToken(tokens); ok {
		return fmt.Errorf("%v (%s expression)", invalidTokenError(tok), exprTypeName(exprType))
	}

	// 1. No semicolons
	for _, tok := range tokens {
		if tok.kind == tkSemi {
			return fmt.Errorf("semicolons are not allowed in %s expression", exprTypeName(exprType))
		}
	}

	// 2. No subqueries: reject SELECT keyword inside expression
	for _, tok := range tokens {
		if tok.kind == tkIdent && tok.upper == "SELECT" {
			return fmt.Errorf("subqueries (SELECT) are not allowed in %s expression", exprTypeName(exprType))
		}
	}

	// 3. No DML/DDL keywords
	for _, tok := range tokens {
		if tok.kind != tkIdent {
			continue
		}
		if blockedExprKeywords[tok.upper] {
			return fmt.Errorf("blocked keyword %q in %s expression", tok.value, exprTypeName(exprType))
		}
	}

	// 4. No blocked functions
	for i, tok := range tokens {
		if tok.kind != tkIdent {
			continue
		}
		if strings.HasPrefix(tok.upper, ducklakeMetadataPrefix) || blockedRelations[tok.upper] {
			return fmt.Errorf("%q is not allowed in %s expression", tok.value, exprTypeName(exprType))
		}
		if isBlockedRoutine(tok.upper) {
			if i+1 < len(tokens) && tokens[i+1].kind == tkLParen {
				return fmt.Errorf("blocked function %q in %s expression", tok.value, exprTypeName(exprType))
			}
		}
	}

	// DuckDB reads `(FROM t)` as a subquery, so the SELECT check above does
	// not keep relations out of an expression.
	if err := rejectFilePathRelations(tokens); err != nil {
		return fmt.Errorf("%v in %s expression", err, exprTypeName(exprType))
	}

	// 5. Balanced parentheses
	depth := 0
	for _, tok := range tokens {
		if tok.kind == tkLParen {
			depth++
		}
		if tok.kind == tkRParen {
			depth--
		}
		if depth < 0 {
			return fmt.Errorf("unbalanced parentheses in %s expression", exprTypeName(exprType))
		}
	}
	if depth != 0 {
		return fmt.Errorf("unbalanced parentheses in %s expression", exprTypeName(exprType))
	}

	return nil
}

func exprTypeName(t ExprType) string {
	switch t {
	case ExprSelect:
		return "SELECT"
	case ExprGroupBy:
		return "GROUP BY"
	case ExprOrderBy:
		return "ORDER BY"
	default:
		return "SQL"
	}
}

// ---- IsLimitableQuery ------------------------------------------------------

// IsLimitableQuery returns true if the SQL query is of a type that accepts a
// LIMIT clause (SELECT, WITH). Statements like SHOW, DESCRIBE, EXPLAIN, and
// PRAGMA do not accept LIMIT and should not have one appended automatically.
func IsLimitableQuery(sql string) bool {
	tokens := tokenize(strings.TrimSpace(sql))
	if len(tokens) == 0 {
		return false
	}
	first := tokens[0]
	if first.kind != tkIdent {
		return false
	}
	switch first.upper {
	case "SELECT", "WITH":
		return true
	default:
		return false
	}
}

// ---- HasLimitToken ---------------------------------------------------------

// HasLimitToken checks if the SQL contains a LIMIT clause as a real token
// (not inside a string literal or comment, and not just used as an alias).
// It requires that LIMIT is followed by a numeric literal or the keyword ALL
// to distinguish a real LIMIT clause from an identifier named "LIMIT".
func HasLimitToken(sql string) bool {
	tokens := tokenize(sql)
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.kind == tkIdent && tok.upper == "LIMIT" {
			// Treat as real LIMIT clause only if followed by a number or ALL
			if i+1 < len(tokens) {
				next := tokens[i+1]
				if next.kind == tkNumber || (next.kind == tkIdent && next.upper == "ALL") {
					return true
				}
			}
		}
	}
	return false
}

// plainExpressionFunctions are the functions an account without the right to
// send raw SQL may call in the select, group_by and order_by of a search:
// aggregates, and the conversions a chart or a grouped list needs. None of
// them makes a value much larger than its arguments. rejectGrowingValues
// keeps the other ways to build a large value out of these expressions:
// operators such as ||, tuple and list values, min/max with a second
// argument, and JSON paths that take more than one element.
var plainExpressionFunctions = map[string]bool{
	"COUNT": true, "SUM": true, "AVG": true, "MIN": true, "MAX": true,
	"ANY_VALUE": true, "FIRST": true, "LAST": true, "MEDIAN": true,
	"APPROX_COUNT_DISTINCT": true, "STDDEV": true, "QUANTILE_CONT": true,
	"ROUND": true, "FLOOR": true, "CEIL": true, "ABS": true,
	"COALESCE": true, "NULLIF": true, "CAST": true, "TRY_CAST": true,
	"LOWER": true, "UPPER": true, "TRIM": true, "LENGTH": true,
	"SUBSTR": true, "SUBSTRING": true, "SPLIT_PART": true,
	"DATE_TRUNC": true, "TIME_BUCKET": true, "DATE_PART": true, "EXTRACT": true,
	"EPOCH": true, "EPOCH_MS": true, "EPOCH_NS": true, "TO_TIMESTAMP": true,
	"STRFTIME": true, "JSON_EXTRACT": true, "JSON_EXTRACT_STRING": true,
}

const (
	maxPlainExpressionLen   = 4096 // bytes
	maxPlainExpressionItems = 64   // comma-separated items at the top level
)

// plainListBrackets may stand before a bracket that holds several items.
var plainListBrackets = map[string]bool{"IN": true, "OVER": true}

// rejectGrowingValues refuses what makes a value larger than its arguments
// without a function outside plainExpressionFunctions: the || operator,
// tuple and ARRAY values, min/max with a second argument, and JSON paths
// that are not one plain string naming a single element.
func rejectGrowingValues(tokens []token) error {
	type bracket struct {
		name      string
		listOK    bool
		commas    int
		lastComma int
	}
	stack := []bracket{{listOK: true}}
	for i, tok := range tokens {
		top := &stack[len(stack)-1]
		switch tok.kind {
		case tkLParen:
			b := bracket{}
			if i > 0 && tokens[i-1].kind == tkIdent && !isQuotedIdent(tokens[i-1]) {
				b.name = tokens[i-1].upper
				b.listOK = plainExpressionFunctions[b.name] || plainListBrackets[b.name]
			}
			stack = append(stack, b)
		case tkRParen:
			if len(stack) == 1 {
				return fmt.Errorf("unbalanced parentheses")
			}
			if top.name == "JSON_EXTRACT" || top.name == "JSON_EXTRACT_STRING" {
				path := tokens[i-1]
				if top.commas != 1 || top.lastComma != i-2 || path.kind != tkString || path.value[0] != '\'' ||
					strings.Contains(path.value, "*") || strings.Contains(path.value, "..") {
					return fmt.Errorf("the path of %s must be a plain string without wildcards", strings.ToLower(top.name))
				}
			}
			stack = stack[:len(stack)-1]
		case tkComma:
			if !top.listOK {
				return fmt.Errorf("a list of values in brackets is not available")
			}
			if top.name == "MIN" || top.name == "MAX" {
				return fmt.Errorf("%s takes one argument", strings.ToLower(top.name))
			}
			top.commas++
			top.lastComma = i
			if len(stack) == 1 && top.commas >= maxPlainExpressionItems {
				return fmt.Errorf("more than %d items", maxPlainExpressionItems)
			}
		case tkIdent:
			if tok.upper == "ARRAY" && !isQuotedIdent(tok) {
				return fmt.Errorf("ARRAY is not available")
			}
		case tkOp:
			if tok.value == "||" {
				return fmt.Errorf("the || operator is not available")
			}
		}
	}
	return nil
}

// ValidatePlainExpression is ValidateExpression for an account that may not
// send raw SQL. On top of it, a function call must be one of
// plainExpressionFunctions, and the expression holds no subquery and no list
// or struct literal. ValidateExpression accepts any function the block list
// does not name, and that list cannot name every function that builds a large
// value (repeat, lpad, range as a list, ...). rejectGrowingValues then keeps
// out the operators and expression forms that enlarge a value without a
// function call, and the expression itself is limited to
// maxPlainExpressionLen bytes and maxPlainExpressionItems items.
func ValidatePlainExpression(expr string, exprType ExprType) error {
	if len(expr) > maxPlainExpressionLen {
		return fmt.Errorf("the %s expression is longer than %d bytes", exprTypeName(exprType), maxPlainExpressionLen)
	}
	if err := ValidateExpression(expr, exprType); err != nil {
		return err
	}
	tokens := tokenize(expr)
	for i, tok := range tokens {
		switch tok.kind {
		case tkIdent:
			if isQuotedIdent(tok) {
				// A quoted name is a call too when a bracket follows.
				if i+1 < len(tokens) && tokens[i+1].kind == tkLParen {
					return fmt.Errorf("function %s is not available in %s expression", tok.value, exprTypeName(exprType))
				}
				continue
			}
			switch tok.upper {
			case "SELECT", "FROM", "WITH", "LAMBDA":
				return fmt.Errorf("%s is not available in %s expression", tok.value, exprTypeName(exprType))
			}
			if i+1 < len(tokens) && tokens[i+1].kind == tkLParen && !plainExpressionFunctions[tok.upper] && !plainExpressionKeywords[tok.upper] {
				return fmt.Errorf("function %q is not available in %s expression (raw SQL is for administrators)", tok.value, exprTypeName(exprType))
			}
		case tkOp:
			if strings.ContainsAny(tok.value, "[]{}") || strings.Contains(tok.value, "->") {
				return fmt.Errorf("%q is not available in %s expression", tok.value, exprTypeName(exprType))
			}
		}
	}
	if err := rejectGrowingValues(tokens); err != nil {
		return fmt.Errorf("%v in %s expression", err, exprTypeName(exprType))
	}
	return nil
}

// plainExpressionKeywords may stand before a bracket without being a call.
var plainExpressionKeywords = map[string]bool{
	"AND": true, "OR": true, "NOT": true, "IN": true, "AS": true, "BY": true,
	"WHEN": true, "THEN": true, "ELSE": true, "CASE": true, "DISTINCT": true,
	"FILTER": true, "WHERE": true, "OVER": true, "IS": true, "LIKE": true, "ILIKE": true,
	"BETWEEN": true, "ASC": true, "DESC": true,
}

// EnsureLimit appends "LIMIT max" when the query is SELECT/WITH and has no
// real LIMIT clause. Non-limitable statements (SHOW, PRAGMA, …) are unchanged.
func EnsureLimit(sql string, max int) string {
	if max <= 0 {
		return sql
	}
	if !IsLimitableQuery(sql) {
		return sql
	}
	if HasLimitToken(sql) {
		return sql
	}
	return fmt.Sprintf("%s LIMIT %d", strings.TrimSpace(sql), max)
}

// ---- ContainsUnsafeComment -------------------------------------------------

// ContainsUnsafeComment reports whether sql contains SQL comment markers
// (--, /*, */) that appear outside single-quoted string literals or
// double-quoted identifiers.
// A naive strings.Contains would false-positive on legitimate data like
// session_ids with "--" in them when interpolated into string values.
func ContainsUnsafeComment(sql string) bool {
	tokens, comment := lex(sql)
	if comment {
		return true
	}
	// A closing */ standing alone is unsafe too.
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i].kind == tkStar && tokens[i+1].value == "/" && tokens[i+1].pos == tokens[i].pos+1 {
			return true
		}
	}
	return false
}

// ---- Forbidden identifiers (read-only paths) -------------------------------

// ForbiddenReadOnlyKeywords are statement keywords that must not appear as
// identifiers outside string literals on read-only SELECT paths (node / MCP).
// CALL remains blocked as a real DuckDB statement; matching is token-aware so
// Call-IDs / session_ids that embed words like "call" are not rejected.
var ForbiddenReadOnlyKeywords = map[string]bool{
	"ATTACH":   true,
	"DETACH":   true,
	"COPY":     true,
	"PRAGMA":   true,
	"INSTALL":  true,
	"LOAD":     true,
	"CALL":     true,
	"CREATE":   true,
	"ALTER":    true,
	"DROP":     true,
	"TRUNCATE": true,
	"INSERT":   true,
	"UPDATE":   true,
	"DELETE":   true,
	"MERGE":    true,
	"REPLACE":  true,
	"GRANT":    true,
	"REVOKE":   true,
	"VACUUM":   true,
	"ANALYZE":  true,
	"EXPORT":   true,
	"IMPORT":   true,
}

// ContainsForbiddenIdentifier reports whether sql contains any of the given
// keywords as identifier tokens outside string literals. A naive whole-string
// regex would false-positive on Call-IDs / session_ids that embed words like
// "call" or "delete".
func ContainsForbiddenIdentifier(sql string, forbidden map[string]bool) bool {
	if len(forbidden) == 0 {
		return false
	}
	for _, tok := range tokenize(sql) {
		if tok.kind == tkInvalid {
			return true
		}
		if tok.kind != tkIdent {
			continue
		}
		if forbidden[tok.upper] {
			return true
		}
	}
	return false
}

// ---- SafeString ------------------------------------------------------------

const maxSafeStringLen = 1000

// SafeString sanitizes a user-supplied string value for safe interpolation
// into a SQL single-quoted string context. It escapes single quotes, strips
// null bytes and control characters, and enforces a length limit.
//
// Usage: fmt.Sprintf("column = '%s'", SafeString(userInput))
func SafeString(s string) string {
	// Length limit (truncate safely on rune boundaries to avoid splitting UTF-8)
	if len(s) > maxSafeStringLen {
		runes := []rune(s)
		if len(runes) > maxSafeStringLen {
			runes = runes[:maxSafeStringLen]
		}
		s = string(runes)
	}

	var b strings.Builder
	b.Grow(len(s) + 10)

	for _, r := range s {
		// Strip null bytes
		if r == 0 {
			continue
		}
		// Strip non-printable control characters (keep tab, newline, carriage return)
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
			continue
		}
		// Escape single quotes
		if r == '\'' {
			b.WriteString("''")
			continue
		}
		// Escape backslashes (prevent DuckDB escape interpretation)
		if r == '\\' {
			b.WriteString("\\\\")
			continue
		}
		b.WriteRune(r)
	}

	return b.String()
}
