// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/flight"
	"github.com/apache/arrow-go/v18/arrow/flight/flightsql"
	"github.com/apache/arrow-go/v18/arrow/flight/flightsql/schema_ref"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/sqlvalidator"
	"github.com/sipcapture/homer-core/src/fsqltls"
	logger "github.com/sipcapture/homer-core/src/utils/logging"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// flightSQLProxy is an Arrow FlightSQL gRPC server on the coordinator that
// proxies SQL to node flightsql_port endpoints (Grafana single entrypoint).
type flightSQLProxy struct {
	flightsql.BaseServer

	cfg        config.FlightSQLServerConfig
	nodes      []config.NodeEndpoint
	nodeCreds  map[string]credentials.TransportCredentials
	lakeName   string
	grpcServer *grpc.Server
	listener   net.Listener
	mu         sync.RWMutex
	running    bool

	// rawSQLEveryone and apiTokens are set by SetAccess; see flightsql_access.go.
	rawSQLEveryone bool
	apiTokens      apiTokenLookup
}

type flightSQLProxyTicket struct {
	Query string `json:"q"`
}

func newFlightSQLProxy(cfg config.FlightSQLServerConfig, nodes []config.NodeEndpoint, lakeName string) (*flightSQLProxy, error) {
	if lakeName == "" {
		lakeName = "homer_lake"
	}
	nodeCreds := make(map[string]credentials.TransportCredentials)
	for _, n := range nodes {
		if !n.FlightSQLTLS {
			continue
		}
		creds, err := fsqltls.ClientCredentials(n.FlightSQLCACert, n.FlightSQLServerName)
		if err != nil {
			return nil, fmt.Errorf("FlightSQL node %s: %w", n.Name, err)
		}
		nodeCreds[flightSQLAddr(n)] = creds
	}
	p := &flightSQLProxy{cfg: cfg, nodes: nodes, nodeCreds: nodeCreds, lakeName: lakeName}
	p.RegisterSqlInfo(flightsql.SqlInfoFlightSqlServerName, "homer-core-coordinator")
	p.RegisterSqlInfo(flightsql.SqlInfoFlightSqlServerVersion, "1.0")
	p.RegisterSqlInfo(flightsql.SqlInfoFlightSqlServerArrowVersion, "1.3")
	p.RegisterSqlInfo(flightsql.SqlInfoFlightSqlServerReadOnly, true)
	return p, nil
}

func flightSQLAddr(n config.NodeEndpoint) string {
	return fmt.Sprintf("%s:%d", n.Host, n.FlightSQLPort)
}

func (p *flightSQLProxy) GetFlightInfoCatalogs(_ context.Context, desc *flight.FlightDescriptor) (*flight.FlightInfo, error) {
	return &flight.FlightInfo{
		Endpoint:         []*flight.FlightEndpoint{{Ticket: &flight.Ticket{Ticket: desc.Cmd}}},
		FlightDescriptor: desc,
		TotalRecords:     -1,
		TotalBytes:       -1,
		Schema:           flight.SerializeSchema(schema_ref.Catalogs, memory.DefaultAllocator),
	}, nil
}

func (p *flightSQLProxy) DoGetCatalogs(context.Context) (*arrow.Schema, <-chan flight.StreamChunk, error) {
	schema := schema_ref.Catalogs
	bldr := array.NewStringBuilder(memory.DefaultAllocator)
	defer bldr.Release()
	bldr.Append(p.lakeName)
	arr := bldr.NewArray()
	defer arr.Release()
	batch := array.NewRecord(schema, []arrow.Array{arr}, 1)
	ch := make(chan flight.StreamChunk, 1)
	ch <- flight.StreamChunk{Data: batch}
	close(ch)
	return schema, ch, nil
}

func (p *flightSQLProxy) GetFlightInfoSchemas(_ context.Context, _ flightsql.GetDBSchemas, desc *flight.FlightDescriptor) (*flight.FlightInfo, error) {
	return &flight.FlightInfo{
		Endpoint:         []*flight.FlightEndpoint{{Ticket: &flight.Ticket{Ticket: desc.Cmd}}},
		FlightDescriptor: desc,
		TotalRecords:     -1,
		TotalBytes:       -1,
		Schema:           flight.SerializeSchema(schema_ref.DBSchemas, memory.DefaultAllocator),
	}, nil
}

func (p *flightSQLProxy) DoGetDBSchemas(_ context.Context, cmd flightsql.GetDBSchemas) (*arrow.Schema, <-chan flight.StreamChunk, error) {
	schema := schema_ref.DBSchemas
	ch := make(chan flight.StreamChunk, 1)
	if pat := cmd.GetDBSchemaFilterPattern(); pat != nil && *pat != "" && *pat != "%" && *pat != "main" {
		close(ch)
		return schema, ch, nil
	}
	cb := array.NewStringBuilder(memory.DefaultAllocator)
	sb := array.NewStringBuilder(memory.DefaultAllocator)
	cb.Append(p.lakeName)
	sb.Append("main")
	ca, sa := cb.NewArray(), sb.NewArray()
	cb.Release()
	sb.Release()
	batch := array.NewRecord(schema, []arrow.Array{ca, sa}, 1)
	ca.Release()
	sa.Release()
	ch <- flight.StreamChunk{Data: batch}
	close(ch)
	return schema, ch, nil
}

func (p *flightSQLProxy) GetFlightInfoStatement(
	ctx context.Context, cmd flightsql.StatementQuery, desc *flight.FlightDescriptor,
) (*flight.FlightInfo, error) {
	query := cmd.GetQuery()
	if query == "" {
		return nil, status.Error(codes.InvalidArgument, "empty SQL query")
	}
	if err := validateStatement(ctx, query); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "SQL validation failed: %v", err)
	}
	ticketBytes, err := json.Marshal(flightSQLProxyTicket{Query: query})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to encode ticket: %v", err)
	}
	encodedTicket, err := flightsql.CreateStatementQueryTicket(ticketBytes)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to encode ticket: %v", err)
	}
	return &flight.FlightInfo{
		Schema:           []byte{},
		FlightDescriptor: desc,
		Endpoint: []*flight.FlightEndpoint{
			{Ticket: &flight.Ticket{Ticket: encodedTicket}},
		},
		TotalRecords: -1,
		TotalBytes:   -1,
	}, nil
}

func (p *flightSQLProxy) GetFlightInfoTables(
	_ context.Context, _ flightsql.GetTables, desc *flight.FlightDescriptor,
) (*flight.FlightInfo, error) {
	ticketBytes, err := json.Marshal(flightSQLProxyTicket{Query: "__tables__"})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode ticket: %v", err)
	}
	encodedTicket, err := flightsql.CreateStatementQueryTicket(ticketBytes)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode ticket: %v", err)
	}
	return &flight.FlightInfo{
		Schema:           []byte{},
		FlightDescriptor: desc,
		Endpoint: []*flight.FlightEndpoint{
			{Ticket: &flight.Ticket{Ticket: encodedTicket}},
		},
		TotalRecords: -1,
		TotalBytes:   -1,
	}, nil
}

func (p *flightSQLProxy) DoGetTables(
	ctx context.Context, cmd flightsql.GetTables,
) (*arrow.Schema, <-chan flight.StreamChunk, error) {
	nodes := p.flightSQLNodes()
	if len(nodes) == 0 {
		return nil, nil, status.Error(codes.Unavailable, "no nodes with flightsql_port configured")
	}
	return p.streamFromNode(ctx, nodes[0], "SHOW ALL TABLES")
}

func (p *flightSQLProxy) DoGetStatement(
	ctx context.Context, ticket flightsql.StatementQueryTicket,
) (*arrow.Schema, <-chan flight.StreamChunk, error) {
	var payload flightSQLProxyTicket
	if err := json.Unmarshal(ticket.GetStatementHandle(), &payload); err != nil {
		return nil, nil, status.Errorf(codes.InvalidArgument, "invalid ticket: %v", err)
	}
	if payload.Query == "" {
		return nil, nil, status.Error(codes.InvalidArgument, "empty query in ticket")
	}
	query := payload.Query
	if query == "__tables__" {
		// The table list is a query of the proxy, not of the client.
		query = "SHOW ALL TABLES"
		if err := sqlvalidator.ValidateRawSQL(query); err != nil {
			return nil, nil, status.Errorf(codes.InvalidArgument, "SQL validation failed: %v", err)
		}
	} else if err := validateStatement(ctx, query); err != nil {
		// The ticket comes back from the client, so it is checked again, for
		// the access this call has.
		return nil, nil, status.Errorf(codes.InvalidArgument, "SQL validation failed: %v", err)
	}
	nodes := p.flightSQLNodes()
	if len(nodes) == 0 {
		return nil, nil, status.Error(codes.Unavailable, "no nodes with flightsql_port configured")
	}
	if len(nodes) == 1 {
		return p.streamFromNode(ctx, nodes[0], query)
	}
	return p.streamFromMultipleNodes(ctx, nodes, query)
}

func (p *flightSQLProxy) flightSQLNodes() []config.NodeEndpoint {
	var out []config.NodeEndpoint
	for _, n := range p.nodes {
		if n.FlightSQLPort > 0 {
			out = append(out, n)
		}
	}
	return out
}

func (p *flightSQLProxy) dialNode(_ context.Context, node config.NodeEndpoint) (*flightsql.Client, error) {
	addr := flightSQLAddr(node)
	creds := insecure.NewCredentials()
	if node.FlightSQLTLS {
		c, ok := p.nodeCreds[addr]
		if !ok {
			return nil, fmt.Errorf("dial node %s at %s: no TLS credentials", node.Name, addr)
		}
		creds = c
	}
	client, err := flightsql.NewClient(addr, nil, nil, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("dial node %s at %s: %w", node.Name, addr, err)
	}
	return client, err
}

func nodeOutgoingCtx(ctx context.Context, node config.NodeEndpoint) context.Context {
	if node.Token != "" {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+node.Token)
	}
	return ctx
}

func (p *flightSQLProxy) streamFromNode(
	ctx context.Context, node config.NodeEndpoint, query string,
) (*arrow.Schema, <-chan flight.StreamChunk, error) {
	client, err := p.dialNode(ctx, node)
	if err != nil {
		return nil, nil, status.Errorf(codes.Unavailable, "node %s: %v", node.Name, err)
	}
	nctx := nodeOutgoingCtx(ctx, node)
	info, err := client.Execute(nctx, query)
	if err != nil {
		client.Close()
		return nil, nil, status.Errorf(codes.Internal, "node %s execute: %v", node.Name, err)
	}
	if len(info.Endpoint) == 0 {
		client.Close()
		emptySchema := arrow.NewSchema([]arrow.Field{
			{Name: "result", Type: arrow.BinaryTypes.String, Nullable: true},
		}, nil)
		ch := make(chan flight.StreamChunk)
		close(ch)
		return emptySchema, ch, nil
	}
	reader, err := client.DoGet(nctx, info.Endpoint[0].Ticket)
	if err != nil {
		client.Close()
		return nil, nil, status.Errorf(codes.Internal, "node %s doget: %v", node.Name, err)
	}
	schema := reader.Schema()
	ch := make(chan flight.StreamChunk, 4)
	go func() {
		defer close(ch)
		defer reader.Release()
		defer client.Close()
		for reader.Next() {
			rec := reader.Record()
			rec.Retain()
			ch <- flight.StreamChunk{Data: rec}
		}
		if err := reader.Err(); err != nil {
			ch <- flight.StreamChunk{Err: err}
		}
	}()
	return schema, ch, nil
}

type proxyNodeReader struct {
	reader *flight.Reader
	client *flightsql.Client
	node   string
}

func (p *flightSQLProxy) streamFromMultipleNodes(
	ctx context.Context, nodes []config.NodeEndpoint, query string,
) (*arrow.Schema, <-chan flight.StreamChunk, error) {
	type readerResult struct {
		nr  *proxyNodeReader
		err error
	}
	results := make(chan readerResult, len(nodes))
	for _, node := range nodes {
		go func(n config.NodeEndpoint) {
			client, err := p.dialNode(ctx, n)
			if err != nil {
				logger.Error(fmt.Sprintf("Coordinator FlightSQL: node %s dial failed: %v", n.Name, err))
				results <- readerResult{err: err}
				return
			}
			nctx := nodeOutgoingCtx(ctx, n)
			info, err := client.Execute(nctx, query)
			if err != nil {
				client.Close()
				logger.Error(fmt.Sprintf("Coordinator FlightSQL: node %s execute failed: %v", n.Name, err))
				results <- readerResult{err: err}
				return
			}
			if len(info.Endpoint) == 0 {
				client.Close()
				results <- readerResult{err: fmt.Errorf("node %s: no endpoints", n.Name)}
				return
			}
			reader, err := client.DoGet(nctx, info.Endpoint[0].Ticket)
			if err != nil {
				client.Close()
				logger.Error(fmt.Sprintf("Coordinator FlightSQL: node %s doget failed: %v", n.Name, err))
				results <- readerResult{err: err}
				return
			}
			results <- readerResult{nr: &proxyNodeReader{reader: reader, client: client, node: n.Name}}
		}(node)
	}
	var readers []*proxyNodeReader
	for range nodes {
		r := <-results
		if r.err == nil && r.nr != nil {
			readers = append(readers, r.nr)
		}
	}
	if len(readers) == 0 {
		return nil, nil, status.Error(codes.Unavailable, "all nodes failed")
	}
	schema := readers[0].reader.Schema()
	ch := make(chan flight.StreamChunk, 4)
	go func() {
		defer close(ch)
		for _, nr := range readers {
			func() {
				defer nr.reader.Release()
				defer nr.client.Close()
				for nr.reader.Next() {
					rec := nr.reader.Record()
					rec.Retain()
					ch <- flight.StreamChunk{Data: rec}
				}
				if err := nr.reader.Err(); err != nil {
					logger.Warn(fmt.Sprintf("Coordinator FlightSQL: node %s stream error: %v", nr.node, err))
				}
			}()
		}
	}()
	return schema, ch, nil
}

func (p *flightSQLProxy) Start() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running {
		return fmt.Errorf("FlightSQL proxy already running")
	}
	addr := fmt.Sprintf("%s:%d", p.cfg.Host, p.cfg.Port)
	opts := p.serverOptions()
	if p.cfg.TLSEnable {
		creds, err := fsqltls.ServerCredentials(p.cfg.TLSCert, p.cfg.TLSKey)
		if err != nil {
			return fmt.Errorf("FlightSQL proxy TLS: %w", err)
		}
		opts = append(opts, grpc.Creds(creds))
	}
	p.grpcServer = grpc.NewServer(opts...)
	flight.RegisterFlightServiceServer(p.grpcServer, flightsql.NewFlightServer(p))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("FlightSQL proxy listen on %s: %w", addr, err)
	}
	p.listener = listener
	p.running = true
	fsqlNodes := p.flightSQLNodes()
	go func() {
		auth := "disabled"
		if p.cfg.AuthToken != "" {
			auth = "bearer"
		}
		tlsStatus := "disabled"
		if p.cfg.TLSEnable {
			tlsStatus = "server-cert-only"
		}
		logger.Info(fmt.Sprintf("Coordinator: Arrow FlightSQL proxy on %s auth=%s tls=%s backend_nodes=%d", addr, auth, tlsStatus, len(fsqlNodes)))
		if err := p.grpcServer.Serve(listener); err != nil {
			logger.Error(fmt.Sprintf("Coordinator: FlightSQL proxy error: %v", err))
		}
	}()
	return nil
}

func (p *flightSQLProxy) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.running {
		return
	}
	stopped := make(chan struct{})
	go func() {
		p.grpcServer.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		logger.Warn("Coordinator: FlightSQL proxy gRPC did not stop in 5s, forcing")
		p.grpcServer.Stop()
	}
	p.running = false
	logger.Info("Coordinator: FlightSQL proxy stopped")
}
