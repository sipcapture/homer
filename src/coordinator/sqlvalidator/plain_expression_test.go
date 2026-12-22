// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlvalidator

import (
	"strings"
	"testing"
)

func TestValidatePlainExpression(t *testing.T) {
	accepted := map[string]ExprType{
		"*":                     ExprSelect,
		"method, count(*) AS n": ExprSelect,
		"date_trunc('minute', timestamp) AS t, count(*)":         ExprSelect,
		"count(DISTINCT session_id)":                             ExprSelect,
		"avg(CAST(duration AS DOUBLE))":                          ExprSelect,
		"lower(user_agent), max(timestamp)":                      ExprSelect,
		"sum(CASE WHEN response_code = '200' THEN 1 ELSE 0 END)": ExprSelect,
		"json_extract_string(data_extra, '$.request_uri')":       ExprSelect,
		"method, response_code":                                  ExprGroupBy,
		"date_trunc('hour', timestamp)":                          ExprGroupBy,
		"timestamp DESC":                                         ExprOrderBy,
		"count(*) DESC, method ASC":                              ExprOrderBy,
		"(a + b) * 2":                                            ExprSelect,
		"method IN ('INVITE', 'BYE')":                            ExprSelect,
		"coalesce(a, b, 'x')":                                    ExprSelect,
		"sum(x) OVER (PARTITION BY a, b)":                        ExprSelect,
		"'a||b'":                                                 ExprSelect,
		`"a||b"`:                                                 ExprSelect,
		"max(round(a, 2))":                                       ExprSelect,
	}
	for expr, kind := range accepted {
		if err := ValidatePlainExpression(expr, kind); err != nil {
			t.Errorf("%q: %v", expr, err)
		}
	}

	refused := []string{
		"repeat('x', 1000000000)",
		"lpad('x', 1000000000, 'y')",
		"range(1000000000)",
		"generate_series(1, 1000000000)",
		"list_resize([1], 1000000000)",
		"[1, 2, 3]",
		"{'a': 1}",
		"string_agg(payload, ',')",
		"list(payload)",
		"array_agg(payload)",
		`"repeat"('x', 1000000000)`,
		"main.repeat('x', 1000000000)",
		"'x'.repeat(1000000000)",
		"(SELECT count(*) FROM homer_lake.main.hep_proto_1_call)",
		"(FROM range(10))",
		"list_transform(x, y -> y)",
		"count(*), repeat(method, 1000000)",
		"payload||payload",
		"payload || payload",
		"((payload||payload)||(payload||payload))",
		"payload AS a, a||a AS b",
		"(a, a)",
		"((a), a)",
		"coalesce((a, a))",
		"a IN ((a, a))",
		"CASE WHEN x THEN (a, a) END",
		"payload a, (a,a) b",
		"CAST(j AS VARCHAR ARRAY)",
		"j::VARCHAR ARRAY",
		"max(payload, 1000)",
		"min(payload, 1000)",
		"json_extract(j, '$..*')",
		"json_extract(j, '$[*]')",
		`json_extract(j, e'$.\x2e*')`,
		"json_extract(j, substr('x$', 2))",
		"json_extract(j, p)",
	}
	for _, expr := range refused {
		if err := ValidatePlainExpression(expr, ExprSelect); err == nil {
			t.Errorf("%q: accepted", expr)
		}
	}
	// What the full validator refuses stays refused.
	if err := ValidatePlainExpression("read_text('/etc/passwd')", ExprSelect); err == nil {
		t.Error("blocked function accepted")
	}
}

func TestValidatePlainExpressionLimits(t *testing.T) {
	atLimit := "method" + strings.Repeat(" ", maxPlainExpressionLen-len("method"))
	if len(atLimit) != maxPlainExpressionLen {
		t.Fatalf("expression is %d bytes, want %d", len(atLimit), maxPlainExpressionLen)
	}
	if err := ValidatePlainExpression(atLimit, ExprSelect); err != nil {
		t.Errorf("%d bytes: %v", maxPlainExpressionLen, err)
	}
	if err := ValidatePlainExpression(atLimit+" ", ExprSelect); err == nil {
		t.Errorf("%d bytes: accepted", maxPlainExpressionLen+1)
	}

	items := strings.Repeat("method, ", maxPlainExpressionItems-1) + "method"
	if err := ValidatePlainExpression(items, ExprSelect); err != nil {
		t.Errorf("%d items: %v", maxPlainExpressionItems, err)
	}
	if err := ValidatePlainExpression("method, "+items, ExprSelect); err == nil {
		t.Errorf("%d items: accepted", maxPlainExpressionItems+1)
	}
}
