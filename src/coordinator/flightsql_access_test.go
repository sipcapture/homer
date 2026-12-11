// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package coordinator

import (
	"context"
	"net"
	"strconv"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/flight/flightsql"
	"github.com/sipcapture/homer-core/src/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	testSharedToken = "shared-token-of-the-proxy"
	testAdminToken  = "api-token-of-an-administrator"
	testUserToken   = "api-token-of-a-user"
	bigValueSQL     = "SELECT repeat('x', 1000000000)"
	dashboardSQL    = "SELECT method, count(*) FROM homer_lake.main.hep_proto_1_call GROUP BY method"
)

// startAccessProxy runs a proxy without nodes. A statement that passes the
// checks gets its flight info; fetching it then fails with Unavailable.
func startAccessProxy(t *testing.T, sharedToken string, everyone bool) *flightsql.Client {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	proxy, err := newFlightSQLProxy(config.FlightSQLServerConfig{
		Enable: true, Host: "127.0.0.1", Port: port, AuthToken: sharedToken,
	}, nil, "homer_lake")
	if err != nil {
		t.Fatal(err)
	}
	proxy.SetAccess(everyone, func(_ context.Context, raw string) (bool, bool) {
		switch raw {
		case testAdminToken:
			return true, true
		case testUserToken:
			return false, true
		}
		return false, false
	})
	if err := proxy.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Stop)

	client, err := flightsql.NewClient("127.0.0.1:"+strconv.Itoa(port), nil, nil, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func withToken(token string) context.Context {
	if token == "" {
		return context.Background()
	}
	return metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+token)
}

func TestFlightSQLProxySharedTokenRunsRestrictedSQL(t *testing.T) {
	client := startAccessProxy(t, testSharedToken, false)

	cases := []struct {
		name, token, sql string
		want             codes.Code
	}{
		{"shared token, dashboard query", testSharedToken, dashboardSQL, codes.OK},
		{"shared token, large value", testSharedToken, bigValueSQL, codes.InvalidArgument},
		{"shared token, SHOW", testSharedToken, "SHOW TABLES", codes.InvalidArgument},
		{"user API token, dashboard query", testUserToken, dashboardSQL, codes.OK},
		{"user API token, large value", testUserToken, bigValueSQL, codes.InvalidArgument},
		{"administrator API token, large value", testAdminToken, bigValueSQL, codes.OK},
		{"administrator API token, SHOW", testAdminToken, "SHOW TABLES", codes.OK},
		{"administrator API token, blocked function", testAdminToken, "SELECT * FROM read_text('/etc/passwd')", codes.InvalidArgument},
		{"unknown token", "something-else", dashboardSQL, codes.Unauthenticated},
		{"no token", "", dashboardSQL, codes.Unauthenticated},
	}
	for _, tc := range cases {
		_, err := client.Execute(withToken(tc.token), tc.sql)
		if got := status.Code(err); got != tc.want {
			t.Errorf("%s: got %s (%v), want %s", tc.name, got, err, tc.want)
		}
	}
}

// The ticket of a statement is not secret and not signed. A client must not
// get an administrator's statement run by sending its ticket with the shared
// token.
func TestFlightSQLProxyChecksTheTicketForTheCaller(t *testing.T) {
	client := startAccessProxy(t, testSharedToken, false)

	info, err := client.Execute(withToken(testAdminToken), bigValueSQL)
	if err != nil {
		t.Fatal(err)
	}
	ticket := info.Endpoint[0].Ticket

	fetch := func(token string) codes.Code {
		reader, err := client.DoGet(withToken(token), ticket)
		if err == nil {
			defer reader.Release()
			for reader.Next() {
			}
			err = reader.Err()
		}
		return status.Code(err)
	}
	if got := fetch(testSharedToken); got != codes.InvalidArgument {
		t.Errorf("ticket of an administrator with the shared token: got %s, want InvalidArgument", got)
	}
	if got := fetch(""); got != codes.Unauthenticated {
		t.Errorf("ticket without a token: got %s, want Unauthenticated", got)
	}
	// With the administrator's token the statement passes and stops at the
	// missing nodes.
	if got := fetch(testAdminToken); got != codes.Unavailable {
		t.Errorf("ticket with the administrator's token: got %s, want Unavailable", got)
	}
}

func TestFlightSQLProxyRawSQLAllKeepsFullSQL(t *testing.T) {
	client := startAccessProxy(t, testSharedToken, true)
	for _, token := range []string{testSharedToken, testUserToken, testAdminToken} {
		if _, err := client.Execute(withToken(token), bigValueSQL); err != nil {
			t.Errorf("raw_sql=all, %s: %v", token, err)
		}
	}
	if _, err := client.Execute(withToken("something-else"), dashboardSQL); status.Code(err) != codes.Unauthenticated {
		t.Errorf("raw_sql=all, unknown token: %v", err)
	}
}

// A proxy without a shared token was open before; it stays open, for
// restricted SQL.
func TestFlightSQLProxyWithoutASharedTokenIsRestricted(t *testing.T) {
	client := startAccessProxy(t, "", false)
	if _, err := client.Execute(withToken(""), dashboardSQL); err != nil {
		t.Errorf("dashboard query: %v", err)
	}
	if _, err := client.Execute(withToken(""), bigValueSQL); status.Code(err) != codes.InvalidArgument {
		t.Errorf("large value: got %v, want InvalidArgument", err)
	}
	if _, err := client.Execute(withToken(testAdminToken), bigValueSQL); err != nil {
		t.Errorf("administrator API token: %v", err)
	}
}

// The catalog calls a Grafana data source makes still work with the shared
// token.
func TestFlightSQLProxyCatalogCallsWorkWithTheSharedToken(t *testing.T) {
	client := startAccessProxy(t, testSharedToken, false)
	ctx := withToken(testSharedToken)
	if _, err := client.GetCatalogs(ctx); err != nil {
		t.Errorf("GetCatalogs: %v", err)
	}
	if _, err := client.GetDBSchemas(ctx, &flightsql.GetDBSchemasOpts{}); err != nil {
		t.Errorf("GetDBSchemas: %v", err)
	}
	if _, err := client.GetTables(ctx, &flightsql.GetTablesOpts{}); err != nil {
		t.Errorf("GetTables: %v", err)
	}
}
