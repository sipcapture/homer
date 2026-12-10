package sqlvalidator

import (
	"strings"
	"testing"
)

// Every string here is typed by a logged-in user. The validators must answer
// for any of them, and a statement they accept must keep the properties the
// rest of the code relies on.
func FuzzValidators(f *testing.F) {
	for _, seed := range []string{
		"SELECT * FROM homer_lake.main.hep_proto_1_call WHERE method = 'INVITE' LIMIT 10",
		"WITH x AS (SELECT 1) SELECT * FROM x",
		"PRAGMA table_info('t')",
		"DESCRIBE t",
		"SELECT 'a''b', \"c\"\"d\", $$e$$, $tag$f$tag$, e'g\\'h', 1e5, .5, -- x\n /* y */ 1",
		"SELECT * FROM \"/etc/passwd\"",
		"INSERT INTO homer_lake.main.hep_proto_1_call (a, b) VALUES (1, 'x')",
		"SELECT '",
		"SELECT \"",
		"SELECT $$",
		"SELECT /*",
		"((((((((",
		"))))))))",
		"SELECT 1e",
		"SELECT . . .",
		"\x00\xff\xfe",
		"",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, sql string) {
		if ValidateRawSQL(sql) == nil {
			for _, tok := range tokenize(strings.TrimSpace(sql)) {
				if tok.kind == tkSemi {
					t.Fatalf("accepted a statement with a semicolon: %q", sql)
				}
				if tok.kind == tkIdent && strings.HasPrefix(tok.upper, ducklakeMetadataPrefix) {
					t.Fatalf("accepted a statement naming the catalog database: %q", sql)
				}
			}
		}
		if ValidateWriteSQL(sql) == nil {
			tokens := tokenize(strings.TrimSpace(sql))
			if len(tokens) < 2 || tokens[0].upper != "INSERT" || tokens[1].upper != "INTO" {
				t.Fatalf("accepted a write that is not INSERT INTO: %q", sql)
			}
		}
		for _, kind := range []ExprType{ExprSelect, ExprGroupBy, ExprOrderBy} {
			_ = ValidateExpression(sql, kind)
		}
		_ = IsLimitableQuery(sql)
		_ = HasLimitToken(sql)
		_ = EnsureLimit(sql, 100)
		_ = ContainsUnsafeComment(sql)
		_ = ContainsForbiddenIdentifier(sql, ForbiddenReadOnlyKeywords)
		_ = SafeString(sql)
	})
}
