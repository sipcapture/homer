// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package node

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
	nodeInternalToken = "token-the-coordinator-holds"
	nodeClientToken   = "token-given-to-grafana"
	nodeBigValueSQL   = "SELECT repeat('x', 1000000000)"
	nodeDashboardSQL  = "SELECT method, count(*) FROM homer_lake.main.hep_proto_1_call GROUP BY method"
)

// startAccessFsql runs the FlightSQL server of a node that has no database.
// GetFlightInfo only validates a statement, so it shows what a token may send
// without running anything.
func startAccessFsql(t *testing.T, internal, client, sqlSetting string) *flightsql.Client {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	nodeCfg := &config.NodeConfig{DuckLake: config.DuckLakeConfig{LakeName: "homer_lake"}}
	nodeCfg.FlightServer.AuthToken = internal
	s := newFsqlServer(&Node{config: nodeCfg}, config.FlightSQLServerConfig{
		Enable: true, Host: "127.0.0.1", Port: port, AuthToken: client, SQL: sqlSetting,
	}, "homer_lake")
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)

	c, err := flightsql.NewClient("127.0.0.1:"+strconv.Itoa(port), nil, nil, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func nodeCall(c *flightsql.Client, token, sql string) codes.Code {
	ctx := context.Background()
	if token != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	_, err := c.Execute(ctx, sql)
	return status.Code(err)
}

func TestNodeFlightSQLClientTokenRunsRestrictedSQL(t *testing.T) {
	c := startAccessFsql(t, nodeInternalToken, nodeClientToken, "restricted")
	cases := []struct {
		name, token, sql string
		want             codes.Code
	}{
		{"client token, dashboard query", nodeClientToken, nodeDashboardSQL, codes.OK},
		{"client token, large value", nodeClientToken, nodeBigValueSQL, codes.InvalidArgument},
		{"client token, SHOW", nodeClientToken, "SHOW TABLES", codes.InvalidArgument},
		{"coordinator token, large value", nodeInternalToken, nodeBigValueSQL, codes.OK},
		{"coordinator token, blocked function", nodeInternalToken, "SELECT * FROM read_text('/etc/passwd')", codes.InvalidArgument},
		{"unknown token", "something-else", nodeDashboardSQL, codes.Unauthenticated},
		{"no token", "", nodeDashboardSQL, codes.Unauthenticated},
	}
	for _, tc := range cases {
		if got := nodeCall(c, tc.token, tc.sql); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

// An empty or misspelled flightsql_server.sql is not "full".
func TestNodeFlightSQLRestrictedIsTheDefault(t *testing.T) {
	for _, setting := range []string{"", "restricted", "ful", "true"} {
		c := startAccessFsql(t, nodeInternalToken, nodeClientToken, setting)
		if got := nodeCall(c, nodeClientToken, nodeBigValueSQL); got != codes.InvalidArgument {
			t.Errorf("sql=%q: client token, large value: got %s, want InvalidArgument", setting, got)
		}
	}
	c := startAccessFsql(t, nodeInternalToken, nodeClientToken, " Full ")
	if got := nodeCall(c, nodeClientToken, nodeBigValueSQL); got != codes.OK {
		t.Errorf("sql=full: client token, large value: got %s, want OK", got)
	}
}

// One token for both is the token the coordinator holds: full SQL, as before.
// So is a node whose flightsql_server.auth_token is the only token set.
func TestNodeFlightSQLOneTokenKeepsFullSQL(t *testing.T) {
	c := startAccessFsql(t, nodeInternalToken, nodeInternalToken, "restricted")
	if got := nodeCall(c, nodeInternalToken, nodeBigValueSQL); got != codes.OK {
		t.Errorf("same token: got %s, want OK", got)
	}
	if got := nodeCall(c, "something-else", nodeDashboardSQL); got != codes.Unauthenticated {
		t.Errorf("same token, unknown token: got %s, want Unauthenticated", got)
	}
}

// The ticket of a statement is not signed. The client token must not run a
// statement that only the coordinator token may send by replaying its ticket.
func TestNodeFlightSQLChecksTheTicketForTheCaller(t *testing.T) {
	c := startAccessFsql(t, nodeInternalToken, nodeClientToken, "restricted")
	info, err := c.Execute(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+nodeInternalToken), nodeBigValueSQL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+nodeClientToken)
	reader, err := c.DoGet(ctx, info.Endpoint[0].Ticket)
	if err == nil {
		for reader.Next() {
		}
		err = reader.Err()
		reader.Release()
	}
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Errorf("ticket of the coordinator with the client token: got %s (%v), want InvalidArgument", got, err)
	}
}
