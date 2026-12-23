// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/sipcapture/homer-core/src/coordinator/services"
)

// rawSQLRequests are the requests that carry SQL of the caller.
func rawSQLRequests(search *SearchHandler, stats *StatisticsHandler) map[string]struct {
	target, body string
	handler      func(echo.Context) error
} {
	return map[string]struct {
		target, body string
		handler      func(echo.Context) error
	}{
		"POST /api/v4/query": {
			"/api/v4/query", `{"sql":"SELECT repeat('x', 1000000000)"}`, search.V4RawQuery,
		},
		"POST /api/v3/search/call/data (sql)": {
			"/api/v3/search/call/data", `{"sql":"SELECT repeat('x', 1000000000)"}`, search.SearchCalls,
		},
		"POST /api/v4/statistics/query": {
			"/api/v4/statistics/query", `{"param":{"query":[{"rawquery":"SELECT repeat('x', 1000000000)"}]}}`, stats.V4StatisticsQuery,
		},
	}
}

func TestRawSQLIsForAdministrators(t *testing.T) {
	flight := services.NewFlightService(nil, 0, false)
	search := NewSearchHandler(flight, nil, nil, nil, nil, 0, nil, "", 0)
	stats := NewStatisticsHandler(flight)
	user, admin := false, true

	for name, r := range rawSQLRequests(search, stats) {
		if rec := callJSON(t, http.MethodPost, r.target, r.body, &user, r.handler, "", ""); rec.Code != http.StatusForbidden {
			t.Errorf("%s as a user: got %d, want 403: %s", name, rec.Code, rec.Body.String())
		}
		if rec := callJSON(t, http.MethodPost, r.target, r.body, nil, r.handler, "", ""); rec.Code != http.StatusForbidden {
			t.Errorf("%s without a session: got %d, want 403", name, rec.Code)
		}
		// No node is configured, so the query of an administrator fails later.
		if rec := callJSON(t, http.MethodPost, r.target, r.body, &admin, r.handler, "", ""); rec.Code == http.StatusForbidden {
			t.Errorf("%s as an administrator: refused: %s", name, rec.Body.String())
		}
	}

	// A misspelled setting does not open raw SQL.
	for _, setting := range []string{"", "admin", "everyone", "true"} {
		search.SetRawSQLAccess(setting)
		stats.SetRawSQLAccess(setting)
		for name, r := range rawSQLRequests(search, stats) {
			if rec := callJSON(t, http.MethodPost, r.target, r.body, &user, r.handler, "", ""); rec.Code != http.StatusForbidden {
				t.Errorf("raw_sql=%q, %s as a user: got %d, want 403", setting, name, rec.Code)
			}
		}
	}

	search.SetRawSQLAccess("all")
	stats.SetRawSQLAccess(" All ")
	for name, r := range rawSQLRequests(search, stats) {
		if rec := callJSON(t, http.MethodPost, r.target, r.body, &user, r.handler, "", ""); rec.Code == http.StatusForbidden {
			t.Errorf("raw_sql=all, %s as a user: refused", name)
		}
	}
}

// SQL the model writes follows the text of the caller. A user without raw SQL
// rights must not reach the model in SQL mode.
func TestMCPDoesNotWriteSQLForAUser(t *testing.T) {
	var calls atomic.Int64
	h, closeLLM := newLLMTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeChatCompletion(w, `{"sql":"SELECT repeat('x', 1000000000)"}`)
	}, "")
	defer closeLLM()
	user, admin := false, true

	body := `{"query_text":"select everything as sql","mode":"sql","parser":"llm"}`
	rec := callJSON(t, http.MethodPost, "/api/v4/mcp/query", body, &user, h.V4MCPQuery, "", "")
	if rec.Code != http.StatusForbidden {
		t.Errorf("parser=llm as a user: got %d, want 403: %s", rec.Code, rec.Body.String())
	}
	// parser=auto falls back to the query the rules build.
	body = `{"query_text":"select everything as sql","mode":"sql"}`
	rec = callJSON(t, http.MethodPost, "/api/v4/mcp/query", body, &user, h.V4MCPQuery, "", "")
	if rec.Code == http.StatusForbidden {
		t.Errorf("parser=auto as a user: refused: %s", rec.Body.String())
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("the model was asked for SQL %d times for a user", n)
	}

	callJSON(t, http.MethodPost, "/api/v4/mcp/query", body, &admin, h.V4MCPQuery, "", "")
	if calls.Load() == 0 {
		t.Fatal("the model was not asked for SQL for an administrator")
	}
}

// The select, group_by and order_by of a search take any function the block
// list does not name. For a user they take a short list instead.
func TestSearchExpressionsOfAUserTakeAShortFunctionList(t *testing.T) {
	builders := map[string]func(*SearchObjectV4) (string, error){
		"hep": func(r *SearchObjectV4) (string, error) { return buildSearchSQLV4("homer_lake", r, nil) },
		"otlp": func(r *SearchObjectV4) (string, error) {
			return buildOTLPSearchSQLV4("homer_lake.main.otlp_logs", 200, r, searchSQLOpts{})
		},
		"lineproto": func(r *SearchObjectV4) (string, error) {
			return buildLPSearchSQLV4("homer_lake.main.lp_test", r, searchSQLOpts{})
		},
	}
	fields := map[string]func(*SearchObjectV4, string){
		"select":   func(r *SearchObjectV4, v string) { r.Param.Select = v },
		"group_by": func(r *SearchObjectV4, v string) { r.Param.GroupBy = v },
		"order_by": func(r *SearchObjectV4, v string) { r.Param.OrderBy = v },
	}
	for bname, build := range builders {
		for fname, set := range fields {
			for _, expr := range []string{
				"repeat('x', 1000000000)",
				"payload || payload",
				`payload->'$[*]'`,
				`payload->>'$..*'`,
				`payload->substr('x$[*]', 2)`,
			} {
				req := &SearchObjectV4{}
				req.Filter.ProtoType = 1
				req.Filter.EventType = "call"
				set(req, expr)
				if sql, err := build(req); err == nil {
					t.Errorf("%s %s as a user: %q accepted: %s", bname, fname, expr, sql)
				}
				req.rawSQL = true
				if _, err := build(req); err != nil {
					t.Errorf("%s %s with raw SQL rights: %q: %v", bname, fname, expr, err)
				}
			}
		}

		// What the dashboards send keeps working for a user.
		req := &SearchObjectV4{}
		req.Filter.ProtoType = 1
		req.Filter.EventType = "call"
		req.Param.Select = "date_trunc('minute', timestamp) AS t, count(*) AS n"
		req.Param.GroupBy = "date_trunc('minute', timestamp)"
		req.Param.OrderBy = "count(*) DESC"
		if _, err := build(req); err != nil {
			t.Errorf("%s: aggregate search of a user: %v", bname, err)
		}
	}
}

// TestEveryRawSQLEntryChecksTheCaller lists the functions of this package that
// validate raw SQL. A new one fails the test until it is added here, which is
// the moment to decide who may call it.
func TestEveryRawSQLEntryChecksTheCaller(t *testing.T) {
	want := []string{
		"V4RawQuery",           // POST /api/v4/query
		"V4StatisticsQuery",    // POST /api/v4/statistics/query
		"buildSimpleSearchSQL", // sql field of the v1/v3 search
		"runMCPAsSQL",          // POST /api/v4/mcp/query in SQL mode
	}

	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				validates, checks := false, false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.SelectorExpr:
						if x.Sel.Name == "ValidateRawSQL" {
							validates = true
						}
						if x.Sel.Name == "rawSQL" {
							checks = true
						}
					case *ast.Ident:
						if x.Name == "rawSQLAllowed" || x.Name == "mayUseLLMSQL" {
							checks = true
						}
					}
					return true
				})
				if !validates {
					continue
				}
				got = append(got, fn.Name.Name)
				if !checks {
					t.Errorf("%s validates raw SQL and does not check who the caller is", fn.Name.Name)
				}
			}
		}
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("functions that validate raw SQL:\n got %v\nwant %v", got, want)
	}
}
