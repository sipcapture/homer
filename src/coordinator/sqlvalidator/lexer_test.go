package sqlvalidator

import (
	"strings"
	"testing"
)

func TestLexerEndsStringsNamesAndCommentsLikeDuckDB(t *testing.T) {
	refused := map[string]string{
		"dollar string with multi-byte text": "SELECT $$" + strings.Repeat("é", 40) + "$$ AS a, current_setting('threads') AS leak___",
		"name ending in $$":                  "SELECT 1 AS x$$, current_setting('threads') AS y$$",
		"name ending in $tag$":               "SELECT 1 AS x$a$, current_setting('threads') AS y$a$",
		"comment ended by CR":                "SELECT 1 -- \r , current_setting('threads')",
		"zero width space before (":          "SELECT current_setting\u200b('threads')",
		"word joiner before (":               "SELECT current_setting\u2060('threads')",
		"byte order mark before (":           "SELECT current_setting\ufeff('threads')",
		"escape string":                      "SELECT e'\\'' , current_setting('threads') , e'\\''",
		"number, then escape string":         "SELECT 1E'\\'' , current_setting('threads') , 2E'\\''",
		"Kelvin sign for K":                  "SELECT * FROM duc\u212adb_settings()",
		"long s for s":                       "SELECT current_\u017fetting('threads')",
		"dotless i for i":                    "SELECT current_sett\u0131ng('threads')",
		"zero width joiner outside quotes":   "SELECT 1\u200d",
		"no-break space outside quotes":      "SELECT\u00a01",
		"byte order mark outside quotes":     "\ufeffSELECT 1",
		"space DuckDB may read as a name":    "SELECT $t$a$t$\ufeff$$, 1 FROM duckdb_settings()\u0085",
		"name after a numbered parameter":    "SELECT $1t$a$t$, '', current_setting('threads')",
		"line separator outside quotes":      "SELECT 1\u2028FROM t",
		"control character outside quotes":   "SELECT 1 \x01",
		"NUL inside a string":                "SELECT 'a\x00b'",
		"string without an end":              "SELECT 'a",
		"quoted name without an end":         "SELECT 1 AS \"a",
		"dollar string without an end":       "SELECT $$a",
		"comment without an end":             "SELECT 1 /* a",
		"not UTF-8":                          "SELECT 'a\xffb'",
		"statement hidden behind x$$":        "SELECT 1 AS x$$ ; DELETE FROM t ; SELECT 2 AS y$$",
		"quote in a nested comment":          "SELECT 1 /* /* */ ' */ , current_setting('threads') /* ' */",
		"escape string joined on a new line": "SELECT e'a'\n'\\' , 1 AS x' , current_setting('threads') , 'z'",
		"the same, past a comment":           "SELECT e'a' -- c\n '\\' , 1 AS x' , current_setting('threads') , 'z'",
		"number with _, then escape string":  "SELECT 1_000e'\\'' , current_setting('threads') , 2e'\\''",
	}
	for name, query := range refused {
		if err := ValidateRawSQL(query); err == nil {
			t.Errorf("%s: accepted %q", name, query)
		}
	}

	accepted := map[string]string{
		"dollar string with multi-byte text": "SELECT $$" + strings.Repeat("é", 40) + "$$ AS a, 1 AS b",
		"tagged dollar string":               "SELECT $q$it's -- not a comment$q$ AS a",
		"name with $ inside":                 "SELECT 1 AS a$b",
		"escape string":                      "SELECT e'a\\nb' AS a, e'it\\'s' AS b, 2 AS c",
		"parameters":                         "SELECT * FROM t WHERE a = $1 AND b = $name",
		"name in another alphabet":           "SELECT 1 AS имя, 2 AS größe, 3 AS 名前",
		"other characters inside quotes":     "SELECT 'a\u200db\u2028c\u00a0d' AS \"x\u200dy\ufeffz\"",
		"comment ended by CRLF":              "SELECT 1 -- note\r\nFROM t",
		"numbers":                            "SELECT 1e5, 1.5E-3, .5, 1e, 0x1F FROM t",
		"session id with dashes":             "SELECT * FROM t WHERE sid = 'a--b/*c*/'",
	}
	for name, query := range accepted {
		if err := ValidateRawSQL(query); err != nil {
			t.Errorf("%s: refused %q: %v", name, query, err)
		}
	}
}

func TestLexerTokens(t *testing.T) {
	for query, want := range map[string]string{
		"x$$ y":                         "x$$ y",
		"x$a$ y":                        "x$a$ y",
		"$$a$$ y":                       "'$$a$$' y",
		"$t$a$t$ y":                     "'$t$a$t$' y",
		"$$é$$ y":                       "'$$é$$' y",
		"$tag$é$tag$ y $tag$":           "'$tag$é$tag$' y '$tag$' <unterminated>",
		"$1 y":                          "$1 y",
		"$name y":                       "$name y",
		"e'\\'' y":                      "e ''\\''' y",
		"E'\\\\' y":                     "E ''\\\\'' y",
		"xe'\\' y'":                     "xe ''\\'' y ''' <unterminated>",
		"n'\\' y'":                      "n ''\\'' y ''' <unterminated>",
		"1e5 y":                         "1e5 y",
		"1e y":                          "1 e y",
		"1_000e'\\'' y":                 "1_000 e ''\\''' y",
		"1__0e'\\' y'":                  "1 __0e ''\\'' y ''' <unterminated>",
		"1.5_0e1_0 y":                   "1.5_0e1_0 y",
		"0b1e'\\' y'":                   "0 b1e ''\\'' y ''' <unterminated>",
		"e'a'\n'\\' y' z":               "e ''a'\n'\\' y'' z",
		"e'a' -- c\r\n -- d\n 'b\\'' z": "e ''a' -- c\r\n -- d\n 'b\\''' z",
		"e'a' '\\' y' z":                "e ''a'' ''\\'' y '' z' <unterminated>",
		"e'a' -- c":                     "e ''a''",
		"'a'\n'\\' y' z":                "''a'' ''\\'' y '' z' <unterminated>",
		"1e+ y":                         "1 e + y",
		"1E'\\'' y":                     "1 E ''\\''' y",
		"1 -- c\r y":                    "1 y",
		"1 -- c\n y":                    "1 y",
		"1 /* /* */ ' */ y":             "1 y",
		"1 /*/ 2 */ y":                  "1 y",
		"1 /* 2 */*/ y":                 "1 * / y",
		"1 /* 2 /* 3 y":                 "1 <unterminated>",
		"a\u200bb":                      "a \u200b b",
		"$1t$a$t$ y":                    "$1 t$a$t$ y",
		"$n$a$n$ y":                     "'$n$a$n$' y",
		"a\u2028b":                      "a \u2028 b",
		"\"a\"\"b\" y":                  "\"a\"\"b\" y",
		"'a''b' y":                      "''a''b'' y",
		"'a\\' y":                       "''a\\'' y",
		"duc\u212adb_settings":          "duc\u212adb_settings",
	} {
		var got []string
		for _, tok := range tokenize(query) {
			if tok.kind == tkString {
				got = append(got, "'"+tok.value+"'")
				continue
			}
			if tok.kind == tkInvalid && tok.value == unterminatedText {
				got = append(got, "<unterminated>")
				continue
			}
			got = append(got, tok.value)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q: tokens %q, want %q", query, strings.Join(got, " "), want)
		}
	}
	if tok := tokenize("duc\u212adb_settings")[0]; tok.upper != "DUCKDB_SETTINGS" {
		t.Errorf("Kelvin sign: name compared as %q, want DUCKDB_SETTINGS", tok.upper)
	}
}

func TestCommentsAreFoundWhereDuckDBFindsThem(t *testing.T) {
	for query, want := range map[string]bool{
		"a -- b":              true,
		"a /* b */":           true,
		"a */ b":              true,
		"a * / b":             false,
		"a * b / c":           false,
		"'a -- b'":            false,
		"$$ -- $$":            false,
		"\"a -- b\"":          false,
		"e'\\' -- '":          false,
		"1 AS x$$ -- $$":      true,
		"1 AS x$t$ /* $t$":    true,
		"e'a' -- c\n 'b'":     true,
		"e'a'\n'b -- c'":      false,
		"/* /* */ ' */":       true,
		"'\\' -- '":           true,
		"$$" + "é" + "$$ -- ": true,
	} {
		if got := ContainsUnsafeComment(query); got != want {
			t.Errorf("ContainsUnsafeComment(%q) = %v, want %v", query, got, want)
		}
	}
}

func TestExpressionsAreReadTheWayTheEngineReadsThem(t *testing.T) {
	for _, expr := range []string{
		"1 AS x$$, current_setting('threads') AS y$$",
		"$$" + strings.Repeat("é", 30) + "$$, current_setting('threads')",
		"current_setting\u200b('threads')",
		"e'\\'' , current_setting('threads') , e'\\''",
		// Put into `SELECT <expr> FROM t WHERE call_id = '<value>'`, an
		// unclosed quote turns the text of the next string into SQL.
		"1 AS a, '",
		"1 AS \"a",
		"1 AS a, $$",
		"1 AS a, $t$",
		"1 AS a, e'\\'",
		"1 AS x$$ -- $$",
		"a\u200d",
		"'a\x00'",
	} {
		if err := ValidateExpression(expr, ExprSelect); err == nil {
			t.Errorf("accepted %q", expr)
		}
	}
	for _, expr := range []string{
		"count(*) AS total, max(имя) AS größe",
		"e'a\\'b' AS a",
		"$$é$$ AS a",
	} {
		if err := ValidateExpression(expr, ExprSelect); err != nil {
			t.Errorf("refused %q: %v", expr, err)
		}
	}
}
