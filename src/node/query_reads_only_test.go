// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package node

import (
	"net/http"
	"testing"

	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/sqlvalidator"
)

// /query no longer passes a statement to Exec. That is safe as long as each
// statement the validator accepts is one the handler runs as a query.
func TestEveryAcceptedStatementIsAQuery(t *testing.T) {
	accepted := []string{
		"SELECT 1",
		"  select 1",
		"\n\tWith x AS (SELECT 1 AS a) SELECT a FROM x",
		"SHOW TABLES",
		"show databases",
		"DESCRIBE SELECT 1",
		"EXPLAIN SELECT 1",
		"PRAGMA table_info('t')",
		"PRAGMA version",
	}
	for _, sql := range accepted {
		if err := sqlvalidator.ValidateRawSQL(sql); err != nil {
			t.Logf("%q is refused by the validator: %v", sql, err)
			continue
		}
		if !shouldUseSQLQuery(sql) {
			t.Errorf("%q passes the validator and is not run as a query", sql)
		}
	}

	// Statements that return no rows. The validator refuses them today; if it
	// ever does not, the handler must not run them.
	for _, sql := range []string{
		"INSERT INTO t VALUES (1)",
		"UPDATE t SET a = 1",
		"DELETE FROM t",
		"CREATE TABLE t (a INT)",
		"DROP TABLE t",
		"ATTACH 'x.db' AS x",
		"COPY t TO 'x.csv'",
		"SET memory_limit = '100GB'",
		"CALL ducklake_merge_adjacent_files('lake')",
		"CHECKPOINT",
	} {
		if shouldUseSQLQuery(sql) {
			t.Errorf("%q is taken for a query", sql)
		}
	}
}

// SHOW, DESCRIBE and EXPLAIN pass the validator and are refused further on
// ("only SELECT/CTE queries are allowed"); that was so before this change.
func TestQueryStillRunsSelectAndWith(t *testing.T) {
	n, _ := sqliteLakeNode(t, config.S3Config{})
	for _, sql := range []string{
		"SELECT 1 AS a",
		"WITH x AS (SELECT 1 AS a) SELECT a FROM x",
	} {
		status, resp := rawQuery(t, n, sql)
		if status != http.StatusOK || !resp.Success {
			t.Errorf("%q: status %d, error %q", sql, status, resp.Error)
		}
	}
}
