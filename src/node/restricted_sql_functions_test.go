// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package node

import (
	"sort"
	"strings"
	"testing"

	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/sqlvalidator"
)

// restrictedSyntax are names of the restricted list that the engine parses as
// syntax and does not list as a function.
var restrictedSyntax = map[string]bool{
	"CAST": true, "TRY_CAST": true, "EXTRACT": true, "POSITION": true, "SUBSTRING": true,
	"CURRENT_TIMESTAMP": true, "CURRENT_DATE": true, "IF": true, "COUNT_IF": true,
	"COALESCE": true, "IFNULL": true,
}

// Restricted SQL may call only the functions of a list. Each name on it must
// be a function of the engine that works on its arguments: not a table
// function, which reads something, and not a name the engine does not know,
// which an extension could define later.
func TestRestrictedSQLFunctionsExistInTheEngine(t *testing.T) {
	_, db := sqliteLakeNode(t, config.S3Config{})

	rows, err := db.Query("SELECT upper(function_name), string_agg(DISTINCT function_type, ',') FROM duckdb_functions() GROUP BY 1")
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			t.Fatal(err)
		}
		kinds[name] = kind
	}
	rows.Close()
	if len(kinds) < 500 {
		t.Fatalf("only %d functions listed; the query no longer sees them", len(kinds))
	}

	names := sqlvalidator.RestrictedFunctionNames()
	sort.Strings(names)
	for _, name := range names {
		kind, ok := kinds[name]
		if !ok {
			if !restrictedSyntax[name] {
				t.Errorf("%s is not a function of the engine", name)
			}
			continue
		}
		if strings.Contains(kind, "table") || strings.Contains(kind, "pragma") {
			t.Errorf("%s is a %s function", name, kind)
		}
	}
}

// None of the text functions of the list returns more than it was given.
func TestRestrictedSQLTextFunctionsDoNotGrowAValue(t *testing.T) {
	_, db := sqliteLakeNode(t, config.S3Config{})
	const in = 4000
	calls := []string{
		"lower(s)", "upper(s)", "trim(s)", "ltrim(s)", "rtrim(s)",
		"substr(s, 1, 100000000)", "substring(s, 1, 100000000)", "left(s, 100000000)", "right(s, 100000000)",
		"split_part(s, 'q', 1)", "regexp_extract(s, '.*')", "CAST(s AS VARCHAR)",
		"coalesce(s, s)", "greatest(s, s)", "least(s, s)", "max(s)", "min(s)", "any_value(s)", "first(s)", "last(s)",
		"arg_max(s, 1)", "mode(s)", "CASE WHEN true THEN s ELSE s END",
		"json_extract_string(j, '$.a')", "CAST(json_extract(j, '$') AS VARCHAR)",
	}
	for _, call := range calls {
		query := "SELECT length(CAST(" + call + " AS VARCHAR)) FROM (SELECT repeat('x', 4000) AS s, '{\"a\":\"' || repeat('x', 3990) || '\"}' AS j)"
		if err := sqlvalidator.ValidateRestrictedSQL("SELECT " + call + " FROM t"); err != nil {
			t.Errorf("%s is not restricted SQL: %v", call, err)
			continue
		}
		var n int
		if err := db.QueryRow(query).Scan(&n); err != nil {
			t.Errorf("%s: %v", call, err)
			continue
		}
		if n > in+10 {
			t.Errorf("%s returned %d characters for %d", call, n, in)
		}
	}
}
