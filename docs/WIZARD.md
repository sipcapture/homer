# Homer Configuration Wizard

The `homer wizard` subcommand generates a complete `homer.json` configuration file. It supports both an interactive TUI mode and non-interactive preset profiles.

## Quick Start

```bash
# Interactive wizard (step-by-step TUI)
homer wizard

# Non-interactive: generate config for a deployment profile
homer wizard --profile all-in-one
homer wizard --profile all-in-one --output /etc/homer/homer.json
```

## Flags

| Flag | Description | Default |
|------|-------------|---------|
| `--output <path>` | Output file path | `homer.json` |
| `--profile <name>` | Non-interactive preset (skips TUI) | - |

## Deployment Profiles

Profiles pre-configure which modules are enabled:

| Profile | Ingest | Storage | Node | Coordinator | Use Case |
|---------|--------|---------|------|-------------|----------|
| `all-in-one` | yes | yes | yes | yes | Single-server deployment |
| `writer` | yes | yes | no | no | Ingest + storage only (no API) |
| `edge` | yes | yes | yes | no | Edge node (ingest + serve data) |
| `coordinator` | no | no | no | yes | API gateway querying remote nodes |
| `node` | no | no | yes | no | Read-only data server |

### Profile Examples

```bash
# All-in-one: everything on one server
homer wizard --profile all-in-one --output homer.json

# Writer: receives HEP and stores to DuckLake, no API
homer wizard --profile writer --output homer-writer.json

# Edge: receives HEP, stores, and serves via FlightSQL
homer wizard --profile edge --output homer-edge.json

# Coordinator: API-only, queries remote nodes
homer wizard --profile coordinator --output homer-coordinator.json

# Node: read-only FlightSQL server
homer wizard --profile node --output homer-node.json
```

## Interactive TUI Mode

Run `homer wizard` without `--profile` to enter the interactive wizard:

```bash
homer wizard
homer wizard --output /etc/homer/homer.json
```

### Wizard Steps

The wizard walks through 7 steps:

**Step 1 -- Deployment Profile**

Choose a profile to pre-fill module settings. Selecting `all-in-one` enables all modules; selecting `writer` disables node and coordinator, etc. You can change individual settings in subsequent steps.

**Step 2 -- Ingest Module** (skipped if disabled)

- UDP port (default: 9060)
- TCP enable/disable
- HTTP port (default: 9080)
- Worker count and queue size

**Step 3 -- Storage Module** (shown when storage or node is enabled)

- Catalog type: `sqlite` (default) or `postgres`
- Catalog file path or PostgreSQL DSN (default: `/data/homer/homer_catalog.sqlite`)
- Data path for parquet files (default: `/data/homer/parquet`)
- Retention days (default: 30, 0 = unlimited) → `storage.ducklake.compaction.retention_days`
  - Optional per-table TTL overrides (`retention_days_by_table`) are not collected here; edit the generated JSON — see [RETENTION.md](RETENTION.md)
- Batch size

**Step 4 -- Node Module** (skipped if disabled)

- FlightSQL port (default: 50051)
- Auth token (optional)

**Step 5 -- Coordinator Module** (skipped if disabled)

- API HTTP port (default: 8080)
- Node host and port to query (default: 127.0.0.1:50051)
- JWT secret (auto-generated in TUI if empty; always stored in config when using wizard)
- Admin username and password (empty password → auto-generated; stored as bcrypt in config)
- Settings DB type: `sqlite` (default, local DuckDB file) or `postgres`
- Settings DB file path or PostgreSQL DSN

**Step 6 -- System Settings**

- Log level: debug, info, warn, error
- Prometheus metrics: enable + port

**Step 7 -- Review & Save**

Preview the generated JSON config and choose the output file path. Press Enter to save.

Select `postgres` and enter a matching connection string to configure PostgreSQL.
Type/path mismatches are rejected before saving. PostgreSQL setup and extension
requirements are covered in [PostgreSQL catalogs](POSTGRES_DUCKLAKE.md) and
[PostgreSQL settings](POSTGRES_SETTINGS.md). Non-interactive presets retain local defaults.

### TUI Controls

| Key | Action |
|-----|--------|
| `Tab` / `Down` | Next field |
| `Shift+Tab` / `Up` | Previous field |
| `Enter` | Next step (or save on review step) |
| `Esc` | Previous step (or quit on first step) |
| `Ctrl+C` | Quit without saving |

## Generated Config Structure

The wizard generates a complete `homer.json` with all modules configured:

```json
{
  "ingest": {
    "enable": true,
    "worker_count": 8,
    "queue_size": 80000,
    "udp": { "enable": true, "host": "0.0.0.0", "port": 9060 },
    "http": { "enable": true, "host": "0.0.0.0", "port": 9080 },
    "hep": { "hepv2_enable": true, "hepv3_enable": true, "protobuf_enable": true }
  },
  "storage": {
    "enable": true,
    "ducklake": {
      "catalog_type": "sqlite",
      "catalog_path": "/data/homer/homer_catalog.sqlite",
      "data_path": "/data/homer/parquet",
      "lake_name": "homer_lake",
      "batch_size": 10000,
      "flush_interval_sec": 30,
      "compaction": { "enable": true, "check_interval_sec": 1800, "retention_days": 30 }
    }
  },
  "node": {
    "enable": true,
    "flight_server": { "enable": true, "host": "0.0.0.0", "port": 50051 },
    "ducklake": {
      "lake_name": "homer_lake",
      "catalog_path": "/data/homer/homer_catalog.sqlite",
      "data_path": "/data/homer/parquet",
      "volumes": [
        {
          "name": "default",
          "type": "local",
          "catalog_type": "sqlite",
          "catalog_path": "/data/homer/homer_catalog.sqlite",
          "path": "/data/homer/parquet"
        }
      ]
    }
  },
  "coordinator": {
    "enable": true,
    "http_server": { "enable": true, "host": "0.0.0.0", "port": 8080 },
    "nodes": [{ "name": "local", "host": "127.0.0.1", "port": 50051 }],
    "jwt": { "secret": "<auto-generated>", "expire_hours": 24 },
    "auth": { "type": "internal" }
  },
  "log": { "level": "info", "output": ["stdout"] },
  "prometheus": { "enable": true, "host": "0.0.0.0", "port": 9090 }
}
```

Disabled modules have `"enable": false` but retain their default settings, so they can be enabled later by editing the config.

**Node volumes:** profiles that enable Node always emit `node.ducklake.volumes` (single local `default` volume aligned with catalog/data paths). Older wizard output that only set `catalog_path` / `data_path` is still accepted at load time — Homer synthesizes the same default volume (see [NODE.md](NODE.md)).

## Security Notes

- **Admin bootstrap** uses **`"coordinator.auth": {"type":"internal"}`** in the generated file. If you leave **Admin Password** empty in the TUI, the wizard generates a random password, stores its **bcrypt** hash in JSON, and displays the cleartext **once** after save. If you enter a password, that value is bcrypt-hashed in the config. Passwords are never written in plaintext in JSON.
- There is **no** fixed default password (`admin`/`admin` or `admin`/`sipcapture`). On coordinator startup **without** a wizard hash (`admin_password_hash` empty), a random bootstrap password is logged once — see [SECURITY.md](./SECURITY.md).
- **JWT secret** in the TUI: if left empty, a random value is generated and embedded in the saved `homer.json`. Coordinator startup with empty JWT in a hand-edited config instead persists **`/.homer_jwt_secret`** beside the settings DB.
- The generated config file is written with `0644` permissions. Restrict access if it contains sensitive tokens.

## Post-Generation

After generating a config, you can run Homer immediately:

```bash
# Generate config
homer wizard --profile all-in-one --output /etc/homer/homer.json

# Install DuckDB extensions (first time only)
homer system --install-extensions

# Start Homer
homer --config-path /etc/homer/homer.json
```

Or edit the generated file to fine-tune advanced settings like TLS, S3 storage, storage policies, remote logging (Loki/Elasticsearch), and OAuth2 providers.

### Find RTCP reports by call ID in Loki

Set `remote_logging.loki.enrich_rtcp` to `true` in the generated configuration
to include HEP metadata in RTCP JSON lines. Enable the Loki exporter and
include HEP type 5 if you use a protocol filter. The default is `false`,
which preserves the original line.

The exporter copies the HEP correlation ID into `cid`, the endpoint addresses
into `src_ip` and `dst_ip`, and the numeric ports and capture ID into
`src_port`, `dst_port` and `capture_id`. These values can identify calls
and endpoints. Check who can read the destination logs before enabling this
option. The stream labels and the payload stored by HOMER stay unchanged.

Non-empty HEP strings and non-zero numeric values take precedence over fields
of the same name. Missing values leave any existing fields intact. Non-object
and malformed payloads pass through unchanged. The exporter cannot infer a
missing correlation ID from RTCP.

If the capture agent sets the correlation ID to the SIP Call-ID, search the
call's time range with the full identifier, for example

```logql
{job="homer",type="rtcp"} |= "example@host" | json | cid="example@host"
```

The line filter (`|=`) searches the raw JSON. Call-IDs containing `<`, `>` or
`&` remain searchable with the query above. JSON escapes double quotes and
backslashes, so a literal search for a full Call-ID containing either can
miss the report. Narrow the time range to the call, omit the line filter
and match the decoded `cid`. Backticks let you enter the value literally in
LogQL.

```logql
{job="homer",type="rtcp"} | json | cid=`call"a\b@host`
```
