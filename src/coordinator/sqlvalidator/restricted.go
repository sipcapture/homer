// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlvalidator

import (
	"fmt"
	"strings"
)

// restrictedFunctions are the functions restricted SQL may call. The list is
// what a dashboard needs to filter, group and aggregate rows. No function in
// it returns a value much larger than its arguments, and none reads anything
// but its arguments.
var restrictedFunctions = map[string]bool{
	// aggregates
	"COUNT": true, "COUNT_IF": true, "SUM": true, "AVG": true, "MIN": true, "MAX": true,
	"ANY_VALUE": true, "FIRST": true, "LAST": true, "ARG_MIN": true, "ARG_MAX": true,
	"MEDIAN": true, "MODE": true, "QUANTILE": true, "QUANTILE_CONT": true, "QUANTILE_DISC": true,
	"APPROX_QUANTILE": true, "APPROX_COUNT_DISTINCT": true,
	"STDDEV": true, "STDDEV_SAMP": true, "STDDEV_POP": true, "VARIANCE": true, "VAR_SAMP": true, "VAR_POP": true,
	"BOOL_AND": true, "BOOL_OR": true,
	// window
	"ROW_NUMBER": true, "RANK": true, "DENSE_RANK": true, "NTILE": true,
	"LAG": true, "LEAD": true, "FIRST_VALUE": true, "LAST_VALUE": true,
	// numbers
	"ROUND": true, "FLOOR": true, "CEIL": true, "CEILING": true, "ABS": true, "SIGN": true,
	"SQRT": true, "LN": true, "LOG": true, "LOG2": true, "LOG10": true, "EXP": true, "POWER": true, "POW": true,
	"MOD": true, "GREATEST": true, "LEAST": true,
	// conditions and conversion
	"COALESCE": true, "NULLIF": true, "IFNULL": true, "IF": true,
	"CAST": true, "TRY_CAST": true, "TYPEOF": true,
	// text: the result is never longer than the argument
	"LOWER": true, "UPPER": true, "TRIM": true, "LTRIM": true, "RTRIM": true,
	"LENGTH": true, "STRLEN": true, "SUBSTR": true, "SUBSTRING": true, "LEFT": true, "RIGHT": true,
	"SPLIT_PART": true, "STRPOS": true, "INSTR": true, "POSITION": true,
	"CONTAINS": true, "STARTS_WITH": true, "ENDS_WITH": true, "PREFIX": true, "SUFFIX": true,
	"REGEXP_MATCHES": true, "REGEXP_FULL_MATCH": true, "REGEXP_EXTRACT": true,
	// time
	"NOW": true, "CURRENT_TIMESTAMP": true, "CURRENT_DATE": true, "TODAY": true,
	"DATE_TRUNC": true, "DATETRUNC": true, "TIME_BUCKET": true, "DATE_PART": true, "DATEPART": true, "EXTRACT": true,
	"DATE_DIFF": true, "DATEDIFF": true, "DATE_ADD": true, "DATE_SUB": true, "AGE": true,
	"EPOCH": true, "EPOCH_MS": true, "EPOCH_US": true, "EPOCH_NS": true,
	"TO_TIMESTAMP": true, "MAKE_TIMESTAMP": true, "MAKE_DATE": true,
	"STRFTIME": true, "STRPTIME": true, "TIMEZONE": true,
	"YEAR": true, "MONTH": true, "DAY": true, "HOUR": true, "MINUTE": true, "SECOND": true, "DAYOFWEEK": true,
	// JSON: the result is a part of the argument
	"JSON_EXTRACT": true, "JSON_EXTRACT_STRING": true, "JSON_VALID": true, "JSON_TYPE": true,
	"JSON_ARRAY_LENGTH": true, "JSON_EXISTS": true,
}

// restrictedKeywords may stand before a bracket without being a call.
var restrictedKeywords = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "HAVING": true, "ON": true, "USING": true,
	"JOIN": true, "AND": true, "OR": true, "NOT": true, "IN": true, "EXISTS": true, "ANY": true, "ALL": true,
	"AS": true, "BY": true, "CASE": true, "WHEN": true, "THEN": true, "ELSE": true,
	"DISTINCT": true, "FILTER": true, "OVER": true, "PARTITION": true, "IS": true,
	"LIKE": true, "ILIKE": true, "BETWEEN": true, "UNION": true, "EXCEPT": true, "INTERSECT": true,
	"LIMIT": true, "OFFSET": true, "ASC": true, "DESC": true, "INTERVAL": true, "LATERAL": true,
	"VARCHAR": true, "DECIMAL": true, "NUMERIC": true, "TIMESTAMP": true,
}

// ValidateRestrictedSQL is ValidateRawSQL for a caller that is not an
// administrator.
//
// ValidateRawSQL is a list of things to refuse. It cannot name every function
// that builds a large value: repeat, lpad, a list from range, string
// aggregates. The engine builds the whole result before the first row leaves
// it, outside its memory limit, so one such value takes its size in memory of
// the node. Restricted SQL turns the rule around for function calls: a
// statement is a SELECT, and it calls only the functions of
// restrictedFunctions. It also holds no "||", because a concatenation in
// nested subqueries doubles a value at each level, and no recursive CTE, which
// does the same in a loop.
func ValidateRestrictedSQL(sql string) error {
	if err := ValidateRawSQL(sql); err != nil {
		return err
	}
	tokens := tokenize(sql)
	if len(tokens) == 0 {
		return fmt.Errorf("empty query")
	}
	if tokens[0].kind != tkIdent || (tokens[0].upper != "SELECT" && tokens[0].upper != "WITH") {
		return fmt.Errorf("restricted SQL must start with SELECT or WITH (got %q)", tokens[0].value)
	}
	for i, tok := range tokens {
		next := token{}
		if i+1 < len(tokens) {
			next = tokens[i+1]
		}
		switch tok.kind {
		case tkIdent:
			if isQuotedIdent(tok) {
				// "repeat"('x', 9) is a call too.
				if next.kind == tkLParen {
					return fmt.Errorf("restricted SQL: function %s is not available", tok.value)
				}
				continue
			}
			if tok.upper == "RECURSIVE" {
				return fmt.Errorf("restricted SQL: recursive queries are not available")
			}
			if next.kind == tkLParen && !restrictedFunctions[tok.upper] && !restrictedKeywords[tok.upper] {
				return fmt.Errorf("restricted SQL: function %q is not available", tok.value)
			}
		case tkOp:
			if strings.Contains(tok.value, "||") || (tok.value == "|" && next.kind == tkOp && next.value == "|" && next.pos == tok.pos+1) {
				return fmt.Errorf("restricted SQL: the || operator is not available")
			}
		}
	}
	return nil
}

// RestrictedFunctionNames returns the functions restricted SQL may call, in
// upper case. Tests compare the list with the functions of the engine.
func RestrictedFunctionNames() []string {
	names := make([]string, 0, len(restrictedFunctions))
	for name := range restrictedFunctions {
		names = append(names, name)
	}
	return names
}
