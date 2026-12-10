// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package node

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync/atomic"
)

// DefaultMaxResultRows is node.max_result_rows when it is not set.
const DefaultMaxResultRows = 1000000

// resultRowLimit is the largest number of rows one query may return, or 0
// for no limit.
//
// The DuckDB driver has the engine build the whole result before it hands
// over the first row, and that result does not count towards memory_limit.
// `SELECT * FROM range(10000000000)` passes the SQL validator; without a
// limit it grew the node until the kernel ended it, over /query and over
// FlightSQL alike. One limit serves the process: a node has one query engine.
var resultRowLimit atomic.Int64

func init() { resultRowLimit.Store(DefaultMaxResultRows) }

// setResultRowLimit applies node.max_result_rows: 0 selects the default and
// a negative value removes the limit.
func setResultRowLimit(configured int) {
	switch {
	case configured == 0:
		resultRowLimit.Store(DefaultMaxResultRows)
	case configured < 0:
		resultRowLimit.Store(0)
	default:
		resultRowLimit.Store(int64(configured))
	}
}

// boundedSQL wraps a SELECT so that the engine stops one row after the limit.
// The extra row is how the reader tells a result that was cut from one that
// fits. Other statements (SHOW, DESCRIBE, PRAGMA, EXPLAIN) list catalog
// entries and are left as they are.
func boundedSQL(query string) string {
	limit := resultRowLimit.Load()
	if limit <= 0 {
		return query
	}
	trimmed := strings.TrimRight(strings.TrimSpace(query), "; \t\r\n")
	head := strings.ToUpper(trimmed)
	if !strings.HasPrefix(head, "SELECT") && !strings.HasPrefix(head, "WITH") {
		return query
	}
	// The line break keeps a trailing line comment from taking the bracket.
	return fmt.Sprintf("SELECT * FROM (%s\n) AS _homer_bounded LIMIT %d", trimmed, limit+1)
}

// resultRowsExceeded returns the error for a result of rows rows when that is
// over the limit, and nil otherwise.
func resultRowsExceeded(rows int) error {
	limit := resultRowLimit.Load()
	if limit <= 0 || int64(rows) <= limit {
		return nil
	}
	return fmt.Errorf("%w: more than %d rows; add a LIMIT or narrow the query (node.max_result_rows)", errResultTooLarge, limit)
}

// queryUserSQL runs SQL that a caller wrote, bounded by the row limit.
func queryUserSQL(ctx context.Context, db *sql.DB, query string) (*sql.Rows, error) {
	return queryContextRetryingStaleParquet(ctx, db, boundedSQL(query))
}
