# Coordinator Module - API Gateway

The Coordinator module provides REST API for frontend applications and orchestrates queries across multiple Node instances via FlightSQL/HTTP.

## Architecture

```
┌─────────────────────────────────────────────────────────────────────┐
│                         Homer Coordinator                            │
│                                                                      │
│  ┌──────────────────────────────────────────────────────────────┐   │
│  │                      REST API (:8080)                         │   │
│  │  /api/v4/transactions/search                                  │   │
│  │  /api/v4/auth/sessions                                        │   │
│  │  /api/v4/dashboards                                           │   │
│  │  ...                                                          │   │
│  └──────────────────────────────────────────────────────────────┘   │
│                              │                                       │
│                              ▼                                       │
│  ┌──────────────────────────────────────────────────────────────┐   │
│  │                    FlightService                              │   │
│  │         (Query routing to nodes via HTTP)                     │   │
│  └──────────────────────────────────────────────────────────────┘   │
│                              │                                       │
│         ┌────────────────────┼────────────────────┐                 │
│         ▼                    ▼                    ▼                 │
│  ┌─────────────┐      ┌─────────────┐      ┌─────────────┐         │
│  │   Node 1    │      │   Node 2    │      │   Node 3    │         │
│  │ :50051/HTTP │      │ :50051/HTTP │      │ :50051/HTTP │         │
│  └─────────────┘      └─────────────┘      └─────────────┘         │
│                                                                      │
│  ┌──────────────────────────────────────────────────────────────┐   │
│  │                   Settings DB (DuckDB)                        │   │
│  │        Users, Dashboards, User Settings                       │   │
│  └──────────────────────────────────────────────────────────────┘   │
└─────────────────────────────────────────────────────────────────────┘
```

## Key Features

- **REST API** - Full API for Homer UI (v1, v3, v4 endpoints)
- **Multi-node routing** - Query distribution across multiple nodes
- **JWT Authentication** - Secure API access with tokens
- **OAuth2 Support** - External authentication providers
- **Settings Storage** - DuckDB-based user and dashboard storage
- **Embedded UI** - Optional built-in web interface

## Configuration

### Basic Configuration

```json
{
  "coordinator": {
    "enable": true,
    "http_server": {
      "enable": true,
      "host": "0.0.0.0",
      "port": 8080,
      "read_timeout": 30,
      "write_timeout": 30,
      "static_path": ""
    },
    "nodes": [
      {
        "name": "local",
        "host": "127.0.0.1",
        "port": 50051,
        "use_tls": false,
        "token": "your-node-token",
        "priority": 1
      }
    ],
    "settings_db_type": "sqlite",
    "settings_db_path": "/var/lib/homer/homer_settings.duckdb",
    "transaction_view_max_opens": 3,
    "ip_alias_cache_ttl_sec": 30,
    "jwt": {
      "secret": "your-jwt-secret-minimum-32-characters",
      "expire_hours": 24
    },
    "auth": { "type": "internal" }
  }
}
```

`transaction_view_max_opens` (default `3`) caps how many successful `GET /export/view/:uuid` responses each shared view token may serve before it is exhausted (the `expires_at` TTL still applies).

`ip_alias_cache_ttl_sec` (default `30`, min `5`, max `86400`) controls how long the coordinator reuses the in-memory IP-alias lookup table when enriching search/QoS/message rows. Creating, updating, or deleting an alias still clears the cache immediately.

### Multi-Node Configuration

```json
{
  "coordinator": {
    "enable": true,
    "http_server": {
      "host": "0.0.0.0",
      "port": 8080
    },
    "nodes": [
      {
        "name": "node-eu",
        "host": "node-eu.example.com",
        "port": 50051,
        "use_tls": true,
        "token": "eu-node-token",
        "priority": 1
      },
      {
        "name": "node-us",
        "host": "node-us.example.com",
        "port": 50051,
        "use_tls": true,
        "token": "us-node-token",
        "priority": 2
      },
      {
        "name": "node-asia",
        "host": "node-asia.example.com",
        "port": 50051,
        "use_tls": true,
        "token": "asia-node-token",
        "priority": 3
      }
    ],
    "settings_db_type": "sqlite",
    "settings_db_path": "/var/lib/homer/homer_settings.duckdb",
    "jwt": {
      "secret": "your-jwt-secret-minimum-32-characters",
      "expire_hours": 24
    },
    "auth": { "type": "internal" }
  }
}
```

### Smart Routing (time-range node pruning)

Opt-in optimization for multi-node clusters. When enabled, the Coordinator skips
querying any node whose data time range cannot overlap a search's time window —
so a "last 15 minutes" search never wakes a node holding only cold archives.
**Off by default; when off, every connected node is queried (unchanged behavior).**

```json
{
  "coordinator": {
    "enable": true,
    "nodes": [
      { "name": "hot",  "host": "hot.example.com",  "port": 50051 },
      { "name": "cold", "host": "cold.example.com", "port": 50051 }
    ],
    "smart_routing": {
      "enable": true
    }
  }
}
```

How it works: each node exposes `GET /metadata/stats` (`{min_ts, max_ts}`); the
Coordinator polls it on the existing node health-check tick and caches each
node's range. A node is skipped only when its cached range provably does not
overlap the query window — its newest data is older than the window start, or
its oldest data is newer than the window end. If pruning would leave no nodes,
all connected nodes are queried, so pruning never drops results.

Pruning applies to UI search and transaction paths that carry a time window
(search, call flow / messages, QoS, callinfo, events, export, OTLP tabs).
Admin/raw SQL, schema discovery, and unbounded lookups still fan out to every
connected node.

Cached `max` is widened by a fixed slack (default health interval + DuckLake
flush lag ≈ 45s) so short windows and buffered-but-unflushed rows do not cause
false too-old skips.

> **Precondition — historical ingest.** The "newer than the window end" skip
> direction assumes a node's oldest (`min`) timestamp only rises over time (true
> for live capture plus retention). **Historical pcap import or replay that
> ingests packets older than a node's current `min` violates this.** During the
> ≤1 health-check interval before the cache refreshes, such a node could be
> skipped for a query that it now has matching (older) rows for. If you run
> historical/backfill ingest, keep `smart_routing.enable` **off**, or accept up
> to one health-interval of staleness. The "older than the window start"
> direction is hardened with flush/health slack on cached `max`.

### With OAuth2 Providers

Authorization **code** flow (server exchanges `code`, loads userinfo, provisions DuckDB user). See [AUTH_LDAP_AND_OAUTH.md](./AUTH_LDAP_AND_OAUTH.md#oauth2).

```json
{
  "coordinator": {
    "enable": true,
    "http_server": {
      "host": "0.0.0.0",
      "port": 8080
    },
    "nodes": [
      {
        "name": "local",
        "host": "127.0.0.1",
        "port": 50051
      }
    ],
    "settings_db_type": "sqlite",
    "settings_db_path": "/var/lib/homer/homer_settings.duckdb",
    "jwt": {
      "secret": "your-jwt-secret",
      "expire_hours": 24
    },
    "auth": { "type": "internal" },
    "oauth2_provider": {
      "enable": true,
      "name": "google",
      "type": "oauth2",
      "provider_name": "Google",
      "provider_image": "/assets/google.svg",
      "position": 1,
      "client_id": "YOUR_CLIENT_ID.apps.googleusercontent.com",
      "client_secret": "YOUR_CLIENT_SECRET",
      "auth_url": "https://accounts.google.com/o/oauth2/v2/auth",
      "token_url": "https://oauth2.googleapis.com/token",
      "redirect_url": "http://localhost:8080/api/v4/auth/oauth2/google/callback",
      "profile_url": "https://openidconnect.googleapis.com/v1/userinfo",
      "scopes": ["openid", "email", "profile"],
      "use_pkce": false,
      "callback_url": "http://localhost:8080/",
      "auto_redirect": false
    }
  }
}
```

## Configuration Parameters

### http_server

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `enable` | bool | true | Enable HTTP server |
| `host` | string | "0.0.0.0" | Listen address |
| `port` | int | 8080 | HTTP server port |
| `read_timeout` | int | 30 | Read timeout in seconds (raise for long searches — see [TROUBLESHOOTING.md](TROUBLESHOOTING.md#search-timeouts-30-seconds)) |
| `write_timeout` | int | 30 | Write timeout in seconds (raise for long searches — see [TROUBLESHOOTING.md](TROUBLESHOOTING.md#search-timeouts-30-seconds)) |
| `static_path` | string | "" | Path to UI static files (optional) |
| `gamedata_dir` | string | "/usr/local/homer-core/gamedata" | On-disk directory served read-only at `/gamedata/` for large game assets (Doom widget IWAD). A missing directory yields 404s; empty string disables the route. See `docs/VOIPGames.md`. |

### nodes

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `name` | string | - | Node identifier |
| `host` | string | - | Node hostname or IP |
| `port` | int | 50051 | Node Airport (`flight_server`) port; the node HTTP API used by `POST /query` is `port + 1` |
| `flightsql_port` | int | 0 | Node FlightSQL port dialed by the coordinator FlightSQL proxy. `0` skips the node |
| `use_tls` | bool | false | Use `wss` for the `/stream` WebSocket. Does not encrypt `POST /query`, `/health`, or FlightSQL |
| `flightsql_tls` | bool | false | Dial `flightsql_port` over verified TLS ([FLIGHTSQL.md](FLIGHTSQL.md#tls)) |
| `flightsql_ca_cert` | string | "" | PEM CA bundle for `flightsql_tls`. Empty uses the system trust store |
| `flightsql_server_name` | string | "" | Name verified against the node certificate for `flightsql_tls`. Empty uses `host` |
| `token` | string | "" | Authentication token for node |
| `priority` | int | 1 | Query routing priority (lower = higher priority) |

### raw_sql

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `raw_sql` | string | "admin" | Who may send SQL of their own: `admin` or `all`. Any other value means `admin` |

With `admin`, an account that is not an administrator gets `403` from:

- `POST /api/v4/query`;
- the `sql` field of `POST /api/v1/search` and `POST /api/v3/search/call/data`;
- `POST /api/v4/statistics/query` (`rawquery`);
- `POST /api/v4/mcp/query` with `parser=llm` in SQL mode. With `parser=auto` the query is built by the rules and the model is not asked for SQL.

In `select`, `group_by` and `order_by` of `POST /api/v4/transactions/search` such an account may call only aggregates and a short list of conversions (`count`, `sum`, `avg`, `min`, `max`, `date_trunc`, `time_bucket`, `round`, `cast`, `lower`, `json_extract_string` and similar), and may not write a subquery or a list. It also may not use the `||` operator, the JSON operators `->` and `->>`, a list of values in brackets outside `IN`, `min`/`max` with a second argument, or wildcards in a JSON path; each of these expressions may be at most 4096 bytes and 64 comma-separated items.

In the UI these accounts get no SQL tab in the search and no Smart Input and Data Chart in the widget list. Such a widget on a dashboard they already have shows a note instead of a refused request. Set `"raw_sql": "all"` to keep the behaviour of earlier versions.

Why the default is `admin`: the SQL validator is a list of things to refuse. Each gap found in it was open to every account. One query can also take all memory of a node, and no list of functions closes that (see [SECURITY.md](SECURITY.md)).

The FlightSQL proxy of the coordinator follows the same setting. With `admin`, its shared token (`flightsql_server.auth_token`) and an open proxy run restricted SQL; the API token of an administrator (Settings → Auth tokens, with `api_settings.enable_token_access`) runs full SQL. See [FLIGHTSQL.md](FLIGHTSQL.md#tokens-and-restricted-sql).

`GET /api/v4/me` returns `raw_sql`: whether the account may send SQL. The UI uses it to leave out the SQL tab and the two widgets.

Not covered by this setting: `POST /query` and the Airport catalog of a node. They take `node.flight_server.auth_token`, which is the credential of the coordinator. Do not give it to anything else. Lua scripts can run SQL and could already be written by administrators only. The MCP server (`homer mcp`) calls this API with the token it was given, so its SQL mode needs the token of an administrator.

### query_timeout_sec

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `query_timeout_sec` | int | 30 | Per-query timeout (seconds) for coordinator → node `POST /query`. Raise for long transaction searches — see [TROUBLESHOOTING.md](TROUBLESHOOTING.md#search-timeouts-30-seconds). Env: `HOMER_COORDINATOR_QUERY_TIMEOUT_SEC`. |

### smart_routing

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `enable` | bool | false | Skip nodes whose cached data time range cannot overlap a search's time window (UI search + transaction paths with timestamps). Off = every connected node is queried. See [Smart Routing](#smart-routing-time-range-node-pruning) — note the historical-ingest precondition before enabling. |

### jwt

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `secret` | string | "" | JWT signing secret (min 32 characters recommended). When empty at startup, Homer generates a random secret, persists it as `.homer_jwt_secret` beside `settings_db_path`, and always enforces JWT on protected routes. Set explicitly in config for multi-host deployments. |
| `expire_hours` | int | 24 | Token expiration time in hours |
| `oauth_browser_binding` | bool | true | An OAuth login must finish in the browser that started it (cookie `homer_oauth_flow`). Set `false` only when the login starts and the IdP callback arrives under different hostnames. See [AUTH_LDAP_AND_OAUTH.md](./AUTH_LDAP_AND_OAUTH.md#browser-binding) |

The session cookie settings (`cookie_enable`, `cookie_name`, `cookie_same_site`, `cookie_secure`, `cookie_trusted_origins`) are described in [UI_COORDINATOR_AUTH_AND_TOKENS.md](./UI_COORDINATOR_AUTH_AND_TOKENS.md#jwt-session-tokens).

### auth

`coordinator.auth` may be a **string** (legacy), or an **object** with a **`type`** field:

| Form | Description |
|------|-------------|
| **`{"type":"internal"}`** (recommended) | Same bootstrap and defaults as the string `"internal"` (admin `admin`). On startup, if no `users` row exists for that admin username, the coordinator inserts it once. If **`admin_password_hash`** is omitted, a **random password** is generated and logged once at startup. Login checks **`users`** only. |
| **String** `"internal"` | Backward compatible; same semantics as `{"type":"internal"}`. |
| **`{"type":"ldap"}`** / **`{"type":"oauth"}`** | Declares preferred password-auth mode metadata; does **not** enable LDAP/OAuth by itself (`coordinator.ldap`, `oauth2_provider` still apply). No internal bootstrap. |
| **Omitted** (`coordinator` without `auth`) | Same as **`{"type":"internal"}`** (default admin bootstrap with random password when hash omitted). |
| **Object** without `type` (or empty `type`) | Same as **`{"type":"internal"}`**: internal bootstrap applies; unset `admin_user` defaults to `admin`; empty `admin_password_hash` triggers a one-time random password in logs. |

**First login (`type` internal or string `"internal"`):** username `admin`. Password is either from **`admin_password_hash`** (SHA-256 hex for `--reset-admin-password`, or bcrypt from the setup wizard), or the **random bootstrap password** printed in coordinator logs on first startup when no hash is configured. In Docker, grep logs for `bootstrap_password` — [examples/docker/README.md](../examples/docker/README.md#first-login).

**Reset admin password** — set `coordinator.auth.admin_password_hash` (and optional `admin_user`) in modular `homer.json` or via **`HOMER_COORDINATOR_AUTH_ADMIN_PASSWORD_HASH`**, then run:

```bash
homer --config-path /path/to/homer.json --reset-admin-password
```

The process opens **`coordinator.settings_db_path`**, ensures schema, updates or inserts the **`users`** row for `admin_user`, and **exits** (no HTTP server). Details, JSON examples, and env overrides: [AUTH_LDAP_AND_OAUTH.md](./AUTH_LDAP_AND_OAUTH.md#reset-admin-password).

**Password hashes:** Users created or updated via the API store **bcrypt** in `users.password_hash`. Login also accepts legacy **SHA-256 hex** (migrated homer-app users). The well-known digest of **`sipcapture`** still verifies so existing installs can sign in, then the session requires a password change (`must_change_password`). **`--reset-admin-password`** still expects **SHA-256 hex** or bcrypt in `admin_password_hash` (see [AUTH_LDAP_AND_OAUTH.md](./AUTH_LDAP_AND_OAUTH.md#reset-admin-password)).

**Generating a SHA-256 hex hash (for `admin_password_hash` / reset only):**

```bash
# Linux/macOS
echo -n "your-password" | sha256sum | cut -d' ' -f1
```

Do not use the historical password `sipcapture`; bootstrap and password updates refuse that value. Existing sipcapture hashes require a UI password change after login.

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `type` | string | *(see table above)* | `internal`, `ldap`, or `oauth`. If the whole `auth` section is omitted, or `type` is omitted / empty on the object, the effective type is **`internal`**. |
| `admin_user` | string | "admin" | Admin username when **`type`** is **`internal`** (including when `type` is omitted and normalized to internal). |
| `admin_password_hash` | string | "" | **SHA-256 hex** for bootstrap / **`--reset-admin-password`**, or **bcrypt** when set by the setup wizard. When empty on first bootstrap, the coordinator generates a random admin password and logs it once. API user password changes use bcrypt separately. |
| `fallback_auth_type` | string | "" | If set to **`internal`** or **`ldap`**, password login tries this backend **after** the client-selected `type` fails (wrong password or backend unavailable). Must not be **`oauth`**. Empty disables the second attempt. |
| `internal_position` | int | 0 | Order of the internal method in **`GET /auth/providers`**, compared with **`coordinator.ldap.position`** (default 1). The login UI lists password methods by ascending position and preselects the first; set this above `ldap.position` to make LDAP the default. |
| `disable_password_login` | bool | false | If **`true`**, hide internal/LDAP from **`GET /auth/providers`** and return **403** on **`POST /auth/sessions`**. Use with OAuth2 for IdP-only login. Env: **`HOMER_COORDINATOR_AUTH_DISABLE_PASSWORD_LOGIN`**. |
| `login_max_failures` | int | 0 | Failed password attempts one client may make against one username in **five minutes**; further attempts, with the right password too, get **429** and `Retry-After` until the window ends. A username is limited across all clients at 3 times this number and a client across all usernames at 10 times. The limit across all clients does not hold back a client that logged in to that account in the last 30 days, so failing for a name from other addresses does not lock its owner out. A login that fails because LDAP or the user database did not answer is not counted. `0` uses the default of **10**; a negative value removes the limit. Counted per coordinator process. A client is the address the coordinator sees: behind a reverse proxy on a public address that is the proxy, so put the proxy on a loopback or private address, where `X-Forwarded-For` is honoured. Env: **`HOMER_COORDINATOR_AUTH_LOGIN_MAX_FAILURES`**. |

### oauth2_provider

Single optional OAuth2 IdP object (`OAuthProviderConfig` in `src/config/config.go`). Uses the **OAuth 2.0 authorization code** flow on the coordinator (`redirect` → IdP → `callback` with `code` → token + userinfo → one-time browser token → `POST /auth/oauth2/token` for JWT).

| Parameter | Type | Description |
|-----------|------|-------------|
| `enable` | bool | Enable this provider |
| `name` | string | Stable id for URLs (`/api/v4/auth/oauth2/{name}/...`) |
| `type` | string | Usually `oauth2` |
| `provider_name` | string | Display name |
| `provider_image` | string | Provider logo path |
| `position` | int | Display order in discovery |
| `client_id` | string | OAuth2 client id |
| `client_secret` | string | Client secret (required when `use_pkce` is false) |
| `auth_url` | string | IdP authorization endpoint |
| `token_url` | string | IdP token endpoint |
| `redirect_url` | string | Registered redirect URI (must equal `https://<host>/api/v4/auth/oauth2/<name>/callback`) |
| `profile_url` | string | UserInfo / profile GET URL |
| `scopes` | string[] | Optional; default `openid`, `email` |
| `use_pkce` | bool | Public clients: set true; `client_secret` may be empty |
| `callback_url` | string | Browser redirect after callback with `?token=`, `?oauth_link=`, or `?oauth_error=` |
| `issuer` | string | OIDC `iss`. Used when userinfo and the ID token omit `iss` |
| `link_by_email` | bool | Default false. Verified email may link a non-admin user with no binding. Never links `admin` |
| `skip_auto_provision` | bool | If true, login requires an existing `iss`+`sub` link or a one-time local password proof. No new user is created |
| `admin_groups` | string[] | Profile group claim values that grant admin JWT |
| `group_claim` | string | JSON claim for groups (default `groups`) |
| `auto_redirect` | bool | If true, UI may redirect immediately to this provider |

The deprecated **`oauth2_providers`** array is still accepted at startup and migrated with a log warning; prefer **`oauth2_provider`**.

### decoder_shark

External tshark dissection for the Decode button. Off by default. Full setup, Docker, and the response fields are in [DECODER_SHARK.md](DECODER_SHARK.md).

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `active` | bool | false | Pipe the message PCAP to tshark on `POST /api/v4/messages/decoded` |
| `bin` | string | `/usr/bin/tshark` | tshark executable |
| `param` | string | "" | Extra tshark arguments, split on whitespace |
| `protocols` | string[] | empty | `proto_event` keys such as `1_call`. Empty matches every protocol |
| `uid` | uint | 0 | With `gid`, drop privileges when the coordinator is root |
| `gid` | uint | 0 | Group paired with `uid` |
| `timeout_sec` | int | 15 | Kill tshark after this many seconds |

## API Endpoints

### Authentication

| Method | Endpoint | Description |
|--------|----------|-------------|
| POST | `/api/v4/auth/sessions` | Create session (login) |
| DELETE | `/api/v4/auth/sessions/:id` | Delete session (logout) |
| GET | `/api/v4/auth/providers` | List password backends (`internal`, `ldap`) and OAuth2 provider metadata |
| GET | `/api/v4/me` | Get current user info |

### Transactions (Search)

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/api/v4/transactions` | List transactions |
| POST | `/api/v4/transactions/search` | Search transactions |
| POST | `/api/v4/transactions/messages` | Get transaction messages (with optional Lua call-id correlation, see [`LUA_CORRELATION.md`](./LUA_CORRELATION.md)) |
| POST | `/api/v4/transactions/view/link` | Create a one-time SIP trace view URL (`data.url_view` → `GET /export/view/:uuid`) for external app redirects — see [Dashboard URL search — external apps](SEARCH_URL.md#external-apps) |
| GET | `/export/view/:uuid` | Standalone HTML SIP transaction view (no JWT; counts toward view token open limit) |
| GET | `/api/v4/messages/:id` | Get single message |
| GET | `/api/v4/messages/:id/decoded` | Get decoded message |
| POST | `/api/v4/transactions/qos` | Get QoS data |
| POST | `/api/v4/transactions/events` | Application log lines (proto 100) for session(s) |

### Dashboards

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/api/v4/dashboards` | List dashboards |
| POST | `/api/v4/dashboards` | Create dashboard |
| GET | `/api/v4/dashboards/:id` | Get dashboard |
| PUT | `/api/v4/dashboards/:id` | Update dashboard |
| DELETE | `/api/v4/dashboards/:id` | Delete dashboard |

### Alerts

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/api/v4/alerts` | List stored dashboard alerts (newest first) |
| POST | `/api/v4/alerts` | Create alert (`title` or `message` required; optional `payload` JSON) |
| DELETE | `/api/v4/alerts` | Delete all stored alerts (**admin**) |

`payload.search` / `payload.homer_url` retain the query that fired so **Settings → Alerts** and the Alert widget can open dashboard search. See [ALERTS.md](./ALERTS.md).

### Users (Admin)

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/api/v4/users` | List users |
| POST | `/api/v4/users` | Create user |
| GET | `/api/v4/users/:id` | Get user |
| PATCH | `/api/v4/users/:id` | Update user |
| DELETE | `/api/v4/users/:id` | Delete user |

### Settings & Configuration

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/api/v4/mappings` | List field mappings |
| GET | `/api/v4/hepsubs` | List HEP subscriptions |
| GET | `/api/v4/aliases` | List aliases (auth) |
| GET | `/api/v4/aliases/lookup?ip=&port=&capture_id=` | LPM diagnostic lookup (auth) |
| POST | `/api/v4/aliases` | Create alias (**admin**) |
| PUT | `/api/v4/aliases/:aliasId` | Update alias (**admin**) |
| DELETE | `/api/v4/aliases/:aliasId` | Delete alias (**admin**) |
| GET | `/api/v4/db/nodes` | List configured nodes |
| GET | `/api/v4/modules` | Get modules status |

`/api/v4/ipaliases` is a mirror of the same handlers. The admin UI path is
**Settings → IP Aliases**. Full request/response schemas live in
`src/coordinator/docs/openapi.yaml` (tag `Aliases`).

Create body (required: `alias`, `ip`):

```json
{"alias":"SBC-A","ip":"10.0.0.1","port":0,"mask":32,"status":true}
```

Aliases are stored in the Coordinator settings DuckDB (`alias` table), not in
DuckLake. There is no startup file/env seed yet — for GitOps (Flux/k8s), apply
aliases with an **admin JWT** or an **admin Auth-Token** via `POST /api/v4/aliases`
(for example from a Job that curls the API). When password login is disabled
(`coordinator.auth.disable_password_login`), use Auth-Token — see
[UI_COORDINATOR_AUTH_AND_TOKENS.md — OAuth-only CLI](./UI_COORDINATOR_AUTH_AND_TOKENS.md#oauth-only-cli--scripts-without-password-login).
Homer 7 Postgres aliases can be imported with `homer-core migrate settings`.

### Statistics

| Method | Endpoint | Description |
|--------|----------|-------------|
| POST | `/api/v4/statistics/query` | Execute statistics query (`rawquery` validated; read-only SQL only) |
| GET | `/api/v4/statistics/databases` | List databases |
| GET | `/api/v4/statistics/measurements` | List measurements |
| GET | `/api/v4/statistics/metrics` | List metrics |

### Health & Status

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/health` | Health check |
| GET | `/api/v1/status` | System status with nodes info |

## Deployment Patterns

### Standalone (All-in-One)

Single server running Ingest, Storage, Node, and Coordinator:

```
┌───────────────────────────────────────────────────────────┐
│                       Homer Server                         │
│  ┌─────────┐ ┌─────────┐ ┌──────┐ ┌─────────────┐        │
│  │ Ingest  │ │ Storage │ │ Node │ │ Coordinator │        │
│  │ :9060   │ │         │ │:50051│ │   :8080     │        │
│  └────┬────┘ └────┬────┘ └───┬──┘ └──────┬──────┘        │
│       │           │          │           │                │
│       └───────────┴──────────┴───────────┘                │
│                         │                                  │
│                  ┌──────┴──────┐                          │
│                  │  DuckLake   │                          │
│                  └─────────────┘                          │
└───────────────────────────────────────────────────────────┘
```

### Distributed (Recommended for Production)

Separate instances for each module:

```
                       ┌─────────────────┐
                       │   Coordinator   │
                       │     :8080       │
                       └────────┬────────┘
                                │
           ┌────────────────────┼────────────────────┐
           ▼                    ▼                    ▼
    ┌──────────────┐    ┌──────────────┐    ┌──────────────┐
    │  Ingest 1    │    │  Ingest 2    │    │  Ingest 3    │
    │  Storage 1   │    │  Storage 2   │    │  Storage 3   │
    │  Node 1      │    │  Node 2      │    │  Node 3      │
    │  :50051      │    │  :50051      │    │  :50051      │
    └──────┬───────┘    └──────┬───────┘    └──────┬───────┘
           │                   │                   │
           ▼                   ▼                   ▼
    ┌─────────────┐     ┌─────────────┐     ┌─────────────┐
    │  DuckLake   │     │  DuckLake   │     │  DuckLake   │
    │  (Region 1) │     │  (Region 2) │     │  (Region 3) │
    └─────────────┘     └─────────────┘     └─────────────┘
```

### Read-Heavy Setup

Multiple Coordinators behind load balancer:

```
                    ┌─────────────────┐
                    │  Load Balancer  │
                    └────────┬────────┘
                             │
           ┌─────────────────┼─────────────────┐
           ▼                 ▼                 ▼
    ┌─────────────┐   ┌─────────────┐   ┌─────────────┐
    │ Coordinator │   │ Coordinator │   │ Coordinator │
    │    :8080    │   │    :8080    │   │    :8080    │
    └──────┬──────┘   └──────┬──────┘   └──────┬──────┘
           │                 │                 │
           └─────────────────┼─────────────────┘
                             │
                    ┌────────┴────────┐
                    │   Node Pool     │
                    │  (FlightSQL)    │
                    └─────────────────┘
```

## Settings Database

The Coordinator uses a DuckDB database for storing:

- **users** — accounts and credentials  
- **user_preferences** — generic per-user JSON blobs (`/api/v4/me/settings`)  
- **global_settings** — system-wide key/value rows (`/api/v4/advanced`)  
- **dashboard_settings** — saved dashboards  
- **user_mapping_settings** — per-user mapping widget overrides  
- **alias** — IP/host aliases for flow enrichment (`/api/v4/aliases`)  
- **correlation_scripts** — Lua correlation + script API rows  
- **dashboard_alerts**, **export_share_links**, **transaction_view_tokens** — supporting tables  

The database is created automatically at `settings_db_path`.

### Default schema

The canonical DDL is created in `EnsureSettingsSchema` in
`src/coordinator/services/settings_db.go` (DuckDB: BIGINT ids, JSON `data`, etc.).
Do not rely on older table names such as `user_settings` or `hep_scripts`.

## Example Configurations

See examples in the `examples/` directory:

- `homer-coordinator.json` - Coordinator only
- `homer-writer.json` - Ingest + Storage + Node
- `homer.json` - Ingest + Storage + Node + Coordinator (all-in-one)

## Security Considerations

1. **JWT secret** — Set `coordinator.jwt.secret` (or `HOMER_COORDINATOR_JWT_SECRET`) to a strong random value in production. If omitted, or if it is one of the public placeholders `change-this-to-a-secure-random-string-in-production` or `change-me-in-production`, Homer persists **`.homer_jwt_secret`** beside `settings_db_path` and always enforces JWT on protected routes ([SECURITY.md](./SECURITY.md)).
2. **Admin password** — Prefer bcrypt via Users API or wizard; explicit `admin_password_hash` (SHA-256 hex) for bootstrap and `--reset-admin-password`. No default cleartext password is injected when hash is omitted.
3. **Raw SQL** — `POST /api/v4/query` and `POST /api/v4/statistics/query` (`rawquery`) are for administrators unless `coordinator.raw_sql` is `all` ([raw_sql](#raw_sql)). The SQL is validated in both cases.
4. **TLS** — Coordinator → node `POST /query` is plaintext HTTP, so keep that hop on a trusted network. `use_tls` only covers the `/stream` WebSocket; use `flightsql_tls` for the FlightSQL proxy's node dial
5. **Network** — Restrict coordinator access via firewall/reverse proxy
6. **OAuth2** — Use HTTPS callback URLs in production
