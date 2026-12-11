# FlightSQL Overview

Homer exposes **two different gRPC stacks** on the node:

| Listener | Port (typical) | Protocol | Typical clients |
|----------|----------------|----------|-----------------|
| `node.flight_server` | 50051 | [DuckDB Airport](https://github.com/hugr-lab/airport-go) (Arrow Flight with PATH descriptors) | DuckDB `ATTACH 'arrow_flight://…'`, pyarrow against Airport |
| `node.flightsql_server` | 50055 | **Apache Arrow FlightSQL** (`flightsql.BaseServer`) | Grafana **InfluxDB** datasource with **FlightSQL** / ADBC FlightSQL |

The coordinator REST API still talks to nodes over **HTTP** `POST /query` on `node.flight_server.port + 1`. Optional **`coordinator.flightsql_server`** (default **32010** when enabled with port `0`) is a **FlightSQL proxy** that fans out to each `coordinator.nodes[].flightsql_port` (must match the node’s FlightSQL listener).

## Listen keys

| What you want | Config | Default port |
|---|---|---|
| Node serves SQL to Grafana | `node.flightsql_server.enable: true` | `50055` |
| Coordinator proxies Grafana to nodes | `coordinator.flightsql_server.enable: true` | `32010` |
| Which node port the proxy dials | `coordinator.nodes[].flightsql_port` | `0` (unused) |

`coordinator.flightsql_port` (a bare integer under `coordinator`) is **not** a listen key. Docker's published port can show `LISTEN` via `docker-proxy` even when Homer has no FlightSQL server. Homer treats that integer as `coordinator.flightsql_server.enable=true` plus `.port=<value>` and logs a warning. Prefer the nested object.

Auth on FlightSQL is **required**. If `flightsql_server.auth_token` is empty, Homer copies `node.flight_server.auth_token` or generates one (see logs / `.homer_node_auth_token`). Grafana must use that token, not the coordinator JWT.

The Flight `Handshake` RPC does not require Bearer metadata (Grafana / GizmoSQL / ADBC send it first). Subsequent RPCs accept `Authorization: Bearer <token>`, HTTP Basic with the token as password, or the raw token.

## Tokens and restricted SQL

FlightSQL is raw SQL. The validator of that SQL is a list of things to refuse, and one value such as `repeat('x', 1000000000)` takes its size in memory of a node whatever the row limit. So the token a dashboard is given runs **restricted SQL**:

- the statement is a `SELECT` (or `WITH ... SELECT`), no `SHOW`, `DESCRIBE`, `EXPLAIN`, `PRAGMA`;
- it calls only functions of a fixed list: aggregates (`count`, `sum`, `avg`, `min`, `max`, `quantile_cont`, ...), window functions, number and time functions (`date_trunc`, `time_bucket`, `epoch_ms`, `strftime`, ...), text functions whose result is not longer than their argument (`lower`, `substr`, `split_part`, `regexp_extract`, ...) and `json_extract`, `json_extract_string`;
- no `||`, no recursive CTE, no table function, no column list after an alias (`AS t(a, b)`).

Joins, subqueries, CTEs, `GROUP BY`, `ORDER BY`, `LIMIT` and `CASE` work. A refused statement fails with `restricted SQL: function "x" is not available`.

**Coordinator proxy** (`coordinator.flightsql_server`):

| Token | SQL |
|-------|-----|
| `flightsql_server.auth_token` (shared), or no token on a proxy without one | restricted; full with `coordinator.raw_sql: "all"` |
| API token of an administrator (Settings → Auth tokens) | full |
| any other value | refused |

An API token is sent the same way: `Authorization: Bearer <token>`, or as the password of Basic. It needs `coordinator.api_settings.enable_token_access: true`. It has a name, an expiry and an owner, can be deleted alone, and stops working when its account is disabled. Every API token is made by an administrator today, so every one of them runs full SQL: give dashboards the shared token.

**Node** (`node.flightsql_server`):

| Token | SQL |
|-------|-----|
| `node.flight_server.auth_token` — the token the coordinator holds | full |
| `node.flightsql_server.auth_token`, when it is a different value | restricted; full with `node.flightsql_server.sql: "full"` |

When `node.flightsql_server.auth_token` is empty it is the same value as `node.flight_server.auth_token`, and so runs full SQL: Homer cannot tell a dashboard from the coordinator then. **To restrict a dashboard that connects to a node, set `node.flightsql_server.auth_token` to a value of its own** and give the dashboard that one. The node entry of the coordinator (`coordinator.nodes[].token`) keeps `node.flight_server.auth_token`.

## Docker Compose

`HOMER_*` environment variables **override** `homer.json`. Setting `node.flightsql_server.enable: true` in JSON has no effect while `HOMER_NODE_FLIGHTSQL_SERVER_ENABLE=false` is set. Enable via env:

```yaml
HOMER_NODE_FLIGHTSQL_SERVER_ENABLE: "true"
HOMER_NODE_FLIGHTSQL_SERVER_PORT: "50055"
# Omit AUTH_TOKEN to reuse the generated node token, or set a long random value.
# Do not use your-secret-token-here.
HOMER_COORDINATOR_NODES_0_FLIGHTSQL_PORT: "50055"
```

Publish `50055:50055/tcp` only when the process actually listens. Publishing the port without a listener makes `ss` show `LISTEN` (docker-proxy) while every FlightSQL client drops during handshake.

Airport (`grpc://host:50051`) will not complete a FlightSQL handshake. Leave TLS off in Grafana unless the FlightSQL listener it connects to has `tls_enable` set (see [TLS](#tls)).

## TLS

Both FlightSQL listeners (`node.flightsql_server` and `coordinator.flightsql_server`) serve server-certificate TLS when `tls_enable` is set. Client certificates are not requested or verified.

| Key | Default | Description |
|---|---|---|
| `tls_enable` | `false` | Serve FlightSQL gRPC over TLS |
| `tls_cert` | `""` | PEM certificate, including any intermediates |
| `tls_key` | `""` | PEM private key |

The certificate is re-read on the next TLS handshake after either file is replaced or modified, so a renewed certificate (for example a cert-manager Secret mount) is served without a restart. If the new pair fails to load, the previous certificate stays in use and a warning is logged.

The coordinator proxy dials a node's `flightsql_port` over TLS when that `coordinator.nodes[]` entry sets `flightsql_tls`:

| Key | Default | Description |
|---|---|---|
| `flightsql_tls` | `false` | Dial `flightsql_port` over verified TLS |
| `flightsql_ca_cert` | `""` | PEM CA bundle used to verify the node certificate. Empty uses the system trust store |
| `flightsql_server_name` | `""` | Name verified against the node certificate. Empty uses `host` |

The node certificate needs a SAN matching `flightsql_server_name`, or `host` when that is empty. If `host` is an IP address, the certificate must carry that IP as an IP SAN; otherwise set `flightsql_server_name` to one of its DNS SANs.

`nodes[].use_tls` does not affect FlightSQL. It only switches the coordinator's `/stream` WebSocket to `wss`. The coordinator's `POST /query`, `/health`, and `/metadata/stats` requests to nodes are plaintext HTTP whichever flag is set.

```yaml
HOMER_NODE_FLIGHTSQL_SERVER_TLS_ENABLE: "true"
HOMER_NODE_FLIGHTSQL_SERVER_TLS_CERT: /etc/homer/tls/tls.crt
HOMER_NODE_FLIGHTSQL_SERVER_TLS_KEY: /etc/homer/tls/tls.key
HOMER_COORDINATOR_NODES_0_FLIGHTSQL_TLS: "true"
HOMER_COORDINATOR_NODES_0_FLIGHTSQL_CA_CERT: /etc/homer/tls/ca.crt
HOMER_COORDINATOR_NODES_0_FLIGHTSQL_SERVER_NAME: node-a.example.internal
```

## Grafana (InfluxDB datasource, FlightSQL)

Step-by-step datasource setup, proxy configuration, and troubleshooting: **[GRAFANA_INTEGRATION.md](GRAFANA_INTEGRATION.md)**.

1. Enable `node.flightsql_server.enable` and set `auth_token` to a value of its own (required; Grafana uses this token, not the UI JWT, and it then runs [restricted SQL](#tokens-and-restricted-sql)).
2. Datasource type: **InfluxDB**, version **InfluxQL** or **SQL** / **FlightSQL** per your Grafana build (use the FlightSQL / InfluxDB 3 style URL). GizmoSQL also works.
3. URL: `grpc://<node-host>:50055` (or `grpc://<coordinator-host>:32010` when using the coordinator proxy and `flightsql_port` on each node entry). Enable TLS only when that listener has `tls_enable` set; Grafana must trust its certificate, and the certificate must match the host in the URL.
4. Add **Metadata** or **HTTP Headers** so requests include `Authorization: Bearer <token>` (Grafana field names vary by version). Username/password with the token as password is also accepted.

FlightSQL is a protocol for high-performance SQL database access built on Apache Arrow Flight.

## What is FlightSQL?

```
┌──────────────┐                    ┌──────────────┐
│    Client    │  ◄── Arrow Data ──►│    Server    │
│  (DuckDB,    │     (columnar,     │  (Homer      │
│   Python,    │      zero-copy)    │   Node)      │
│   Go, etc.)  │                    │              │
└──────────────┘                    └──────────────┘
```

**Traditional SQL access (JDBC/ODBC):**
- Row-by-row data transfer
- Serialization/deserialization overhead
- Multiple round-trips

**FlightSQL:**
- Columnar data transfer (Apache Arrow format)
- Zero-copy reads where possible
- Streaming with minimal round-trips
- 10-100x faster for analytical queries

## How It Works

```
1. Client sends SQL query
   ┌────────┐  "SELECT * FROM ..."   ┌────────┐
   │ Client │ ───────────────────────► │ Server │
   └────────┘                          └────────┘

2. Server executes query, returns Arrow RecordBatches
   ┌────────┐  ◄─── Arrow Batches ─── ┌────────┐
   │ Client │       (columnar)        │ Server │
   └────────┘                          └────────┘

3. Client processes data directly (no deserialization)
```

## Why FlightSQL for Homer?

| Feature | Benefit |
|---------|---------|
| **Columnar format** | Efficient for analytical queries (SELECT specific columns) |
| **Streaming** | Handle large result sets without loading all into memory |
| **gRPC transport** | Efficient binary protocol, supports TLS |
| **Language support** | Python, Go, Java, Rust, C++, JavaScript |
| **DuckDB native** | Direct integration without conversion |

## Homer Architecture with FlightSQL

```
┌─────────────────────────────────────────────────────────────┐
│                     Homer Coordinator                        │
│         (REST API :8080, optional FlightSQL proxy :32010)   │
└─────────────────────────┬───────────────────────────────────┘
                          │ HTTP/JSON
                          ▼
┌─────────────────────────────────────────────────────────────┐
│                       Homer Node                             │
│            (Airport gRPC :50051, FlightSQL gRPC :50055)      │
│                                                              │
│  ┌────────────────────────────────────────────────────────┐ │
│  │                    DuckDB Engine                        │ │
│  │  ┌─────────────┐  ┌─────────────┐  ┌─────────────┐    │ │
│  │  │ homer_lake_hot│  │homer_lake_cold│  │     ...     │    │ │
│  │  └──────┬──────┘  └──────┬──────┘  └──────┬──────┘    │ │
│  └─────────┼────────────────┼────────────────┼───────────┘ │
└────────────┼────────────────┼────────────────┼─────────────┘
             │                │                │
             ▼                ▼                ▼
      ┌───────────┐    ┌───────────┐    ┌───────────┐
      │  Parquet  │    │  Parquet  │    │  Parquet  │
      │  (Local)  │    │   (S3)    │    │   (R2)    │
      └───────────┘    └───────────┘    └───────────┘
```

## Client Examples

### Python (DuckDB Airport on :50051)

```python
from pyarrow.flight import FlightClient

client = FlightClient("grpc://localhost:50051")
info = client.get_flight_info(
    FlightDescriptor.for_command(b"SELECT * FROM homer_lake.main.sip LIMIT 10")
)
reader = client.do_get(info.endpoints[0].ticket)
df = reader.read_pandas()
```

### DuckDB (Airport attach on :50051)

```sql
ATTACH 'arrow_flight://localhost:50051' AS homer;
SELECT * FROM homer.homer_lake.main.sip LIMIT 10;
```

### Go (Apache FlightSQL on :50055)

```go
ctx := context.Background()
client, _ := flightsql.NewClient("localhost:50055", nil, nil,
    grpc.WithTransportCredentials(insecure.NewCredentials()))
info, _ := client.Execute(ctx, "SELECT * FROM homer_lake.main.sip LIMIT 10")
reader, _ := client.DoGet(ctx, info.Endpoint[0].Ticket)
defer reader.Release()
```

## Performance Comparison

| Operation | JDBC/ODBC | FlightSQL |
|-----------|-----------|-----------|
| 1M rows SELECT | ~5 sec | ~0.3 sec |
| Column subset | Same cost | Only selected columns transferred |
| Memory usage | Full result in memory | Streaming batches |
| Network | Text/binary serialization | Zero-copy Arrow |

## Key Concepts

- **Flight** - Base protocol for Arrow data streaming
- **FlightSQL** - SQL extension over Flight
- **RecordBatch** - Unit of columnar data transfer
- **Ticket** - Reference to retrieve query results
- **FlightInfo** - Metadata about available data

## Further Reading

- [Apache Arrow Flight](https://arrow.apache.org/docs/format/Flight.html)
- [FlightSQL Specification](https://arrow.apache.org/docs/format/FlightSql.html)
- [DuckDB Arrow Integration](https://duckdb.org/docs/guides/python/sql_on_arrow)
