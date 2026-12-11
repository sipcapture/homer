// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/sipcapture/homer-core/src/coordinator/sqlvalidator"
)

// rawSQLAccess is coordinator.raw_sql: who may send SQL of their own.
//
// The SQL validator is a list of things to refuse, and every gap found in it
// was open to each account that could log in: reading credentials of the
// engine, the catalog database, or simply a query that takes all memory of a
// node. With the default, such a gap is open to administrators only.
type rawSQLAccess struct {
	everyone bool
}

// newRawSQLAccess reads the setting. Only "all" opens raw SQL to every
// account; anything else, a misspelling included, keeps it to administrators.
func newRawSQLAccess(setting string) rawSQLAccess {
	return rawSQLAccess{everyone: strings.EqualFold(strings.TrimSpace(setting), "all")}
}

// allowed reports whether the caller may send raw SQL.
func (a rawSQLAccess) allowed(c echo.Context) bool {
	return a.everyone || isAdmin(c)
}

// SetRawSQLAccess applies coordinator.raw_sql ("admin" or "all").
func (h *AuthHandler) SetRawSQLAccess(setting string) {
	h.rawSQL = newRawSQLAccess(setting)
}

const rawSQLForbidden = "Raw SQL is available to administrators only (coordinator.raw_sql)"

// refuse answers 403 when the caller may not send raw SQL, and reports
// whether it did.
func (a rawSQLAccess) refuse(c echo.Context) (bool, error) {
	if a.allowed(c) {
		return false, nil
	}
	return true, writeError(c, http.StatusForbidden, "Forbidden", rawSQLForbidden)
}

// validateSearchExpression checks a select, group_by or order_by of a search.
// A request that was not marked as coming from a caller with raw SQL rights
// gets the short list of functions.
func validateSearchExpression(req *SearchObjectV4, expr string, kind sqlvalidator.ExprType) error {
	if req != nil && req.rawSQL {
		return sqlvalidator.ValidateExpression(expr, kind)
	}
	return sqlvalidator.ValidatePlainExpression(expr, kind)
}
