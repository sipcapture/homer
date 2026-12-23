// Copyright (C) 2025 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

// Package node provides the FlightSQL node module for Homer Server.
// It serves data from DuckLake storage via FlightSQL protocol.
package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	airport "github.com/hugr-lab/airport-go"
	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/sqlvalidator"
	"github.com/sipcapture/homer-core/src/fsqlauth"
	"github.com/sipcapture/homer-core/src/internal/maintenancelock"
	"github.com/sipcapture/homer-core/src/storage/ducklake"
	"github.com/sipcapture/homer-core/src/stream/hepstream"
	logger "github.com/sipcapture/homer-core/src/utils/logging"
	"google.golang.org/grpc"

	_ "github.com/duckdb/duckdb-go/v2"
)

// VolumeInfo represents an attached storage volume
type VolumeInfo struct {
	CatalogPath string               `json:"-"` // Resolved database for maintenance coordination
	CatalogType ducklake.CatalogType `json:"-"`
	Name        string               // Volume name (e.g., "hot", "cold")
	LakeName    string               // DuckLake name (e.g., "homer_lake_hot")
	Path        string               // Data path
}

// Node is the FlightSQL node module
type Node struct {
	config        *config.NodeConfig
	grpcServer    *grpc.Server
	httpServer    *http.Server
	catalog       *DuckLakeCatalog
	listener      net.Listener
	db            *sql.DB
	sharedDB      *sql.DB    // shared with writer module for real-time visibility
	tieredQueryDB *sql.DB    // writer TieredStorageManager DuckDB (homer_lake_hot / _cold)
	writerDB      *sql.DB    // writer DuckDB for /exec and buffer copies; reads stay on db (see allinone.go)
	bufferMu      sync.Mutex // one buffer copy at a time on db (see stageBufferTables)
	mu            sync.RWMutex
	running       bool
	volumes       []VolumeInfo // Attached storage volumes for tiered storage

	// fsql is the optional Apache Arrow FlightSQL server (Grafana / InfluxDB FlightSQL).
	fsql *fsqlServer

	// stopSecretRefresh, when non-nil, signals the periodic credential_chain
	// secret refresh goroutine (started in Start) to exit. Covers both
	// Azure Managed Identity and S3 instance-profile / IRSA secrets.
	stopSecretRefresh chan struct{}
	secretRefreshWg   sync.WaitGroup

	// refreshMu serializes catalog reconnect on n.db so queries never observe
	// a half-swapped handle while ObjectCache from DETACH+ATTACH is avoided.
	refreshMu sync.Mutex

	// broker is optional: wired from main.go when the ingest module is
	// running in the same process and ingest.hep_stream.enable is true.
	// When nil the /stream endpoint responds with 503 so the coordinator
	// can cleanly skip this node during fan-out.
	broker *hepstream.Broker

	// coldTierWarn remembers the last cold-tiered query error so the same
	// binder failure is not logged on every API poll (sipcapture/homer#1081).
	coldTierWarnMu sync.Mutex
	coldTierWarn   string
}

// SetBroker wires the live-stream broker into the node so handleStream
// can subscribe to it. Called once by main.go before Start(); passing
// nil disables the feature on this node.
func (n *Node) SetBroker(b *hepstream.Broker) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.broker = b
}

// New creates a new Node module
func New(cfg *config.NodeConfig) (*Node, error) {
	// Connect to DuckLake database and get attached volumes
	db, volumes, err := openNodeDuckDB(cfg)
	if err != nil {
		return nil, err
	}
	setResultRowLimit(cfg.MaxResultRows)

	// Create DuckLake catalog with volume support
	catalog := NewDuckLakeCatalog(db, cfg.DuckLake.LakeName, volumes)

	// Resolve / persist Bearer token for exposed HTTP /query (GHSA-rm5w-rqr7-2h54).
	if err := ensureFlightAuthToken(cfg); err != nil {
		db.Close()
		return nil, fmt.Errorf("node auth token: %w", err)
	}
	if err := ensureFlightSQLAuthToken(cfg); err != nil {
		db.Close()
		return nil, fmt.Errorf("node flightsql auth token: %w", err)
	}

	// Build airport config
	airportConfig := airport.ServerConfig{
		Catalog:        catalog,
		MaxMessageSize: cfg.FlightServer.MaxMessageSize,
	}

	// Add authentication if configured
	if cfg.FlightServer.AuthToken != "" {
		airportConfig.Auth = airport.BearerAuth(func(token string) (string, error) {
			if fsqlauth.TokenEqual(cfg.FlightServer.AuthToken, token) {
				return "homer-user", nil
			}
			return "", airport.ErrUnauthorized
		})
	}

	// Create gRPC server with airport options
	opts := append(fsqlauth.RecoverOptions(), airport.ServerOptions(airportConfig)...)
	grpcServer := grpc.NewServer(opts...)

	// Register airport Flight service
	airport.NewServer(grpcServer, airportConfig)

	n := &Node{
		config:     cfg,
		grpcServer: grpcServer,
		catalog:    catalog,
		db:         db,
		volumes:    volumes,
	}
	if cfg.FlightSQLServer.Enable {
		n.fsql = newFsqlServer(n, cfg.FlightSQLServer, cfg.DuckLake.LakeName)
	}
	return n, nil
}

// Start starts the node module
func (n *Node) Start() error {
	n.mu.Lock()
	if n.running {
		n.mu.Unlock()
		return fmt.Errorf("node already running")
	}
	// Release the lock before refreshCatalog: that function acquires n.mu
	// internally, so calling it while holding the lock causes a self-deadlock
	// (sync.RWMutex is not reentrant). Re-acquire after the refresh.
	n.mu.Unlock()

	// Refresh catalog so we see tables created by the storage module (which
	// runs its own DuckDB instance sharing the same catalog file). Reconnect
	// DuckDB instead of DETACH+ATTACH in place so DuckLake ObjectCache is
	// freed — see refreshCatalog.
	n.refreshCatalog()

	n.mu.Lock()
	defer n.mu.Unlock()

	// Start gRPC server for FlightSQL (Airport protocol)
	grpcAddr := fmt.Sprintf("%s:%d", n.config.FlightServer.Host, n.config.FlightServer.Port)
	listener, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	n.listener = listener
	n.running = true

	go func() {
		logger.Info("Node: Airport (DuckDB Flight) server started", "addr", grpcAddr)
		if err := n.grpcServer.Serve(listener); err != nil {
			logger.Error(fmt.Sprintf("Node: Airport server error: %v", err))
		}
	}()

	// Start HTTP server for SQL queries (used by coordinator)
	httpPort := n.config.FlightServer.Port + 1 // HTTP on next port
	httpAddr := fmt.Sprintf("%s:%d", n.config.FlightServer.Host, httpPort)

	mux := http.NewServeMux()
	authTok := n.config.FlightServer.AuthToken
	mux.HandleFunc("/query", withBearerAuth(authTok, n.handleQuery))
	mux.HandleFunc("/exec", withBearerAuth(authTok, n.handleExec))
	mux.HandleFunc("/health", n.handleHealth)
	mux.HandleFunc("/vacuum", withBearerAuth(authTok, n.handleVacuum))
	mux.HandleFunc("/metadata/stats", withBearerAuth(authTok, n.handleMetadataStats))
	mux.HandleFunc("/stream", withBearerAuth(authTok, n.handleStream))

	n.httpServer = &http.Server{
		Addr:         httpAddr,
		Handler:      mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
	}

	go func() {
		logger.Info("Node: HTTP API started", "addr", httpAddr)
		if err := n.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error(fmt.Sprintf("Node: HTTP server error: %v", err))
		}
	}()

	if n.fsql != nil {
		// Periodic refresh only when the node owns its DuckDB. With a shared
		// writer DB, queries already see live flushes via queryDB().
		if n.sharedDB == nil {
			n.fsql.withCatalogRefresher(func() { n.refreshCatalog() })
		}
		if err := n.fsql.Start(); err != nil {
			return fmt.Errorf("FlightSQL: %w", err)
		}
	}

	// Standalone nodes attach volumes once in configureDuckLake and, unless
	// FlightSQL's own catalog refresher happens to be running, never revisit
	// them. credential_chain secrets (Azure MI via IMDS, S3 instance profile
	// / IRSA) cache the token resolved at CREATE SECRET. Azure has no
	// REFRESH auto; S3's REFRESH auto may not fire on HTTP 400 ExpiredToken
	// (sipcapture/homer#980). Recreate both on a timer or search dies after
	// the node has been up for a token lifetime.
	if n.sharedDB == nil && nodeUsesCredentialChain(n.config) {
		n.stopSecretRefresh = make(chan struct{})
		stop := n.stopSecretRefresh
		n.secretRefreshWg.Add(1)
		go func() {
			defer n.secretRefreshWg.Done()
			ticker := time.NewTicker(credentialChainRefreshInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					n.refreshCredentialChainSecrets()
				case <-stop:
					return
				}
			}
		}()
	}

	return nil
}

// credentialChainRefreshInterval bounds how often a standalone node recreates
// Azure and S3 credential_chain secrets, mirroring the writer's flushLoop
// refresh cadence for Azure and TSM's per-cycle S3 replace.
const credentialChainRefreshInterval = 20 * time.Minute

// nodeUsesCredentialChain reports whether any attached volume relies on a
// credential_chain secret (Azure MI / ambient identity, or native AWS S3
// with empty keys and no custom endpoint). Those are the secrets that go
// stale; static keys and MinIO/R2 endpoints do not.
func nodeUsesCredentialChain(cfg *config.NodeConfig) bool {
	return nodeUsesAzureCredentialChain(cfg) || nodeUsesS3CredentialChain(cfg)
}

func nodeUsesAzureCredentialChain(cfg *config.NodeConfig) bool {
	if cfg == nil {
		return false
	}
	for _, vol := range cfg.DuckLake.Volumes {
		if vol.Type == "azure" && ducklake.UsesAzureCredentialChain(vol.AzureAccountKey, vol.AzureConnectionString) {
			return true
		}
	}
	return false
}

func nodeUsesS3CredentialChain(cfg *config.NodeConfig) bool {
	if cfg == nil {
		return false
	}
	for _, vol := range cfg.DuckLake.Volumes {
		if vol.Type == "s3" && ducklake.UsesS3CredentialChain(vol.S3AccessKeyID, ducklake.S3EndpointHost(vol.S3Endpoint)) {
			return true
		}
	}
	return false
}

// refreshCredentialChainSecrets recreates credential_chain secrets for every
// attached Azure and S3 volume that uses them. Kept separate from
// refreshCatalog since a full reconnect is unnecessary overhead for what is
// otherwise just a DROP+CREATE SECRET.
func (n *Node) refreshCredentialChainSecrets() {
	// refreshCatalog closes n.db under refreshMu. Hold the same mutex for
	// the duration of DROP+CREATE so we cannot Exec on a handle that is
	// about to be (or already has been) closed.
	n.refreshMu.Lock()
	defer n.refreshMu.Unlock()

	n.mu.RLock()
	db := n.db
	var volumes []config.VolumeConfig
	if n.config != nil {
		volumes = n.config.DuckLake.Volumes
	}
	n.mu.RUnlock()
	if db == nil {
		return
	}
	for _, vol := range volumes {
		switch vol.Type {
		case "azure":
			if !ducklake.UsesAzureCredentialChain(vol.AzureAccountKey, vol.AzureConnectionString) {
				continue
			}
			secretName := fmt.Sprintf("azure_secret_%s", vol.Name)
			createSecret := replaceSecretSQL(ducklake.BuildAzureSecretSQL(secretName, vol.AzureAccountName, vol.AzureAccountKey, vol.AzureConnectionString, vol.AzureEndpoint))
			if _, err := db.Exec(createSecret); err != nil {
				logger.Warn(fmt.Sprintf("Node: failed to refresh Azure secret for volume %s (DuckDB error omitted)", vol.Name))
			}
		case "s3":
			endpoint := ducklake.S3EndpointHost(vol.S3Endpoint)
			if !ducklake.UsesS3CredentialChain(vol.S3AccessKeyID, endpoint) {
				continue
			}
			secretName := fmt.Sprintf("s3_secret_%s", vol.Name)
			createSecret := replaceSecretSQL(ducklake.BuildS3SecretSQL(secretName, vol.S3AccessKeyID, vol.S3SecretKey, vol.S3Region, endpoint, vol.S3UseSSL, vol.S3URLStyle))
			if _, err := db.Exec(createSecret); err != nil {
				logger.Warn(fmt.Sprintf("Node: failed to refresh S3 secret for volume %s (DuckDB error omitted)", vol.Name))
			}
		}
	}
}

// replaceSecretSQL turns CREATE SECRET into CREATE OR REPLACE SECRET. A refresh
// used to drop the secret and then create it. The aws extension resolves the
// credential chain while it creates the secret, so a moment in which the
// chain gives nothing (the metadata service not answering) left the volume
// without any secret until the next refresh. Replacing keeps the one that is
// there when the new one cannot be made.
func replaceSecretSQL(create string) string {
	return strings.Replace(create, "CREATE SECRET", "CREATE OR REPLACE SECRET", 1)
}

// refreshCatalog opens a fresh in-memory DuckDB, re-ATTACHes DuckLake volumes,
// swaps the Node *sql.DB under refreshMu, then closes the previous Database.
// Closing the old handle frees DuckDB's ObjectCache, which is required because
// DETACH+ATTACH on the same Database orphans DuckLake schema/stats cache
// entries keyed by a per-ATTACH random instance_id (upstream duckdb/ducklake).
//
// FlightSQL reads through queryDB() / n.db, so swapping n.db is enough for
// Grafana. Airport catalog wrappers hold their own *sql.DB pointers and are
// updated via DuckLakeCatalog.replaceDB.
func (n *Node) refreshCatalog() {
	n.refreshMu.Lock()
	defer n.refreshMu.Unlock()

	newDB, newVolumes, err := openNodeDuckDB(n.config)
	if err != nil {
		logger.Error(fmt.Sprintf("Node: catalog reconnect failed: %v", err))
		return
	}

	n.mu.Lock()
	oldDB := n.db
	n.db = newDB
	n.volumes = newVolumes
	n.mu.Unlock()

	if n.catalog != nil {
		n.catalog.replaceDB(newDB, newVolumes)
	}

	if oldDB != nil {
		if err := oldDB.Close(); err != nil {
			logger.Warn(fmt.Sprintf("Node: closing previous DuckDB after catalog reconnect: %v", err))
		}
	}
	logger.Info("Node: catalog refreshed via reconnect", "volumes", len(newVolumes))
}

// Stop stops the node module
func (n *Node) Stop() error {
	n.mu.Lock()
	if !n.running {
		n.mu.Unlock()
		return nil
	}
	n.mu.Unlock()

	// Join the credential-chain refresh goroutine before taking n.mu again:
	// it needs n.mu.RLock (and refreshMu) to DROP SECRET, and Stop closes
	// n.db below.
	n.stopCredentialChainRefresh()

	n.mu.Lock()
	defer n.mu.Unlock()

	if !n.running {
		return nil
	}

	// Stop HTTP server
	if n.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		n.httpServer.Shutdown(ctx)
	}

	if n.fsql != nil {
		n.fsql.Stop()
	}

	// GracefulStop waits for all in-flight RPCs to finish. Guard with a timeout
	// so that stale client connections do not block the entire shutdown sequence.
	grpcStopped := make(chan struct{})
	go func() {
		n.grpcServer.GracefulStop()
		close(grpcStopped)
	}()
	select {
	case <-grpcStopped:
	case <-time.After(5 * time.Second):
		logger.Warn("Node: gRPC server did not stop gracefully in 5s, forcing stop")
		n.grpcServer.Stop()
	}

	n.running = false

	if n.db != nil {
		n.db.Close()
	}

	logger.Info("Node: Airport server stopped")
	return nil
}

// stopCredentialChainRefresh signals the periodic secret refresher to exit
// and waits for an in-flight DROP+CREATE to finish. Safe to call when the
// goroutine was never started. Must not be held under n.mu: the goroutine
// takes n.mu.RLock inside refreshCredentialChainSecrets.
func (n *Node) stopCredentialChainRefresh() {
	n.mu.Lock()
	ch := n.stopSecretRefresh
	n.stopSecretRefresh = nil
	n.mu.Unlock()
	if ch == nil {
		return
	}
	close(ch)
	n.secretRefreshWg.Wait()
}

// QueryRequest represents a SQL query request
type QueryRequest struct {
	SQL string `json:"sql"`
}

// QueryResponse represents a SQL query response
type QueryResponse struct {
	Success bool                     `json:"success"`
	Data    []map[string]interface{} `json:"data,omitempty"`
	Count   int                      `json:"count,omitempty"`
	Error   string                   `json:"error,omitempty"`
}

// shouldUseSQLQuery returns true for statements that return row sets and must
// use QueryContext. INSERT/UPDATE/DELETE without RETURNING should use ExecContext
// so DuckDB applies mutations reliably (Query-only INSERTs could be invisible
// to subsequent SELECTs on some paths).
func shouldUseSQLQuery(sql string) bool {
	u := strings.TrimSpace(strings.ToUpper(sql))
	if strings.Contains(u, "RETURNING") {
		return true
	}
	switch {
	case strings.HasPrefix(u, "SELECT"):
		return true
	case strings.HasPrefix(u, "WITH"):
		return true
	case strings.HasPrefix(u, "SHOW"):
		return true
	case strings.HasPrefix(u, "DESCRIBE"):
		return true
	case strings.HasPrefix(u, "PRAGMA"):
		return true
	case strings.HasPrefix(u, "EXPLAIN"):
		return true
	default:
		return false
	}
}

func sqlStringLiteral(value string) string {
	escaped := strings.ReplaceAll(value, "'", "''")
	return "'" + escaped + "'"
}

func addStorageColumnsToQuery(sql, lakeName, volumeName string) string {
	upperSQL := strings.ToUpper(sql)
	selectIdx := strings.Index(upperSQL, "SELECT")
	fromIdx := strings.Index(upperSQL, "FROM")
	if selectIdx == -1 || fromIdx == -1 || fromIdx < selectIdx {
		return sql
	}

	selectPart := sql[selectIdx+len("SELECT") : fromIdx]
	selectPartLower := strings.ToLower(selectPart)
	if strings.Contains(selectPartLower, "storage_lake") || strings.Contains(selectPartLower, "storage_volume") {
		return sql
	}

	trimmedSelect := strings.TrimSpace(selectPart)
	if trimmedSelect == "" {
		return sql
	}

	extraCols := fmt.Sprintf(
		"%s AS storage_lake, %s AS storage_volume",
		sqlStringLiteral(lakeName),
		sqlStringLiteral(volumeName),
	)
	newSelect := trimmedSelect + ", " + extraCols

	return sql[:selectIdx+len("SELECT")] + " " + newSelect + " " + sql[fromIdx:]
}

var sqlLimitRegexp = regexp.MustCompile(`(?is)\s+LIMIT\s+(\d+)\s*$`)
var (
	sqlTimestampFromRegexp = regexp.MustCompile(`(?is)\btimestamp\s*>=\s*\(to_timestamp\((\d+)\s*/\s*1000(?:\.0)?\)\s*AT\s+TIME\s+ZONE\s+'UTC'\)`)
	sqlTimestampToRegexp   = regexp.MustCompile(`(?is)\btimestamp\s*(?:<=|<)\s*\(to_timestamp\((\d+)\s*/\s*1000(?:\.0)?\)\s*AT\s+TIME\s+ZONE\s+'UTC'\)`)
	sqlGroupByRegexp       = regexp.MustCompile(`(?is)\bGROUP\s+BY\b`)
	sqlDistinctRegexp      = regexp.MustCompile(`(?is)\bSELECT\s+DISTINCT\b`)
	sqlAggregateRegexp     = regexp.MustCompile(`(?is)\b(COUNT|SUM|AVG|MIN|MAX)\s*\(`)
)

const memorySplitThresholdMs = int64(time.Hour / time.Millisecond)

// sqlIsAggregateShape reports whether the query carries aggregation, grouping
// or DISTINCT anywhere. Such results cannot be merged row-wise across DuckDB
// instances (uuid/timestamp dedup keys collapse aggregate rows), so they need
// a single-SQL execution over a UNION of the underlying tables instead.
func sqlIsAggregateShape(sql string) bool {
	return sqlGroupByRegexp.MatchString(sql) ||
		sqlDistinctRegexp.MatchString(sql) ||
		sqlAggregateRegexp.MatchString(sql)
}

var sqlOrderByTimestampAscRegexp = regexp.MustCompile(`(?is)\bORDER\s+BY\s+timestamp\s+ASC\b`)

// sortMergedRowsForQueryOrder restores the requested row order after
// mergeSelectResults, which always sorts newest-first. Queries like the QoS
// RTP/RTCP tabs ask for ORDER BY timestamp ASC and consume the rows as-is,
// so an ASC request must be re-sorted oldest-first (with LIMIT keeping the
// oldest N to match single-statement semantics).
func sortMergedRowsForQueryOrder(rows []map[string]interface{}, originalSQL string, limit int) []map[string]interface{} {
	if !sqlOrderByTimestampAscRegexp.MatchString(originalSQL) {
		return rows
	}
	sort.Slice(rows, func(i, j int) bool {
		return rowTimestampSortKey(rows[i]) < rowTimestampSortKey(rows[j])
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

func extractSQLLimit(sql string) int {
	m := sqlLimitRegexp.FindStringSubmatch(sql)
	if len(m) < 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// maxBufferedResultBytes bounds the result of one query that the node holds
// in memory. /query answers with one JSON document, so the whole result is
// buffered first as Go values, which take many times the room DuckDB needs
// for the same rows. A variable so that tests can lower it.
//
// It does not bound what DuckDB holds: the driver has the engine materialize
// the whole result before the first row can be read here.
var maxBufferedResultBytes int64 = 512 << 20

// errResultTooLarge is returned for a result over maxBufferedResultBytes.
var errResultTooLarge = errors.New("query result is too large")

// bufferedRowBytes estimates what one scanned row costs while it is held: the
// map with its entries, and the text and bytes the values point to.
func bufferedRowBytes(values []interface{}) int64 {
	const rowOverhead, cellOverhead = 96, 48
	size := int64(rowOverhead + cellOverhead*len(values))
	for _, v := range values {
		switch x := v.(type) {
		case string:
			size += int64(len(x))
		case []byte:
			size += int64(len(x))
		case nil, bool, int8, int16, int32, int64, uint8, uint16, uint32, uint64, float32, float64, time.Time:
		default:
			// Lists, structs and maps: their size is not walked, a
			// fixed share stands for them.
			size += 256
		}
	}
	return size
}

func scanAllSQLRows(rows *sql.Rows) ([]map[string]interface{}, []string, error) {
	columns, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	var out []map[string]interface{}
	var held int64
	for rows.Next() {
		values := make([]interface{}, len(columns))
		ptrs := make([]interface{}, len(columns))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			continue
		}
		row := make(map[string]interface{}, len(columns))
		for i, c := range columns {
			row[c] = values[i]
		}
		out = append(out, row)
		if err := resultRowsExceeded(len(out)); err != nil {
			return nil, nil, err
		}
		held += bufferedRowBytes(values)
		if held > maxBufferedResultBytes {
			return nil, nil, fmt.Errorf("%w: more than %d MiB after %d rows; add a LIMIT or narrow the query",
				errResultTooLarge, maxBufferedResultBytes>>20, len(out))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return out, columns, nil
}

func mergeColumnOrder(a, b []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, c := range a {
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	for _, c := range b {
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

func rowDedupKey(m map[string]interface{}) string {
	if u, ok := m["uuid"]; ok && u != nil {
		return "u:" + fmt.Sprint(u)
	}
	return "f:" + fmt.Sprint(m["session_id"]) + "|" + fmt.Sprint(m["timestamp"])
}

func rowTimestampSortKey(m map[string]interface{}) int64 {
	v, ok := m["timestamp"]
	if !ok || v == nil {
		return 0
	}
	switch t := v.(type) {
	case time.Time:
		return t.UnixNano()
	case []byte:
		ts, err := time.Parse("2006-01-02 15:04:05.999999999", string(t))
		if err != nil {
			ts, err = time.Parse("2006-01-02 15:04:05", string(t))
		}
		if err == nil {
			return ts.UnixNano()
		}
	}
	return 0
}

func mergeSelectResults(a, b []map[string]interface{}, colsA, colsB []string, limit int) ([]map[string]interface{}, []string) {
	cols := mergeColumnOrder(colsA, colsB)
	byKey := make(map[string]map[string]interface{})
	for _, row := range a {
		k := rowDedupKey(row)
		byKey[k] = row
	}
	for _, row := range b {
		k := rowDedupKey(row)
		if ex, ok := byKey[k]; ok {
			if rowTimestampSortKey(row) > rowTimestampSortKey(ex) {
				byKey[k] = row
			}
		} else {
			byKey[k] = row
		}
	}
	merged := make([]map[string]interface{}, 0, len(byKey))
	for _, row := range byKey {
		nr := make(map[string]interface{}, len(cols))
		for _, c := range cols {
			if v, ok := row[c]; ok {
				nr[c] = v
			} else {
				nr[c] = nil
			}
		}
		merged = append(merged, nr)
	}
	sort.Slice(merged, func(i, j int) bool {
		return rowTimestampSortKey(merged[i]) > rowTimestampSortKey(merged[j])
	})
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged, cols
}

// runSelectQuery executes a single read-only SELECT and scans all rows.
//
// The query is server-composed (rewritten from the request by the node/hub,
// see rewriteQueryForVolumes and buildMemoryUnionQueries); it is not a raw
// end-user string and cannot be parameterized because table names, volume
// UNIONs and the overall statement shape are built dynamically. As defence in
// depth we still reject anything that is not a single read-only SELECT before
// it reaches the driver, so a malformed/stacked statement can never run here.
func validateUserSQL(query string) error {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return fmt.Errorf("empty SQL query")
	}

	upper := strings.ToUpper(trimmed)
	if !strings.HasPrefix(upper, "SELECT") && !strings.HasPrefix(upper, "WITH") {
		return fmt.Errorf("only SELECT/CTE queries are allowed")
	}

	// Semicolons are always rejected regardless of position (defence in depth).
	// Comment markers only rejected when outside string literals — session_ids
	// containing "--" (e.g. base64-like provider Call-IDs) are legitimate data.
	if strings.Contains(trimmed, ";") {
		return fmt.Errorf("SQL contains forbidden comment or statement separator")
	}
	if sqlvalidator.ContainsUnsafeComment(trimmed) {
		return fmt.Errorf("SQL contains forbidden comment or statement separator")
	}

	// Token-aware keyword check: ignore string literals so Call-IDs that embed
	// words like "call" / "delete" do not false-positive (same class of bug as
	// "--" inside session_id before ContainsUnsafeComment).
	if sqlvalidator.ContainsForbiddenIdentifier(trimmed, sqlvalidator.ForbiddenReadOnlyKeywords) {
		return fmt.Errorf("SQL contains forbidden keyword")
	}

	return nil
}

func runSelectQuery(ctx context.Context, db *sql.DB, query string) ([]map[string]interface{}, []string, error) {
	if err := validateUserSQL(query); err != nil {
		return nil, nil, err
	}
	if err := ensureReadOnlySingleStatement(query); err != nil {
		return nil, nil, err
	}
	// The row limit goes on after the checks above, which read the query as
	// the caller wrote it.
	query = boundedSQL(query)
	data, cols, err := scanSelectQuery(ctx, db, query)
	if err == nil || !staleParquetMagic(err) || !dropStaleParquetCache(ctx, db, err) {
		return data, cols, ducklake.RedactError(err)
	}
	data, cols, err = scanSelectQuery(ctx, db, query)
	return data, cols, ducklake.RedactError(err)
}

func scanSelectQuery(ctx context.Context, db *sql.DB, query string) ([]map[string]interface{}, []string, error) {
	rows, err := db.QueryContext(ctx, query) //nolint:rowserrcheck // scanAllSQLRows checks rows.Err
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	return scanAllSQLRows(rows)
}

// ensureReadOnlySingleStatement rejects stacked statements and non-SELECT
// (DDL/DML) queries before execution.
func ensureReadOnlySingleStatement(query string) error {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return fmt.Errorf("empty query")
	}
	// Disallow stacked statements (only a single trailing ';' is allowed).
	if idx := strings.IndexByte(trimmed, ';'); idx >= 0 && strings.TrimSpace(trimmed[idx+1:]) != "" {
		return fmt.Errorf("multiple statements are not allowed")
	}
	head := strings.ToUpper(trimmed)
	if !strings.HasPrefix(head, "SELECT") && !strings.HasPrefix(head, "WITH") {
		return fmt.Errorf("only read-only SELECT queries are allowed")
	}
	return nil
}

type memoryUnionQueries struct {
	lakeSQL     string
	memSQL      string
	combinedSQL string
	ok          bool
	memTables   []string // writer buffer tables the memory SQL reads
}

type sharedQueryPlanLog struct {
	mode        string
	lakeSQL     string
	memSQL      string
	combinedSQL string
	lakeChunks  int      // number of time chunks the lake sub-query was split into
	memTables   []string // writer buffer tables the memory SQL reads
}

func normalizeSQLWhitespace(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

func memorySplitRangeMs(sql string) (int64, bool) {
	fromMs, toMs, ok := memorySplitBoundsMs(sql)
	if !ok {
		return 0, false
	}
	return toMs - fromMs, true
}

// memorySplitBoundsMs extracts the [from, to) epoch-millisecond bounds of the
// `timestamp >= ... AND timestamp < ...` predicate the UI builds for a search.
func memorySplitBoundsMs(sql string) (int64, int64, bool) {
	fromM := sqlTimestampFromRegexp.FindStringSubmatch(sql)
	toM := sqlTimestampToRegexp.FindStringSubmatch(sql)
	if len(fromM) < 2 || len(toM) < 2 {
		return 0, 0, false
	}
	fromMs, err := strconv.ParseInt(fromM[1], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	toMs, err := strconv.ParseInt(toM[1], 10, 64)
	if err != nil || toMs <= fromMs {
		return 0, 0, false
	}
	return fromMs, toMs, true
}

// Lake top-N execution strategies (storage.ducklake.search.lake_topn_strategy).
const (
	lakeTopNChunked = "chunked" // descending time windows, newest first, early stop
	lakeTopNStream  = "stream"  // drop ORDER BY, plain streaming LIMIT (scan order)
	lakeTopNFull    = "full"    // original single ORDER BY scan over the whole range
)

// defaultLakeTimeChunkMs is the fallback chunk width when search.lake_chunk_sec
// is unset. One hour keeps the per-chunk scan (wide SELECT * over payload-heavy
// SIP rows) well within a small memory_limit, where scanning the whole range at
// once OOMs.
const defaultLakeTimeChunkMs = int64(time.Hour / time.Millisecond)

// lakeTopNStrategy returns the configured lake top-N execution strategy,
// defaulting to "stream" (lowest memory; Go re-sorts the result newest-first).
func (n *Node) lakeTopNStrategy() string {
	if n.config == nil {
		return lakeTopNStream
	}
	switch n.config.DuckLake.Search.LakeTopNStrategy {
	case lakeTopNChunked:
		return lakeTopNChunked
	case lakeTopNFull:
		return lakeTopNFull
	default: // "" and any unknown value
		return lakeTopNStream
	}
}

// sortRowsByTimestampDescLimit orders rows newest-first by their timestamp and
// trims to limit. Used to restore ordering after the "stream" strategy drops
// ORDER BY at the database to keep memory flat.
func sortRowsByTimestampDescLimit(rows []map[string]interface{}, limit int) []map[string]interface{} {
	sort.Slice(rows, func(i, j int) bool {
		return rowTimestampSortKey(rows[i]) > rowTimestampSortKey(rows[j])
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

// lakeChunkMs returns the configured chunk width (ms) for the "chunked"
// strategy, defaulting to one hour.
func (n *Node) lakeChunkMs() int64 {
	if n.config == nil || n.config.DuckLake.Search.LakeChunkSec <= 0 {
		return defaultLakeTimeChunkMs
	}
	return int64(n.config.DuckLake.Search.LakeChunkSec) * 1000
}

// stripOrderByForStream rewrites a `... ORDER BY timestamp DESC LIMIT N` query
// into `... LIMIT N` (no ORDER BY). DuckDB then stops scanning after N rows, so
// memory stays tiny — at the cost of returning rows in scan order rather than
// strictly newest-first.
func stripOrderByForStream(sql string) string {
	orderByClause, limitClause, base := extractOrderLimit(sql)
	if orderByClause == "" {
		return sql
	}
	out := strings.TrimSpace(base)
	if limitClause != "" {
		out += " " + limitClause
	}
	return out
}

// rewriteTimestampBoundsMs replaces the timestamp range predicate in a search
// SQL with new [from, to) epoch-millisecond bounds, preserving the exact shape
// DuckDB/DuckLake expect.
func rewriteTimestampBoundsMs(sql string, fromMs, toMs int64) string {
	sql = sqlTimestampFromRegexp.ReplaceAllString(sql,
		fmt.Sprintf("timestamp >= (to_timestamp(%d / 1000.0) AT TIME ZONE 'UTC')", fromMs))
	sql = sqlTimestampToRegexp.ReplaceAllString(sql,
		fmt.Sprintf("timestamp < (to_timestamp(%d / 1000.0) AT TIME ZONE 'UTC')", toMs))
	return sql
}

// runLakeSplitByTime executes a timestamp-DESC top-N lake query in descending
// time chunks (newest first), stopping as soon as it has gathered `limit` rows.
// Because the chunks are disjoint and processed newest→oldest, once `limit` rows
// are collected no older chunk can contribute to the top-N, so the scan stops
// early. Each chunk scans at most lakeTimeChunkMs of data, bounding peak memory
// regardless of the overall range (the whole-range scan OOMs on wide SIP rows).
func (n *Node) runLakeSplitByTime(
	ctx context.Context, db *sql.DB, lakeSQL string, fromMs, toMs, chunkMs int64, limit int,
) ([]map[string]interface{}, []string, int, error) {
	if chunkMs <= 0 {
		chunkMs = defaultLakeTimeChunkMs
	}
	var all []map[string]interface{}
	var cols []string
	chunks := 0
	for hi := toMs; hi > fromMs; hi -= chunkMs {
		if err := ctx.Err(); err != nil {
			return nil, nil, chunks, err
		}
		lo := hi - chunkMs
		if lo < fromMs {
			lo = fromMs
		}
		chunkSQL := rewriteTimestampBoundsMs(lakeSQL, lo, hi)
		data, c, err := runSelectQuery(ctx, db, chunkSQL)
		if err != nil {
			return nil, nil, chunks, err
		}
		chunks++
		if len(c) > 0 {
			cols = c
		}
		all = append(all, data...)
		if limit > 0 && len(all) >= limit {
			break
		}
	}
	// Chunks arrive newest-first and each is already DESC, but normalise the
	// concatenation (sort DESC, dedup, apply limit) so the contract matches a
	// single ORDER BY timestamp DESC LIMIT query.
	merged, mcols := mergeSelectResults(all, nil, cols, nil, limit)
	return merged, mcols, chunks, nil
}

// sqlSplitSafeShape reports whether a query is a `SELECT * ... LIMIT N` with no
// aggregation/grouping/distinct — the shape we can safely execute as
// independent time windows (with or without ORDER BY). Ordering is checked
// separately by the callers.
func sqlSplitSafeShape(baseSQL, limitClause string) bool {
	if strings.TrimSpace(limitClause) == "" {
		return false
	}
	upper := strings.ToUpper(baseSQL)
	if sqlGroupByRegexp.MatchString(upper) || sqlDistinctRegexp.MatchString(upper) || sqlAggregateRegexp.MatchString(upper) {
		return false
	}
	selectIdx := strings.Index(upper, "SELECT")
	fromIdx := strings.Index(upper, "FROM")
	if selectIdx == -1 || fromIdx == -1 || fromIdx <= selectIdx+len("SELECT") {
		return false
	}
	selectList := strings.TrimSpace(baseSQL[selectIdx+len("SELECT") : fromIdx])
	return strings.HasPrefix(selectList, "*")
}

func sqlSplitSafeForTimestampTopN(sql, baseSQL, orderByClause, limitClause string) bool {
	if normalizeSQLWhitespace(orderByClause) != "order by timestamp desc" {
		return false
	}
	return sqlSplitSafeShape(baseSQL, limitClause)
}

// searchBufferEnabled reports whether node reads should include rows that
// are still in the writer's in-memory buffers. When it is off, the node
// runs the lake statement alone. When it is on, a top-N search still keeps
// LIMIT on that lake statement and merges buffer rows in Go.
func (n *Node) searchBufferEnabled() bool {
	return n != nil && n.config != nil && n.config.DuckLake.SearchBuffer
}

// sqlTopNMergeShape reports whether a search can run on the lake and on the
// memory buffers as two statements whose rows are merged in Go.
//
// The lake statement keeps its own LIMIT (and ORDER BY, when present), so
// DuckLake can stop after N rows. Wrapping the same scan in an outer
// UNION ALL forces the lake branch to materialise every matching row first.
// Coordinator stream searches omit ORDER BY; anything other than
// "timestamp DESC" stays on the single combined statement.
func sqlTopNMergeShape(baseSQL, orderByClause, limitClause string) bool {
	if strings.TrimSpace(limitClause) == "" {
		return false
	}
	order := normalizeSQLWhitespace(orderByClause)
	if order != "" && order != "order by timestamp desc" {
		return false
	}
	if sqlIsAggregateShape(baseSQL) {
		return false
	}
	upper := strings.ToUpper(baseSQL)
	selectIdx := strings.Index(upper, "SELECT")
	fromIdx := strings.Index(upper, "FROM")
	return selectIdx != -1 && fromIdx > selectIdx+len("SELECT")
}

// planSharedSelect chooses how a read against the writer's DuckDB runs.
// mergeSeparately means the lake statement and the memory-buffer statement
// are executed on their own and combined in Go. timeSlice is the long
// unfiltered SELECT * case, which still uses the lake top-N strategy.
func (n *Node) planSharedSelect(sql string) (plan sharedQueryPlanLog, mergeSeparately, timeSlice bool) {
	plan = sharedQueryPlanLog{
		mode:        "no_mem_union",
		lakeSQL:     sql,
		combinedSQL: sql,
	}
	if !n.searchBufferEnabled() {
		return plan, false, false
	}
	mq := n.buildMemoryUnionQueries(sql)
	if !mq.ok {
		return plan, false, false
	}
	orderByClause, limitClause, baseSQL := extractOrderLimit(sql)
	if mq.memSQL != "" && sqlTopNMergeShape(baseSQL, orderByClause, limitClause) {
		plan.mode = "split_lake_and_mem"
		plan.lakeSQL = mq.lakeSQL
		plan.memSQL = mq.memSQL
		plan.combinedSQL = ""
		plan.memTables = mq.memTables
		timeSlice = shouldSplitLakeAndMem(sql, baseSQL, orderByClause, limitClause)
		return plan, true, timeSlice
	}
	plan.mode = "single_union"
	plan.lakeSQL = mq.lakeSQL
	plan.memSQL = mq.memSQL
	plan.combinedSQL = mq.combinedSQL
	plan.memTables = mq.memTables
	return plan, false, false
}

func (n *Node) buildMemoryUnionQueries(sql string) memoryUnionQueries {
	out := memoryUnionQueries{lakeSQL: sql}
	copyBuffers := n.bufferCopyEnabled()
	if n.sharedDB == nil && !copyBuffers {
		return out
	}
	upper := strings.ToUpper(strings.TrimSpace(sql))
	isSelect := strings.HasPrefix(upper, "SELECT")
	isCTE := strings.HasPrefix(upper, "WITH")
	if !isSelect && !isCTE {
		return out
	}

	marker := ".main.hep_proto_"
	markerIdx := strings.Index(sql, marker)
	if markerIdx == -1 {
		return out
	}

	lakeStart := markerIdx
	for lakeStart > 0 {
		ch := sql[lakeStart-1]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '(' || ch == ',' {
			break
		}
		lakeStart--
	}
	lakeName := sql[lakeStart:markerIdx]
	suffixStart := markerIdx + len(marker)
	suffixEnd := suffixStart
	for suffixEnd < len(sql) {
		ch := sql[suffixEnd]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == ',' || ch == ')' || ch == ';' {
			break
		}
		suffixEnd++
	}
	tableSuffix := sql[suffixStart:suffixEnd]
	memTableA := "mem_hep_proto_" + tableSuffix + "_a"
	memTableB := "mem_hep_proto_" + tableSuffix + "_b"
	out.memTables = []string{memTableA, memTableB}
	if copyBuffers {
		// Copies of the writer buffers live in the node DuckDB's own catalog.
		memTableA = stagedBufferCatalog + memTableA
		memTableB = stagedBufferCatalog + memTableB
	}
	lakeTableFQN := sql[lakeStart:suffixEnd]

	// Aggregate/GROUP BY/DISTINCT results cannot be unioned row-wise (each
	// branch would emit its own aggregate row — e.g. three count(*) rows), and
	// CTE queries cannot be wrapped as UNION operands. For both, substitute
	// the table reference in place with a derived UNION of the lake table and
	// the two memory buffers so the query runs once with correct semantics.
	if isCTE || sqlIsAggregateShape(sql) {
		tableName := "hep_proto_" + tableSuffix
		derived := "(SELECT * FROM " + lakeTableFQN +
			" UNION ALL SELECT * FROM " + memTableA +
			" UNION ALL SELECT * FROM " + memTableB + ")"
		out.combinedSQL = replaceTableWithDerived(sql, lakeTableFQN, derived, tableName)
		out.ok = true
		return out
	}

	orderByClause, limitClause, baseSQL := extractOrderLimit(sql)
	memSQLA := strings.Replace(baseSQL, lakeTableFQN, memTableA, 1)
	memSQLB := strings.Replace(baseSQL, lakeTableFQN, memTableB, 1)
	for _, memSQL := range []*string{&memSQLA, &memSQLB} {
		*memSQL = strings.Replace(*memSQL, "'"+lakeName+"' AS storage_lake", "'memory' AS storage_lake", 1)
		for _, vol := range n.volumes {
			*memSQL = strings.Replace(*memSQL, "'"+vol.Name+"' AS storage_volume", "'buffer' AS storage_volume", 1)
		}
	}

	memUnion := "SELECT * FROM (" + memSQLA + " UNION ALL " + memSQLB + ") _m"
	combined := "SELECT * FROM (" + baseSQL + " UNION ALL " + memSQLA + " UNION ALL " + memSQLB + ") _u"
	if orderByClause != "" {
		memUnion += " " + orderByClause
		combined += " " + orderByClause
	}
	if limitClause != "" {
		memUnion += " " + limitClause
		combined += " " + limitClause
	}
	out.memSQL = memUnion
	out.combinedSQL = combined
	out.ok = true
	return out
}

// sqlHasNonTimestampFilter reports whether the WHERE clause carries predicates
// beyond the two timestamp range bounds (e.g. session_id/cid/method LIKE/=/IN).
//
// Time-slicing only helps the "fat" top-N case: an unfiltered `SELECT *` over a
// long range materialises huge wide result sets, so slicing + early exit bounds
// memory and stays fast. A *filtered* query is the opposite — it returns few
// rows (no memory risk) but a non-prunable filter (LIKE '%…%') forces a full
// scan, and slicing it into N tiny per-window scans multiplies the catalog/
// Parquet open overhead and runs them serially, which times out. Such queries
// must run as a single efficient scan per window instead.
func sqlHasNonTimestampFilter(baseSQL string) bool {
	lower := strings.ToLower(baseSQL)
	wi := strings.Index(lower, " where ")
	if wi == -1 {
		return false
	}
	where := baseSQL[wi+len(" where "):]
	where = sqlTimestampFromRegexp.ReplaceAllString(where, " ")
	where = sqlTimestampToRegexp.ReplaceAllString(where, " ")
	where = strings.NewReplacer("(", " ", ")", " ").Replace(where)
	for _, tok := range strings.Fields(where) {
		switch strings.ToLower(tok) {
		case "and", "or":
			continue
		default:
			return true // a real predicate beyond the timestamp bounds
		}
	}
	return false
}

func shouldSplitLakeAndMem(sql, baseSQL, orderByClause, limitClause string) bool {
	if !sqlSplitSafeForTimestampTopN(sql, baseSQL, orderByClause, limitClause) {
		return false
	}
	if sqlHasNonTimestampFilter(baseSQL) {
		return false // filtered: run a single efficient scan, do not slice
	}
	rangeMs, ok := memorySplitRangeMs(sql)
	return ok && rangeMs > memorySplitThresholdMs
}

func (n *Node) runSharedSelectWithMemoryPolicy(ctx context.Context, db *sql.DB, sql string) ([]map[string]interface{}, []string, sharedQueryPlanLog, error) {
	plan, mergeSeparately, timeSlice := n.planSharedSelect(sql)
	if plan.mode != "no_mem_union" && n.bufferCopyEnabled() {
		n.bufferMu.Lock()
		defer n.bufferMu.Unlock()
		cleanup, err := n.stageBufferTables(ctx, db, plan.memTables, sql)
		if err != nil {
			logger.Warn("Node: could not copy writer buffers into the sandboxed DuckDB; searching the lake only", "error", err)
			plan = sharedQueryPlanLog{mode: "no_mem_union", lakeSQL: sql, combinedSQL: sql}
			mergeSeparately, timeSlice = false, false
		} else {
			defer cleanup()
		}
	}
	if !mergeSeparately {
		query := sql
		if plan.mode == "single_union" {
			query = plan.combinedSQL
		}
		data, cols, err := runSelectQuery(ctx, db, query)
		return data, cols, plan, err
	}
	limitN := extractSQLLimit(sql)
	var lakeData []map[string]interface{}
	var lakeCols []string
	var err error
	if timeSlice {
		// Long unfiltered SELECT * : the lake sub-query OOMs on payload-heavy
		// SIP rows under a small memory_limit. search.lake_topn_strategy
		// picks how to run it. Filtered and short searches skip this and keep
		// ORDER BY / LIMIT on the lake statement.
		switch n.lakeTopNStrategy() {
		case lakeTopNFull:
			plan.mode = "split_lake_and_mem:full"
			lakeData, lakeCols, err = runSelectQuery(ctx, db, plan.lakeSQL)
		case lakeTopNChunked:
			plan.mode = "split_lake_and_mem:chunked"
			if fromMs, toMs, ok := memorySplitBoundsMs(plan.lakeSQL); ok {
				lakeData, lakeCols, plan.lakeChunks, err = n.runLakeSplitByTime(
					ctx, db, plan.lakeSQL, fromMs, toMs, n.lakeChunkMs(), limitN)
			} else {
				lakeData, lakeCols, err = runSelectQuery(ctx, db, plan.lakeSQL)
			}
		default: // lakeTopNStream (default)
			plan.mode = "split_lake_and_mem:stream"
			streamSQL := stripOrderByForStream(plan.lakeSQL)
			plan.lakeSQL = streamSQL
			lakeData, lakeCols, err = runSelectQuery(ctx, db, streamSQL)
			if err == nil {
				// We dropped ORDER BY to keep DuckDB memory flat, so the rows come
				// back in arbitrary scan order. Re-sort newest-first in Go before
				// returning so the result ordering still matches the request.
				lakeData = sortRowsByTimestampDescLimit(lakeData, limitN)
			}
		}
	} else {
		lakeData, lakeCols, err = runSelectQuery(ctx, db, plan.lakeSQL)
	}
	if err != nil {
		return nil, nil, plan, fmt.Errorf("lake query: %w", err)
	}
	memData, memCols, err := runSelectQuery(ctx, db, plan.memSQL)
	if err != nil {
		return nil, nil, plan, fmt.Errorf("memory query: %w", err)
	}
	merged, cols := mergeSelectResults(lakeData, memData, lakeCols, memCols, limitN)
	return merged, cols, plan, nil
}

func (n *Node) querySelectMerged(ctx context.Context, sharedSQL string, sharedDB *sql.DB, tieredSQL string, tieredDB *sql.DB, originalSQL string) ([]map[string]interface{}, []string, error) {
	rows1, err := queryUserSQL(ctx, sharedDB, sharedSQL)
	if err != nil {
		return nil, nil, fmt.Errorf("shared query: %w", err)
	}
	defer rows1.Close()
	data1, cols1, err := scanAllSQLRows(rows1)
	if err != nil {
		return nil, nil, err
	}

	rows2, err := queryUserSQL(ctx, tieredDB, tieredSQL)
	if err != nil {
		return nil, nil, fmt.Errorf("tiered query: %w", err)
	}
	defer rows2.Close()
	data2, cols2, err := scanAllSQLRows(rows2)
	if err != nil {
		return nil, nil, err
	}

	limit := extractSQLLimit(originalSQL)
	merged, cols := mergeSelectResults(data1, data2, cols1, cols2, limit)
	return merged, cols, nil
}

func (n *Node) tieredQueryDBForRead() *sql.DB {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.tieredQueryDB
}

// handleQuery handles POST /query requests
func (n *Node) handleQuery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req QueryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, QueryResponse{
			Success: false,
			Error:   "Invalid request body",
		})
		return
	}

	if req.SQL == "" {
		writeJSON(w, http.StatusBadRequest, QueryResponse{
			Success: false,
			Error:   "SQL query is required",
		})
		return
	}

	// Deny DML/DDL and filesystem/network table functions (GHSA-rm5w-rqr7-2h54).
	// Coordinator writes (PCAP import INSERT) go to POST /exec, not /query.
	if err := sqlvalidator.ValidateRawSQL(req.SQL); err != nil {
		writeJSON(w, http.StatusBadRequest, QueryResponse{
			Success: false,
			Error:   "SQL validation failed: " + err.Error(),
		})
		return
	}

	// Rewrite query for tiered storage (UNION ALL across volumes).
	rewrittenSQL := n.rewriteQueryForVolumes(req.SQL)
	logger.Info("Node: handleQuery", "sql_chars", len(req.SQL))
	logger.Debug("Node: handleQuery", "sql", req.SQL, "original", req.SQL, "rewritten", rewrittenSQL)

	db := n.queryDB()

	// /query reads. The validator accepts only statements that return rows,
	// and the rewrite keeps them such. This path used to pass anything else
	// to Exec; a statement that gets here now is refused, so a gap in the
	// validator does not become a write. Writes of the coordinator go to
	// POST /exec.
	if !shouldUseSQLQuery(rewrittenSQL) {
		logger.Error("Node: handleQuery refused a statement that returns no rows", "sql_chars", len(req.SQL))
		writeJSON(w, http.StatusBadRequest, QueryResponse{
			Success: false,
			Error:   "SQL validation failed: /query runs only statements that return rows",
		})
		return
	}

	sharedResults, sharedCols, sharedPlan, err := n.runSharedSelectWithMemoryPolicy(r.Context(), db, rewrittenSQL)
	logger.Info("Node: handleQuery execution plan", "mode", sharedPlan.mode, "lake_chunks", sharedPlan.lakeChunks)
	logger.Debug("Node: handleQuery execution plan",
		"mode", sharedPlan.mode,
		"lake_sql", sharedPlan.lakeSQL,
		"mem_sql", sharedPlan.memSQL,
		"combined_sql", sharedPlan.combinedSQL,
	)
	if err != nil {
		logger.Error("Node: Query failed",
			"sql", req.SQL,
			"mode", sharedPlan.mode,
			"lake_sql", sharedPlan.lakeSQL,
			"mem_sql", sharedPlan.memSQL,
			"combined_sql", sharedPlan.combinedSQL,
			"error", err)
		writeJSON(w, http.StatusOK, QueryResponse{
			Success: false,
			Error:   err.Error(),
		})
		return
	}

	results := sharedResults
	columns := sharedCols
	tieredUnion, tieredOk := n.tryBuildVolumeUnionSQL(req.SQL)
	tieredDB := n.tieredQueryDBForRead()
	if tieredOk && tieredDB != nil {
		tieredResults, tieredCols, terr := runSelectQuery(r.Context(), tieredDB, tieredUnion)
		if terr != nil {
			n.warnColdTieredQuery(terr)
		} else {
			n.noteColdTieredQueryOK()
			if sqlIsAggregateShape(req.SQL) {
				// Aggregate rows cannot be merged across DuckDB instances (the
				// uuid/timestamp dedup keys collapse them). The tiered union
				// already spans hot+cold with correct aggregate semantics, and
				// the hot tier shares the writer's catalog, so it covers all
				// committed data; only unflushed memory-buffer rows are
				// excluded from aggregates.
				results, columns = tieredResults, tieredCols
			} else if len(sharedResults) == 0 {
				// Shared query returned no rows (e.g. historical range where
				// the hot catalog is empty). Use the tiered query directly so
				// that cold data is always included — fixing issue #870 where
				// Form search returned 0 rows for historical ranges.
				results, columns = tieredResults, tieredCols
			} else {
				// Merge shared (hot+memory) with tiered (hot+cold). Hot data
				// may appear twice; the limit trim at the end keeps the most
				// recent rows and drops late duplicates.
				limit := extractSQLLimit(req.SQL)
				if sqlOrderByTimestampAscRegexp.MatchString(req.SQL) {
					results, columns = mergeSelectResults(results, tieredResults, columns, tieredCols, 0)
					results = sortMergedRowsForQueryOrder(results, req.SQL, limit)
				} else {
					results, columns = mergeSelectResults(results, tieredResults, columns, tieredCols, limit)
				}
			}
		}
		logger.Info("Node: handleQuery: returning merged results", "rows", len(results), "columns", fmt.Sprintf("%v", columns))
		writeJSON(w, http.StatusOK, QueryResponse{
			Success: true,
			Data:    results,
			Count:   len(results),
		})
		return
	}

	logger.Info("Node: handleQuery: returning results", "rows", len(results), "columns", fmt.Sprintf("%v", columns))

	writeJSON(w, http.StatusOK, QueryResponse{
		Success: true,
		Data:    results,
		Count:   len(results),
	})
}

// ExecInsertRequest is the POST /exec body. Raw SQL is rejected; the node
// builds a parameterized INSERT from an allowlisted DuckLake schema.
type ExecInsertRequest struct {
	SQL       string          `json:"sql"`
	ProtoType uint32          `json:"proto_type"`
	SubType   string          `json:"sub_type"`
	Rows      [][]interface{} `json:"rows"`
}

const maxExecInsertRows = 512

func (n *Node) execLakeName() string {
	if n.config != nil && n.config.DuckLake.LakeName != "" {
		return n.config.DuckLake.LakeName
	}
	return "homer_lake"
}

// handleExec handles POST /exec for coordinator-generated writes (PCAP import).
// /query stays read-only (GHSA-rm5w-rqr7-2h54). This path never executes a
// client-supplied SQL string: table/columns come from GetTableSchemas, values
// are bound parameters.
func (n *Node) handleExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req ExecInsertRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, QueryResponse{
			Success: false,
			Error:   "Invalid request body",
		})
		return
	}

	if strings.TrimSpace(req.SQL) != "" {
		writeJSON(w, http.StatusBadRequest, QueryResponse{
			Success: false,
			Error:   "raw SQL is not accepted; send proto_type, sub_type, and rows",
		})
		return
	}

	if len(req.Rows) == 0 {
		writeJSON(w, http.StatusBadRequest, QueryResponse{
			Success: false,
			Error:   "rows are required",
		})
		return
	}
	if len(req.Rows) > maxExecInsertRows {
		writeJSON(w, http.StatusBadRequest, QueryResponse{
			Success: false,
			Error:   fmt.Sprintf("too many rows (max %d)", maxExecInsertRows),
		})
		return
	}

	key := ducklake.TableKey{ProtoType: req.ProtoType, SubType: req.SubType}
	query, args, err := ducklake.BuildParameterizedInsert(n.execLakeName(), key, req.Rows)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, QueryResponse{
			Success: false,
			Error:   err.Error(),
		})
		return
	}

	db := n.execDB()
	if db == nil {
		writeJSON(w, http.StatusServiceUnavailable, QueryResponse{
			Success: false,
			Error:   "storage not ready",
		})
		return
	}

	logger.Info("Node: handleExec", "proto_type", req.ProtoType, "sub_type", req.SubType, "rows", len(req.Rows))
	res, err := db.ExecContext(r.Context(), query, args...)
	if err != nil {
		err = ducklake.RedactError(err)
		logger.Error("Node: Exec failed", "error", err)
		writeJSON(w, http.StatusOK, QueryResponse{
			Success: false,
			Error:   err.Error(),
		})
		return
	}
	nAff, _ := res.RowsAffected()
	logger.Info("Node: handleExec OK", "rows_affected", nAff)
	writeJSON(w, http.StatusOK, QueryResponse{
		Success: true,
		Data:    []map[string]interface{}{},
		Count:   0,
	})
}

// prepareFlightSQLDataSQL applies node query rewrites (tiered volumes + memory union) after Grafana/sqlrewrite.
func (n *Node) prepareFlightSQLDataSQL(q string) string {
	q = n.rewriteQueryForVolumes(q)
	if !n.searchBufferEnabled() || n.bufferCopyEnabled() {
		// With copied buffers, the copy exists only while an HTTP /query runs.
		return q
	}
	mq := n.buildMemoryUnionQueries(q)
	if !mq.ok {
		return q
	}
	orderByClause, limitClause, baseSQL := extractOrderLimit(q)
	if mq.memSQL != "" && sqlTopNMergeShape(baseSQL, orderByClause, limitClause) {
		// FlightSQL prepares one statement. An outer UNION ALL with the
		// memory buffers drops the lake LIMIT early-stop. Unflushed rows
		// are merged in Go on the HTTP /query path.
		return q
	}
	return mq.combinedSQL
}

// duckLakeCatalogForQuery returns the DuckLake catalog name used in rewritten SQL FROM clauses.
// When the node shares the writer's DuckDB (SetSharedDB in main.go), queries run on the writer
// connection, which attaches exactly node.ducklake.lake_name (the writer's DuckLake manager).
// configureDuckLake on the node's own DB may still register baseLake+"_"+volume.Name for
// non-"default" volume labels, so vol.LakeName can differ from the catalog on sharedDB.
func (n *Node) duckLakeCatalogForQuery(vol VolumeInfo) string {
	if n.sharedDB != nil && len(n.volumes) == 1 {
		return n.config.DuckLake.LakeName
	}
	return vol.LakeName
}

// rewriteQueryForVolumes rewrites SQL query to use UNION ALL across all tiered storage volumes
// Example: "SELECT * FROM homer_lake.main.hep_proto_1 WHERE date = '2026-01-30'"
// Becomes: "SELECT * FROM homer_lake_hot.main.hep_proto_1 WHERE date = '2026-01-30'
//
//	UNION ALL SELECT * FROM homer_lake_cold.main.hep_proto_1 WHERE date = '2026-01-30'"
//
// When SetSharedDB is used (writer connection), this returns sql unchanged; the
// tiered UNION is executed separately on tieredQueryDB — see handleQuery.
func (n *Node) rewriteQueryForVolumes(sql string) string {
	// Skip if single volume or no volumes configured
	if len(n.volumes) <= 1 {
		if len(n.volumes) == 1 {
			baseLakeName := n.config.DuckLake.LakeName
			if strings.Contains(sql, baseLakeName+".main.") {
				cat := n.duckLakeCatalogForQuery(n.volumes[0])
				rewritten := strings.ReplaceAll(sql, baseLakeName+".main.", cat+".main.")
				return addStorageColumnsToQuery(rewritten, cat, n.volumes[0].Name)
			}
		}
		return sql
	}

	// Writer shares ducklakeManager's DuckDB with the node (SetSharedDB). That
	// connection only attaches storage.ducklake.lake_name (e.g. homer_lake).
	// Tiered volume catalogs (homer_lake_hot, homer_lake_cold) live on a
	// separate sql.DB inside TieredStorageManager — rewriting to suffixed
	// names here causes Binder Error: catalog does not exist.
	if n.sharedDB != nil {
		return sql
	}

	if u, ok := n.tryBuildVolumeUnionSQL(sql); ok {
		return u
	}
	return sql
}

// duckDBForTieredTablePresence returns the DuckDB connection on which
// tryBuildVolumeUnionSQL output will be executed for information_schema checks:
// merged writer+tiered path uses tieredQueryDB; standalone multi-volume rewrites use n.db.
func (n *Node) duckDBForTieredTablePresence() *sql.DB {
	if n.sharedDB != nil {
		if td := n.tieredQueryDBForRead(); td != nil {
			return td
		}
	}
	return n.db
}

func tieredSQLIdentLiteral(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// tieredTableExists reports whether main.<tableName> exists in lake <lakeName> on db.
// lakeName and tableName are taken from the user query, so they are bound
// parameters rather than interpolated (CodeQL go/sql-injection, alert 49).
func tieredTableExists(db *sql.DB, lakeName, tableName string) bool {
	if db == nil {
		return false
	}
	const q = `
		SELECT COUNT(*) FROM information_schema.tables
		WHERE table_catalog = ?
		  AND table_schema = 'main'
		  AND table_name = ?
	`
	var count int
	if err := db.QueryRow(q, lakeName, tableName).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

// lakeTableRef is one base-catalog table mention in a query.
// main is true for catalog.main.table; false for the two-part catalog.table form.
type lakeTableRef struct {
	name string
	main bool
}

func (r lakeTableRef) fqn(base string) string {
	if r.main {
		return base + ".main." + r.name
	}
	return base + "." + r.name
}

func (r lakeTableRef) qualified(catalog string) string {
	if r.main {
		return catalog + ".main." + r.name
	}
	return catalog + "." + r.name
}

type resolvedVolume struct {
	info VolumeInfo
	cat  string
}

// resolveVolumeCatalogs picks the catalog name that is actually attached on db.
// The node labels volumes homer_lake_<name>, but a hot volume still on the
// legacy writer catalog is attached as homer_lake (sipcapture/homer#1081).
// That base name is used for at most one volume, so cold does not re-read hot.
func (n *Node) resolveVolumeCatalogs(db *sql.DB) []resolvedVolume {
	base := ""
	if n.config != nil {
		base = n.config.DuckLake.LakeName
	}
	baseClaimed := false
	out := make([]resolvedVolume, 0, len(n.volumes))
	for _, vol := range n.volumes {
		cat := n.duckLakeCatalogForQuery(vol)
		if db != nil && !tieredCatalogAttached(db, cat) {
			if base != "" && cat != base && !baseClaimed && tieredCatalogAttached(db, base) {
				baseClaimed = true
				cat = base
			} else {
				continue
			}
		}
		out = append(out, resolvedVolume{info: vol, cat: cat})
	}
	return out
}

func tieredCatalogAttached(db *sql.DB, name string) bool {
	if db == nil || name == "" {
		return false
	}
	q := fmt.Sprintf(
		`SELECT COUNT(*) FROM information_schema.schemata WHERE catalog_name = '%s'`,
		tieredSQLIdentLiteral(name),
	)
	var count int
	if err := db.QueryRow(q).Scan(&count); err != nil {
		return false
	}
	return count > 0
}

func isSQLIdentByte(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func isSQLIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func leadingSQLIdent(s string) (string, int) {
	if s == "" || !isSQLIdentStart(s[0]) {
		return "", 0
	}
	j := 1
	for j < len(s) && isSQLIdentByte(s[j]) {
		j++
	}
	return s[:j], j
}

// scanLakeTableRefs lists distinct base-catalog table references outside
// string literals, in source order. Three-part names (catalog.main.table)
// and two-part names (catalog.table) are both included.
func scanLakeTableRefs(sql, base string) []lakeTableRef {
	if base == "" {
		return nil
	}
	prefix := base + "."
	var refs []lakeTableRef
	seen := map[string]bool{}
	inStr := false
	for i := 0; i < len(sql); {
		if sql[i] == '\'' {
			if inStr && i+1 < len(sql) && sql[i+1] == '\'' {
				i += 2
				continue
			}
			inStr = !inStr
			i++
			continue
		}
		if inStr || i+len(prefix) > len(sql) || !strings.HasPrefix(sql[i:], prefix) || (i > 0 && isSQLIdentByte(sql[i-1])) {
			i++
			continue
		}
		rest := sql[i+len(prefix):]
		ident, n := leadingSQLIdent(rest)
		if n == 0 {
			i++
			continue
		}
		table := ident
		main := false
		consumed := n
		if ident == "main" && n < len(rest) && rest[n] == '.' {
			if t2, n2 := leadingSQLIdent(rest[n+1:]); n2 > 0 {
				table = t2
				main = true
				consumed = n + 1 + n2
			}
		}
		if table != "" && table != "main" {
			key := table
			if main {
				key = "main." + table
			}
			if !seen[key] {
				seen[key] = true
				refs = append(refs, lakeTableRef{name: table, main: main})
			}
		}
		i += len(prefix) + consumed
	}
	return refs
}

// tryBuildVolumeUnionSQL rewrites every <baseLake>.main.<table> and
// <baseLake>.<table> reference so each reads from every configured volume.
// The reference is replaced in place with a derived table that UNION ALLs
// the per-volume catalogs, aliased back to the table name so column
// references keep resolving.
//
// Unlike unioning whole queries, this substitution preserves the statement
// shape: the result still starts with SELECT/WITH (passes the read-only SQL
// validators), works inside CTEs, and keeps aggregate/GROUP BY/ORDER BY
// semantics correct because they run once over the combined rows.
//
// Every table in the statement is rewritten. Leaving a later
// homer_lake.main.<table> in place makes the tiered DuckDB raise
// Catalog "homer_lake" does not exist on each poll (sipcapture/homer#1081).
// A table missing from every volume aborts the rewrite, so the statement is
// not sent with a leftover base-catalog name. A volume that lacks one table
// is skipped when another volume still has it.
func (n *Node) tryBuildVolumeUnionSQL(sql string) (string, bool) {
	if len(n.volumes) <= 1 || n.config == nil {
		return "", false
	}

	upperSQL := strings.ToUpper(strings.TrimSpace(sql))
	if !strings.HasPrefix(upperSQL, "SELECT") && !strings.HasPrefix(upperSQL, "WITH") {
		return "", false
	}

	baseLakeName := n.config.DuckLake.LakeName
	refs := scanLakeTableRefs(sql, baseLakeName)
	if len(refs) == 0 {
		return "", false
	}
	// Longer names first so hep_proto_1_call is not rewritten inside
	// hep_proto_1_call_extra.
	sort.SliceStable(refs, func(i, j int) bool {
		return len(refs[i].fqn(baseLakeName)) > len(refs[j].fqn(baseLakeName))
	})

	// When the query already carries storage_* labels (a node-side rewrite ran
	// before us), skip adding them in the branches to avoid duplicate columns.
	addStorageCols := !strings.Contains(strings.ToLower(sql), "storage_lake")
	presenceDB := n.duckDBForTieredTablePresence()
	vols := n.resolveVolumeCatalogs(presenceDB)
	if len(vols) == 0 {
		return "", false
	}

	for _, ref := range refs {
		var branches []string
		for _, vol := range vols {
			if presenceDB != nil && !tieredTableExists(presenceDB, vol.cat, ref.name) {
				continue
			}
			branch := "SELECT *"
			if addStorageCols {
				branch += fmt.Sprintf(", %s AS storage_lake, %s AS storage_volume",
					sqlStringLiteral(vol.cat), sqlStringLiteral(vol.info.Name))
			}
			branch += " FROM " + ref.qualified(vol.cat)
			branches = append(branches, branch)
		}
		// No volume has this table. Rewriting the others would leave this
		// homer_lake reference in the statement and the tiered query would
		// fail on every poll.
		if len(branches) == 0 {
			return "", false
		}
		// BY NAME: hot and cold may disagree on columns while a schema
		// change propagates (a column added by an upgrade reaches cold only
		// with the next partition move). A positional UNION then fails and
		// the whole cold tier vanishes from results (sipcapture/homer#1188);
		// BY NAME fills the missing column with NULL instead.
		derived := "(" + strings.Join(branches, " UNION ALL BY NAME ") + ")"
		sql = replaceTableWithDerived(sql, ref.fqn(baseLakeName), derived, ref.name)
	}
	return sql, true
}

// warnColdTieredQuery logs a cold-tiered failure once per distinct message.
// The same binder error on every API poll stays quiet until a cold query
// succeeds or the error text changes (sipcapture/homer#1081).
func (n *Node) warnColdTieredQuery(err error) {
	if n == nil || err == nil {
		return
	}
	msg := err.Error()
	n.coldTierWarnMu.Lock()
	if n.coldTierWarn == msg {
		n.coldTierWarnMu.Unlock()
		return
	}
	n.coldTierWarn = msg
	n.coldTierWarnMu.Unlock()

	n.mu.RLock()
	volumes := len(n.volumes)
	tieredSet := n.tieredQueryDB != nil
	sharedSet := n.sharedDB != nil
	n.mu.RUnlock()
	logger.Warn("Node: cold tiered query failed; further identical failures will not be logged until a cold query succeeds",
		"error", err,
		"volumes", volumes, "tieredDB_set", tieredSet, "sharedDB_set", sharedSet)
}

func (n *Node) noteColdTieredQueryOK() {
	if n == nil {
		return
	}
	n.coldTierWarnMu.Lock()
	n.coldTierWarn = ""
	n.coldTierWarnMu.Unlock()
}

// sqlKeywordsAfterTableRef are keywords that may legally follow a table
// reference in a FROM clause; anything else there is an explicit alias.
var sqlKeywordsAfterTableRef = map[string]bool{
	"AS":    false, // handled separately: AS always introduces an alias
	"WHERE": true, "ORDER": true, "GROUP": true, "LIMIT": true, "OFFSET": true,
	"UNION": true, "EXCEPT": true, "INTERSECT": true, "HAVING": true,
	"JOIN": true, "LEFT": true, "RIGHT": true, "INNER": true, "OUTER": true,
	"FULL": true, "CROSS": true, "NATURAL": true, "ON": true, "USING": true,
	"QUALIFY": true, "WINDOW": true, "SEMI": true, "ANTI": true, "ASOF": true,
}

// sqlHasExplicitAliasAfter reports whether the text following a table
// reference starts with an alias (either "AS name" or a bare identifier that
// is not a clause keyword).
func sqlHasExplicitAliasAfter(rest string) bool {
	i := 0
	for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == '\n') {
		i++
	}
	if i >= len(rest) {
		return false
	}
	ch := rest[i]
	isIdentStart := ch == '_' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
	if !isIdentStart {
		return false
	}
	j := i
	for j < len(rest) {
		c := rest[j]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			j++
			continue
		}
		break
	}
	word := strings.ToUpper(rest[i:j])
	if word == "AS" {
		return true
	}
	isClauseKeyword, known := sqlKeywordsAfterTableRef[word]
	return !(known && isClauseKeyword)
}

// indexOutsideString returns the next ident that is not inside a SQL string
// and is not a prefix of a longer identifier.
func indexOutsideString(sql, ident string) int {
	if ident == "" {
		return -1
	}
	inStr := false
	for i := 0; i < len(sql); {
		if sql[i] == '\'' {
			if inStr && i+1 < len(sql) && sql[i+1] == '\'' {
				i += 2
				continue
			}
			inStr = !inStr
			i++
			continue
		}
		if !inStr && strings.HasPrefix(sql[i:], ident) && (i == 0 || !isSQLIdentByte(sql[i-1])) {
			end := i + len(ident)
			if end >= len(sql) || !isSQLIdentByte(sql[end]) {
				return i
			}
		}
		i++
	}
	return -1
}

// replaceTableWithDerived substitutes every occurrence of tableFQN with the
// derived-table expression, appending "AS <alias>" only where the original
// query does not already alias the table reference. Matches inside string
// literals are left alone.
func replaceTableWithDerived(sql, tableFQN, derived, alias string) string {
	var b strings.Builder
	rest := sql
	for {
		idx := indexOutsideString(rest, tableFQN)
		if idx == -1 {
			b.WriteString(rest)
			return b.String()
		}
		b.WriteString(rest[:idx])
		rest = rest[idx+len(tableFQN):]
		// homer_lake.main.t.col is a column of t. The union needs an alias
		// inside the parentheses so .col still binds: ((union) AS t).col.
		if len(rest) > 0 && rest[0] == '.' {
			b.WriteString("(" + derived + " AS " + alias + ")")
			continue
		}
		b.WriteString(derived)
		if !sqlHasExplicitAliasAfter(rest) {
			b.WriteString(" AS " + alias)
		}
	}
}

// addMemoryUnion rewrites a SELECT query to include unflushed rows from the
// in-memory buffer table via UNION ALL. This gives real-time visibility into
// data that has been received but not yet flushed to DuckLake Parquet files.
//
// Only active when the node uses the writer's shared DuckDB connection
// (sharedDB != nil), because the memory tables live in that DuckDB instance.
//
// Input:  SELECT *, ... FROM homer_lake.main.hep_proto_1_call WHERE <cond> ORDER BY ts DESC LIMIT 50
// Output: SELECT * FROM (
//
//	SELECT *, ... FROM homer_lake.main.hep_proto_1_call WHERE <cond>
//	UNION ALL
//	SELECT *, 'memory' AS storage_lake, 'buffer' AS storage_volume FROM mem_hep_proto_1_call_a WHERE <cond>
//	UNION ALL
//	SELECT *, 'memory' AS storage_lake, 'buffer' AS storage_volume FROM mem_hep_proto_1_call_b WHERE <cond>
//
// ) _u ORDER BY ts DESC LIMIT 50
func (n *Node) addMemoryUnion(sql string) string {
	mq := n.buildMemoryUnionQueries(sql)
	if !mq.ok {
		return sql
	}
	return mq.combinedSQL
}

// extractOrderLimit splits a SQL query into the base query, ORDER BY clause,
// and LIMIT clause. It handles the common pattern used by buildSearchSQLV4.
func extractOrderLimit(sql string) (orderBy, limit, base string) {
	upper := strings.ToUpper(sql)

	// Find last ORDER BY (case-insensitive)
	orderIdx := strings.LastIndex(upper, "ORDER BY")

	if orderIdx == -1 {
		// No ORDER BY — check for standalone LIMIT
		limitIdx := strings.LastIndex(upper, "LIMIT")
		if limitIdx == -1 {
			return "", "", sql
		}
		base = strings.TrimSpace(sql[:limitIdx])
		limit = strings.TrimSpace(sql[limitIdx:])
		return "", limit, base
	}

	// Everything before ORDER BY is the base
	base = strings.TrimSpace(sql[:orderIdx])
	tail := sql[orderIdx:] // "ORDER BY timestamp DESC LIMIT 50"
	tailUpper := strings.ToUpper(tail)

	// Find LIMIT in the tail
	limitIdx := strings.LastIndex(tailUpper, "LIMIT")
	if limitIdx == -1 {
		return strings.TrimSpace(tail), "", base
	}

	orderBy = strings.TrimSpace(tail[:limitIdx])
	limit = strings.TrimSpace(tail[limitIdx:])
	return orderBy, limit, base
}

// handleHealth handles GET /health requests
func (n *Node) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status": "ok",
		"module": "node",
	})
}

// handleVacuum runs DuckLake maintenance: expire snapshots, merge files, cleanup
func (n *Node) handleVacuum(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Duration only. The value is rendered as integer seconds inside the CALL,
	// so a quote or semicolon cannot start another statement (GHSA-q7c2-m23h-43g9).
	expireOlderThan, expireSeconds, err := parseExpireOlderThan(r.URL.Query().Get("expire_older_than"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{
			"success": false,
			"error":   err.Error(),
		})
		return
	}

	// Prevent reconnect from closing this handle, without holding the query
	// mutex during potentially long object-storage maintenance.
	n.refreshMu.Lock()
	defer n.refreshMu.Unlock()
	n.mu.RLock()
	rawDB := n.db
	volumes := append([]VolumeInfo(nil), n.volumes...)
	stateless := n.config != nil && n.config.DuckLake.Stateless
	n.mu.RUnlock()
	if rawDB == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"success": false,
			"error":   "database not initialized",
		})
		return
	}

	paths := make([]string, 0, len(volumes))
	for _, vol := range volumes {
		if vol.CatalogType == ducklake.CatalogPostgres || ducklake.IsPostgresCatalogPath(vol.CatalogPath) {
			paths = append(paths, vol.CatalogPath)
		}
	}
	lease, acquired, lockErr := ducklake.AcquireMaintenance(r.Context(), stateless, ducklake.CatalogPostgres, paths...)
	if lockErr != nil || !acquired {
		status := http.StatusConflict
		message := "catalog maintenance is already running"
		if lockErr != nil {
			status = http.StatusServiceUnavailable
			message = lockErr.Error()
		}
		writeJSON(w, status, map[string]interface{}{"success": false, "error": message})
		return
	}
	defer lease.Release()
	db := maintenancelock.DB{Raw: rawDB, Lease: lease}
	var allResults []map[string]interface{}
	start := time.Now()
	success := true
	for _, vol := range volumes {
		if err := lease.Check(); err != nil {
			success = false
			break
		}
		results := n.vacuumVolumeSQL(db, vol.LakeName, expireSeconds)
		for _, step := range results {
			if _, failed := step["error"]; failed {
				success = false
			}
		}
		allResults = append(allResults, map[string]interface{}{"volume": vol.Name, "lake": vol.LakeName, "results": results})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": success, "volumes_count": len(volumes), "expire_older_than": expireOlderThan, "duration_ms": time.Since(start).Milliseconds(), "results": allResults,
	})
}

// vacuumVolumeSQL runs maintenance through a caller-owned guarded handle.
func (n *Node) vacuumVolumeSQL(db maintenancelock.SQL, lakeName string, expireSeconds int64) []map[string]interface{} {
	steps := []struct{ name, query string }{
		{"expire_snapshots", expireSnapshotsSQL(lakeName, expireSeconds)},
		{"merge_adjacent_files", fmt.Sprintf("CALL ducklake_merge_adjacent_files('%s')", lakeName)},
		{"cleanup_old_files", fmt.Sprintf("CALL ducklake_cleanup_old_files('%s', cleanup_all => true)", lakeName)},
		{"delete_orphaned_files", fmt.Sprintf("CALL ducklake_delete_orphaned_files('%s', cleanup_all => true)", lakeName)},
	}
	results := make([]map[string]interface{}, 0, len(steps)+1)
	for _, step := range steps {
		result := map[string]interface{}{"step": step.name}
		if _, err := db.Exec(step.query); err != nil {
			err = ducklake.RedactError(err)
			slog.Warn("ducklake_"+step.name+" failed", "lake", lakeName, "error", err)
			result["error"] = err.Error()
		} else {
			result["status"] = "ok"
		}
		results = append(results, result)
	}

	// Remove empty directories left after file deletion.
	// Find the volume's data path from n.volumes.
	for _, vol := range n.volumes {
		if vol.LakeName == lakeName && vol.Path != "" {
			removed := removeEmptyDirs(filepath.Join(vol.Path, "main"))
			results = append(results, map[string]interface{}{
				"step":         "cleanup_empty_dirs",
				"status":       "ok",
				"dirs_removed": removed,
			})
			break
		}
	}

	return results
}

// removeEmptyDirs removes empty leaf directories under root (bottom-up).
// Returns the number of directories removed.
func removeEmptyDirs(root string) int {
	removed := 0

	var dirs []string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() || path == root {
			return nil
		}
		dirs = append(dirs, path)
		return nil
	})

	// Process deepest first so parents are evaluated after children.
	for i := len(dirs) - 1; i >= 0; i-- {
		entries, err := os.ReadDir(dirs[i])
		if err != nil {
			continue
		}
		if len(entries) == 0 {
			if err := os.Remove(dirs[i]); err == nil {
				removed++
			}
		}
	}

	return removed
}

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

// SetSharedDB sets an external DuckDB connection (from the writer module).
// When set, handleQuery uses this connection instead of the node's own DB,
// ensuring that newly flushed data is immediately visible to queries.
func (n *Node) SetSharedDB(db *sql.DB) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sharedDB = db
	logger.Info("Node: using shared DuckDB connection from writer module")
}

// SetTieredQueryDB sets the TieredStorageManager DuckDB used for hot/cold
// catalogs when running alongside the writer. Optional; when nil, only the
// shared writer connection is queried.
func (n *Node) SetTieredQueryDB(db *sql.DB) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.tieredQueryDB = db
	if db != nil {
		logger.Info("Node: tiered storage DuckDB wired for merged search (hot+cold)")
	}
}

// queryDB returns the best DuckDB connection for queries.
// Prefers the shared writer DB (real-time visibility) over the node's own DB.
// Takes n.mu so callers never observe a half-swapped handle during reconnect.
func (n *Node) queryDB() *sql.DB {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.sharedDB != nil {
		return n.sharedDB
	}
	return n.db
}

// IsRunning returns true if the node is running
func (n *Node) IsRunning() bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.running
}

// GetListenAddr returns the actual listen address
func (n *Node) GetListenAddr() string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.listener != nil {
		return n.listener.Addr().String()
	}
	return fmt.Sprintf("%s:%d", n.config.FlightServer.Host, n.config.FlightServer.Port)
}

// configureDuckLake configures DuckDB to use DuckLake extension
// Returns list of attached volumes for tiered storage support
func configureDuckLake(db *sql.DB, cfg *config.NodeConfig) ([]VolumeInfo, error) {
	// Apply DuckDB engine tuning before loading extensions so the
	// reader-side process honours the operator-configured memory cap
	// even during DuckLake bring-up. Same knobs as the writer side.
	// When the operator hasn't set tuning, apply sensible defaults
	// so DuckDB doesn't oversubscribe the host.
	// Same rationale as the writer: the node DB is in-memory, and in-memory
	// DuckDB cannot spill to disk without an explicit temp_directory —
	// long-range searches then die with Out of Memory at memory_limit.
	ducklake.ApplyHomerDuckDBDefaults(
		db,
		cfg.DuckLake.Tuning.Threads,
		cfg.DuckLake.Tuning.MemoryLimit,
		cfg.DuckLake.Tuning.TempDirectory,
		config.NodeCatalogPath(cfg),
		"node",
		ducklake.CatalogType(config.NodeCatalogType(cfg)),
	)

	// Install and load DuckLake extension
	_, err := db.Exec("INSTALL ducklake; LOAD ducklake;")
	if err != nil {
		return nil, fmt.Errorf("failed to install DuckLake: %w", err)
	}

	// Global S3 client (same rules as writer): path-style + trimmed endpoint for
	// s3:// default volume and any path that does not use per-volume secrets.
	if err := ducklake.ApplyDuckDBS3ClientSettings(db,
		cfg.DuckLake.S3.Region,
		cfg.DuckLake.S3.AccessKeyID,
		cfg.DuckLake.S3.SecretAccessKey,
		cfg.DuckLake.S3.Endpoint,
		cfg.DuckLake.S3.UseSSL,
		cfg.DuckLake.S3.URLStyle,
	); err != nil {
		return nil, fmt.Errorf("failed to configure S3: %w", err)
	}

	// Best-effort LOAD aws so S3 volumes can use PROVIDER credential_chain
	// (instance profile / IRSA). Static-key and local-only setups do not
	// need it; a load failure must not block startup.
	if _, err := db.Exec("LOAD aws;"); err != nil {
		logger.Warn(fmt.Sprintf("Node: failed to load aws extension (credential_chain S3 unavailable; run --install-extensions): %v", err))
	}

	// Best-effort load of the Azure extension so az:// volumes can attach.
	// Same contract as LOAD aws above: local/S3-only setups do not need it.
	ducklake.EnsureAzureCACertPath()
	if _, err := db.Exec("LOAD azure;"); err != nil {
		logger.Warn(fmt.Sprintf("Node: failed to load azure extension (Azure volumes unavailable; run --install-extensions): %v", err))
	}

	// Get volumes config (legacy: synthesize from catalog_path/data_path).
	config.EnsureNodeDuckLakeVolumes(&cfg.DuckLake)
	volumeConfigs := cfg.DuckLake.Volumes
	if len(volumeConfigs) == 0 {
		return nil, fmt.Errorf("no volumes configured in node.ducklake.volumes")
	}
	volumePaths := make([]string, 0, len(volumeConfigs))
	for _, vol := range volumeConfigs {
		volumePaths = append(volumePaths, vol.Path)
	}
	ducklake.ApplyExternalFileCachePolicy(db, cfg.DuckLake.Tuning.ExternalFileCache, volumePaths, "node")

	var volumes []VolumeInfo
	for _, vol := range volumeConfigs {
		volInfo, err := attachVolume(db, cfg.DuckLake.LakeName, vol)
		if err != nil {
			logger.Warn(fmt.Sprintf("Node: Failed to attach volume %s: %v", vol.Name, err))
			continue
		}
		volumes = append(volumes, volInfo)
		logger.Info("Node: Volume attached", "name", vol.Name, "lake", volInfo.LakeName, "path", vol.Path)
	}

	if len(volumes) == 0 {
		return nil, fmt.Errorf("no volumes could be attached")
	}

	// Verify attached catalogs are visible
	rows, err := db.Query("SELECT catalog_name FROM information_schema.schemata WHERE catalog_name != 'memory' AND catalog_name != 'system' AND catalog_name != 'temp'")
	if err == nil {
		defer rows.Close()
		var catalogs []string
		for rows.Next() {
			var name string
			if rows.Scan(&name) == nil {
				catalogs = append(catalogs, name)
			}
		}
		logger.Info("Node: DuckDB attached catalogs", "catalogs", fmt.Sprintf("%v", catalogs))
	}

	logger.Info("Node: volumes attached", "count", len(volumes))
	return volumes, nil
}

// attachVolume attaches a single storage volume as DuckLake
func attachVolume(db *sql.DB, baseLakeName string, vol config.VolumeConfig) (VolumeInfo, error) {
	// Use base lake name directly for "default" volume so queries
	// referencing homer_lake.main.table work without rewriting
	lakeName := baseLakeName
	if vol.Name != "default" {
		lakeName = baseLakeName + "_" + vol.Name
	}

	// Configure S3 secret for this volume. Shared with TSM
	// (ducklake.BuildS3SecretSQL) so empty keys on native AWS become
	// PROVIDER credential_chain + REFRESH auto instead of skipping the
	// secret (the #980 node-vs-writer split). Custom endpoints / static
	// keys keep KEY_ID/SECRET. credential_chain CREATE can fail when the
	// aws extension did not load — fall back to the default SDK chain so
	// attach still succeeds, matching the previous empty-key behaviour.
	if vol.Type == "s3" {
		secretName := fmt.Sprintf("s3_secret_%s", vol.Name)
		db.Exec(fmt.Sprintf("DROP SECRET IF EXISTS %s;", secretName))
		endpoint := ducklake.S3EndpointHost(vol.S3Endpoint)
		region := strings.TrimSpace(vol.S3Region)
		if region == "" && endpoint != "" {
			region = "us-east-1"
		}
		createSecret := ducklake.BuildS3SecretSQL(secretName, vol.S3AccessKeyID, vol.S3SecretKey, region, endpoint, vol.S3UseSSL, vol.S3URLStyle)
		if _, err := db.Exec(createSecret); err != nil {
			if ducklake.UsesS3CredentialChain(vol.S3AccessKeyID, endpoint) {
				logger.Warn(fmt.Sprintf("Node: failed to create credential_chain S3 secret for volume %s (falling back to default AWS chain; DuckDB error omitted)", vol.Name))
			} else {
				return VolumeInfo{}, fmt.Errorf("failed to create S3 secret (DuckDB error omitted to avoid leaking credentials)")
			}
		}
	}

	// Configure Azure secret for this volume if needed. Shared with the
	// writer/CLI path (ducklake.BuildAzureSecretSQL) so a CHAIN/endpoint
	// change only needs to happen in one place.
	if vol.Type == "azure" {
		secretName := fmt.Sprintf("azure_secret_%s", vol.Name)
		db.Exec(fmt.Sprintf("DROP SECRET IF EXISTS %s;", secretName))
		createSecret := ducklake.BuildAzureSecretSQL(secretName, vol.AzureAccountName, vol.AzureAccountKey, vol.AzureConnectionString, vol.AzureEndpoint)
		if _, err := db.Exec(createSecret); err != nil {
			// Do not wrap the DuckDB error: CREATE SECRET SQL contains
			// CONNECTION_STRING / AccountKey and the driver may echo it.
			return VolumeInfo{}, fmt.Errorf("failed to create Azure secret (DuckDB error omitted to avoid leaking credentials)")
		}
	}

	// Use catalog_path from volume config
	catalogPath := vol.CatalogPath
	if catalogPath == "" {
		return VolumeInfo{}, fmt.Errorf("catalog_path is required for volume %s", vol.Name)
	}

	catalogType, err := ducklake.ResolveCatalogType(ducklake.CatalogType(vol.CatalogType), catalogPath)
	if err != nil {
		return VolumeInfo{}, fmt.Errorf("volume %s: %w", vol.Name, err)
	}
	if catalogType == ducklake.CatalogSQLite {
		if err := ducklake.EnableSQLiteWALMode(catalogPath); err != nil {
			logger.Warn("Failed to enable catalog WAL", "error", err)
		}
	} else if _, err := db.Exec("LOAD postgres;"); err != nil {
		return VolumeInfo{}, fmt.Errorf("load postgres extension (run --install-extensions): %w", err)
	}
	attachSQL, err := ducklake.CatalogAttachSQL(catalogType, catalogPath, lakeName, vol.Path, vol.OverrideDataPath)
	if err != nil {
		return VolumeInfo{}, err
	}
	if _, err := db.Exec(attachSQL); err != nil {
		return VolumeInfo{}, ducklake.CatalogError(catalogPath, "node attach", err)
	}
	// Node DuckDB instances are replaced on refresh but live until process
	// exit, so the mark is never released.
	_ = ducklake.MarkCatalogAttached(catalogPath, catalogType)

	return VolumeInfo{
		Name:        vol.Name,
		LakeName:    lakeName,
		Path:        vol.Path,
		CatalogPath: catalogPath,
		CatalogType: catalogType,
	}, nil
}

// GetStats returns node statistics
func (n *Node) GetStats() map[string]interface{} {
	stats := make(map[string]interface{})
	stats["running"] = n.IsRunning()
	stats["address"] = n.GetListenAddr()
	stats["volumes_count"] = len(n.volumes)

	// Volume info
	volumeNames := make([]string, len(n.volumes))
	for i, v := range n.volumes {
		volumeNames[i] = v.Name
	}
	stats["volumes"] = volumeNames

	if n.catalog != nil {
		stats["catalog"] = n.catalog.GetStats()
	}

	return stats
}
