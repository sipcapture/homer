// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlvalidator

import "testing"

func TestValidateRestrictedSQL(t *testing.T) {
	accepted := []string{
		"SELECT * FROM homer_lake.main.hep_proto_1_call LIMIT 10",
		"SELECT method, count(*) AS n FROM homer_lake.main.hep_proto_1_call GROUP BY method ORDER BY n DESC",
		"SELECT date_trunc('minute', timestamp) AS time, count(*) FROM homer_lake.main.hep_proto_1_call WHERE timestamp >= to_timestamp(1700000000) AND timestamp < now() GROUP BY 1 ORDER BY 1",
		"SELECT time_bucket(INTERVAL '5 minutes', timestamp) AS t, avg(CAST(json_extract_string(data_extra, '$.mos') AS DOUBLE)) FROM homer_lake.main.hep_proto_35_default GROUP BY t",
		"WITH calls AS (SELECT session_id, min(timestamp) AS started FROM homer_lake.main.hep_proto_1_call GROUP BY session_id) SELECT count(*) FROM calls WHERE started > now() - INTERVAL '1 hour'",
		"SELECT a.method, b.n FROM homer_lake.main.hep_proto_1_call a JOIN (SELECT method, count(*) AS n FROM homer_lake.main.hep_proto_1_call GROUP BY method) b ON (a.method = b.method)",
		"SELECT count(*) FILTER (WHERE method = 'INVITE'), count(DISTINCT session_id) FROM homer_lake.main.hep_proto_1_call",
		"SELECT method FROM homer_lake.main.hep_proto_1_call WHERE method IN ('INVITE', 'BYE') AND NOT (response_code = '200' OR response_code LIKE '18%')",
		"SELECT session_id, row_number() OVER (PARTITION BY session_id ORDER BY timestamp) FROM homer_lake.main.hep_proto_1_call",
		"SELECT CASE WHEN length(payload) > 1000 THEN 'big' ELSE 'small' END, quantile_cont(length(payload), 0.95) FROM homer_lake.main.hep_proto_1_call GROUP BY 1",
		"SELECT extract(epoch FROM timestamp)::BIGINT, CAST(response_code AS DECIMAL(5, 0)) FROM homer_lake.main.hep_proto_1_call",
		"SELECT 1 UNION ALL (SELECT 2)",
		"select lower(user_agent) from homer_lake.main.hep_proto_1_call where method in (select method from homer_lake.main.hep_proto_1_call)",
	}
	for _, sql := range accepted {
		if err := ValidateRestrictedSQL(sql); err != nil {
			t.Errorf("%s\n\t%v", sql, err)
		}
	}

	refused := []string{
		// one large value
		"SELECT repeat('x', 1000000000)",
		"SELECT lpad('x', 1000000000, 'y')",
		"SELECT rpad('x', 1000000000, 'y')",
		"SELECT range(1000000000)",
		"SELECT generate_series(1, 1000000000)",
		"SELECT list_resize([1], 1000000000)",
		"SELECT string_agg(payload, ',') FROM homer_lake.main.hep_proto_1_call",
		"SELECT list(payload) FROM homer_lake.main.hep_proto_1_call",
		"SELECT array_agg(payload) FROM homer_lake.main.hep_proto_1_call",
		"SELECT histogram(session_id) FROM homer_lake.main.hep_proto_1_call",
		"SELECT format('{:>1000000000}', 'x')",
		"SELECT printf('%1000000000d', 1)",
		"SELECT replace(payload, 'a', 'aaaaaaaaaaaaaaaa') FROM homer_lake.main.hep_proto_1_call",
		"SELECT concat(payload, payload) FROM homer_lake.main.hep_proto_1_call",
		// a value doubled per level, and in a loop
		"SELECT s || s FROM (SELECT s || s AS s FROM (SELECT 'x' AS s))",
		"WITH RECURSIVE t(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM t) SELECT * FROM t",
		"WITH recursive t AS (SELECT 'x' AS s UNION ALL SELECT s FROM t) SELECT * FROM t",
		// other ways to write a call
		`SELECT "repeat"('x', 1000000000)`,
		"SELECT main.repeat('x', 1000000000)",
		"SELECT 'x'.repeat(1000000000)",
		"SELECT * FROM range(1000000000)",
		"SELECT * FROM generate_series(1, 1000000000) AS g(n)",
		"SELECT list_transform([1, 2], x -> repeat('x', 1000000000))",
		// not a SELECT
		"SHOW TABLES",
		"DESCRIBE SELECT 1",
		"EXPLAIN ANALYZE SELECT 1",
		"PRAGMA version",
		// what the full validator refuses stays refused
		"SELECT * FROM read_text('/etc/passwd')",
		"SELECT path FROM duckdb_databases",
		"SELECT 1; SELECT 2",
	}
	for _, sql := range refused {
		if err := ValidateRestrictedSQL(sql); err == nil {
			t.Errorf("accepted: %s", sql)
		}
	}
}

// Each restricted function exists under that name, so the list cannot hold a
// misspelling that a later engine version turns into something else.
func TestRestrictedFunctionsAreKeywordsOrNames(t *testing.T) {
	for name := range restrictedFunctions {
		if restrictedKeywords[name] {
			t.Errorf("%s is in both lists", name)
		}
		if blockedFunctions[name] {
			t.Errorf("%s is a blocked function", name)
		}
	}
}
