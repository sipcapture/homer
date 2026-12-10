# UI and coordinator authentication

This document explains which authentication modes the Homer **coordinator** exposes to the **web UI** and API clients, how operators switch between **local (internal)**, **LDAP**, and **OAuth2**, and how **tokens** (JWT sessions vs static API tokens) are used.

For full LDAP and OAuth2 configuration field tables and examples, see **[AUTH_LDAP_AND_OAUTH.md](./AUTH_LDAP_AND_OAUTH.md)** (canonical). OpenAPI details live in `src/coordinator/docs/openapi.yaml`.

---

## Architecture

- The **coordinator** is the authority: it serves `GET /api/v4/auth/providers`, creates sessions, validates requests, and issues JWTs.
- The **bundled UI** (`src/ui`) calls the v4 API under `import.meta.env.VITE_API_BASE` or the default **`/api/v4`**. On login the coordinator sets an **HttpOnly** session cookie **`homer_session`** (Path `/api/v4`, `SameSite=Lax` by default) so the session is **shared across browser tabs** without putting the JWT in JavaScript. The UI sends `credentials: include` on API calls. Optional **Remember me** makes that cookie persistent (`Max-Age` = `jwt.expire_hours`); without it the cookie is session-scoped. The JWT is **not** stored in `localStorage`. See `src/ui/src/lib/authTokenStorage.ts`.

There is no separate “auth mode” flag in the UI alone: available methods are **entirely determined by coordinator configuration** after restart.

---

## Authentication types

| Mode | Coordinator | Password / flow | Typical `POST /api/v4/auth/sessions` body |
|------|----------------|-----------------|---------------------------------------------|
| **Local (internal)** | Enabled unless **`coordinator.auth.disable_password_login`** is true | Users in the coordinator **settings DuckDB** (`users` table). Credentials are checked **only** against `users` (no config-only login). Recommended: **`"coordinator.auth": {"type":"internal"}`** (or omit `auth` / string **`"internal"`**) — first startup inserts **`admin`** once if no row exists for that username. When **`admin_password_hash`** is omitted, a **random password** is logged once at coordinator startup; otherwise use your configured hash or wizard-generated bcrypt. Explicit **`admin_user`** / **`admin_password_hash`** in JSON or env supports **`--reset-admin-password`** (see [AUTH_LDAP_AND_OAUTH.md](./AUTH_LDAP_AND_OAUTH.md#reset-admin-password)). | `{"username":"…","password":"…"}` or `"type":"internal"` (default). |
| **LDAP** | Advertised only if **`coordinator.ldap.enable`** is true **and** **`coordinator.ldap.host`** is non-empty | Directory bind + optional group rules for admin vs user. | `{"username":"…","password":"…","type":"ldap"}`. |
| **OAuth2** | Optional; **at most one** provider from **`coordinator.oauth2_provider`** | **Authorization code** on the coordinator: `GET …/redirect` builds the IdP authorize URL, IdP returns `code` to `…/callback`, coordinator exchanges code + loads profile, then SPA exchanges the one-time query `token` for a JWT (see below). | No password session; use OAuth routes. |

Notes:

- **Internal** and **LDAP** are both “password backends”. The API accepts `type` of **`internal`** or **`ldap`** only; anything else is `400`.
- **OAuth2** is orthogonal: it does not use `type` on `POST /auth/sessions`; it uses **`GET /api/v4/auth/oauth2/{provider}/redirect`**, **`GET /api/v4/auth/oauth2/{provider}/callback`**, and **`POST /api/v4/auth/oauth2/token`**.

---

## Discovery: what the UI shows

`GET /api/v4/auth/providers` (no authentication) returns `data.internal`, `data.ldap`, and `data.oauth2` (array with **zero or one** enabled row).

The UI (`src/ui/src/loginProviders.ts`, `LoginPage.tsx`):

1. Builds the list of **enabled password methods** from `internal` and `ldap` rows (`enable: true`).
2. If **more than one** password method is enabled, it shows an **“Authentication”** dropdown so the user picks **internal** vs **ldap**; the selected value is sent as JSON **`type`** on `POST /api/v4/auth/sessions`.
3. If only one password method is enabled, **`type`** is forced to that method’s `type` (no dropdown).
4. For OAuth2, it shows a **“Continue with …”** control per enabled provider name and navigates the browser to  
   `{apiBase}/auth/oauth2/{name}/redirect`.
5. If the provider has **`auto_redirect: true`**, the UI immediately starts that redirect once on the login page.

**Switching between local and LDAP for end users:** use the login dropdown when both are enabled.

**Switching at deployment level (operators):**

- **Local only:** set **`"coordinator.auth": {"type":"internal"}`** (recommended), omit `auth` (defaults to internal), or legacy string **`"internal"`**; leave LDAP disabled or omit host; remove or disable `oauth2_provider`.
- **Local + LDAP:** set `coordinator.ldap` with `enable: true` and a non-empty `host` (see canonical doc).
- **Add OAuth2:** set `coordinator.oauth2_provider` with authorization code fields (`client_id`, `auth_url`, `token_url`, `redirect_url`, `profile_url`, …); restart coordinator.
- **OAuth-only (no password form):** set **`coordinator.auth.disable_password_login: true`** and configure **`oauth2_provider`**. Optional **`auto_redirect: true`** sends users to the IdP immediately.
- **Force OAuth-first UX (password still available):** set `auto_redirect: true` on the single OAuth provider while keeping password backends enabled for break-glass accounts.

---

## OAuth2 flow and JWT

1. **`GET /api/v4/auth/oauth2/{provider}/redirect`** — Coordinator builds the IdP **authorize** URL (OAuth2 `state` + optional **PKCE**), then HTTP 302 to the IdP.
2. **`GET /api/v4/auth/oauth2/{provider}/callback`** — IdP returns **`code`**; coordinator validates **`state`**, exchanges **`code`** for tokens at **`token_url`**, loads the user from **`profile_url`**, and finds the DuckDB user by OIDC **`iss` + `sub`**. A new row is created only when provisioning is enabled and the name is free. The browser is redirected to **`callback_url`** with **`?token=<one-time>`**, or **`?oauth_link=`** when the IdP username matches an unbound local account (password proof required; the local account is not signed in), or **`?oauth_error=`** on failure. Redirect targets are validated: a configured **`callback_url`** is used and a query `redirect_uri` is ignored; if `callback_url` is empty, `redirect_uri` may only be a local path (see [AUTH_LDAP_AND_OAUTH.md — Redirect URL safety](AUTH_LDAP_AND_OAUTH.md#redirect-url-safety)).
3. **`POST /api/v4/auth/oauth2/token`** with body `{"token":"<one-time>"}` — Consumes the one-time login token once and returns **`data.token`** as the **JWT** session (same shape as password login). An **`oauth_link`** token is rejected here.
4. **`POST /api/v4/auth/oauth2/link`** with body `{"token":"<oauth_link>","password":"<local password>"}` or `{"token":"<oauth_link>","create":true}` — Links the identity after the local password, or creates a separate user when provisioning is enabled. `create` is rejected when **`skip_auto_provision`** is true.

The **bundled UI** (`src/ui/src/App.tsx`) reads **`oauth_error`** from the query (toast), performs the one-time → JWT **POST** when `token` is present, and shows the link form when **`oauth_link`** is present (no `Authorization` header on those POSTs). Custom SPAs must do the same.

API clients and SPAs should **exchange** the query `token` for the JWT and then send **`Authorization: Bearer <jwt>`** on subsequent calls. One-time tokens are **not** JWTs and will not validate as Bearer credentials (sending them as Bearer causes `401` on `/me` and other protected routes).

**Multi-instance warning:** OAuth **`state`**, PKCE verifiers, and one-time tokens are stored in-process; multiple coordinator replicas need a shared store for this flow to be reliable (see canonical doc).

---

## JWT session tokens

- **Login response:** `POST /api/v4/auth/sessions` (password) and `POST /api/v4/auth/oauth2/token` (after exchange) return `data.token` (JWT) and `data.scope` / `data.user.admin`, and (when `coordinator.jwt.cookie_enable` is true, the default) set **`Set-Cookie: homer_session=<jwt>; HttpOnly; …`**.
- **Usage (pick one per request):**
  - **Browser UI (recommended):** HttpOnly cookie — automatic on same-origin `/api/v4` with `credentials: include`; not readable from JS (mitigates XSS token theft).
  - **Scripts / API clients:** `Authorization: Bearer <jwt>` (unchanged).
  - **WebSocket:** cookie on the handshake when using the UI; API clients may pass `?access_token=<jwt>` (browsers cannot set `Authorization` on WS upgrade).
- **Lifetime:** `coordinator.jwt.expire_hours` (default 24) and `coordinator.jwt.secret`. If `secret` is empty in config, Homer generates and persists **`/.homer_jwt_secret`** beside `settings_db_path` at startup ([SECURITY.md](./SECURITY.md)).
- **Cookie settings** (`coordinator.jwt`): `cookie_enable` (default true), `cookie_name` (default `homer_session`), `cookie_same_site` (`Lax` | `Strict` | `None`), `cookie_secure` (optional; auto from TLS / `X-Forwarded-Proto`), `cookie_trusted_origins` (optional list of public UI origins, see below), `oauth_browser_binding` (default true; the short-lived `homer_oauth_flow` cookie that ties an OAuth login to the browser that started it, see [AUTH_LDAP_AND_OAUTH.md](./AUTH_LDAP_AND_OAUTH.md#browser-binding)).
- **CSRF:** Cookie-authenticated **POST/PUT/PATCH/DELETE** requests and **WebSocket handshakes** validate `Origin` / `Referer` against the request host (defense in depth with `SameSite=Lax`). `X-Forwarded-Host` is **not** trusted for this check: any client can set it, so it would let a cross-origin request pass. A handshake that carries `Authorization: Bearer`, `Auth-Token`, or `?access_token=` and no session cookie is not checked.

### Reverse proxy that rewrites `Host`

If the proxy in front of the coordinator forwards requests with its upstream address as `Host` (for example nginx `proxy_pass` without `proxy_set_header Host $host`, or Go `httputil.ReverseProxy` with `SetURL`), the browser's `Origin: https://homer.example.com` no longer matches the request host and every cookie-authenticated search, save, delete, or WebSocket handshake (live HEP stream, multiplayer games) returns **403 `CSRF validation failed`**.

Fix it in one of two ways:

1. Preserve the original host at the proxy (nginx: `proxy_set_header Host $host;`). No Homer config change is needed.
2. List the public UI origin explicitly:

   ```json
   "coordinator": {
     "jwt": {
       "cookie_trusted_origins": ["https://homer.example.com"]
     }
   }
   ```

   Environment form: `HOMER_COORDINATOR_JWT_COOKIE_TRUSTED_ORIGINS_0=https://homer.example.com`.

Each entry must be `scheme://host[:port]` (no path, query, wildcard, or userinfo). Default ports are dropped (`https://h:443` equals `https://h`). An invalid entry makes the coordinator refuse to start.
- **Logout / revocation:** JWT **`jti`** is the session id. **`DELETE /api/v4/auth/sessions/current`** revokes the caller’s session and clears the cookie (bundled UI logout). **`DELETE /api/v4/auth/sessions/{sessionId}`** revokes a specific `jti` when it matches the Bearer/cookie session.

### Why not sessionStorage only?

Homer 11.0.229+ briefly stored the JWT in **`sessionStorage`** (tab-scoped) after a CodeQL security pass. That meant **each new tab required login** — painful for search deep links opened in another tab. HttpOnly cookies restore multi-tab UX **without** exposing the JWT to JavaScript like always-on `localStorage` did in Homer 7.

### Remember me (optional, UI)

Login body may include `"remember": true`. The coordinator then sets a **persistent** HttpOnly cookie (`Max-Age` = `jwt.expire_hours`). Without `remember`, the cookie is **session-scoped** (cleared when the browser closes). The bundled UI never writes the JWT to `localStorage`.

---

## Static API tokens (`Auth-Token`)

Separate from JWT login, the coordinator can accept **static tokens** stored in the settings DuckDB **`auth_token`** table when API token access is enabled.

**Coordinator configuration** (`coordinator.api_settings`):

| Field | Purpose |
|--------|---------|
| **`enable_token_access`** | If `true`, the JWT middleware first checks the configured header for a raw token matching an `auth_token` row. |
| **`auth_token_header`** | Header name (default **`Auth-Token`**). |

When a valid row is found, the request is treated as authenticated with a **synthetic** user derived from the row’s **`user_object`** JSON: **`username`** and admin if **`user_group`** equals **`admin`** (case-insensitive) — see `authenticateWithAuthTokenHeader` in `src/coordinator/handlers/auth.go`.

**How to use:**

1. Enable `enable_token_access` and restart.
2. Create a token (admin UI **Settings → Auth tokens** or the v4 CRUD API under `/api/v4/auth-tokens`).
3. Call APIs with **`Auth-Token: <secret>`** (or your custom header name) **instead of** `Authorization: Bearer …`, or rely on middleware order: if token access is enabled, that header is tried before Bearer.

Tokens support optional **expiry**, **call limits**, and **active** flag; the server increments usage on successful lookups.

A token acts as the account that created it, with that account's admin flag at the time. It is refused while that account is disabled, and it is switched off (`active` false, still listed) when the account is deleted or loses admin rights. An administrator can switch it back on. A token cannot change the password or the email of its creator: those need `current_password`.

**MCP module use case:** set `mcp.homer_auth_header` (e.g. `Auth-Token`) so `mcp.homer_token` holds one of these static, non-expiring secrets instead of a 24h JWT — avoids needing to redeploy Homer's config daily since Homer has no config hot-reload. See [MCP.md § Security](MCP.md#11-security).

### OAuth-only: CLI / scripts without password login

`coordinator.auth.disable_password_login: true` hides the username/password form **and** rejects `POST /api/v4/auth/sessions` with **403**. Username/password API login (including `homer search --user/--pass`) does not work in that mode.

Use an **admin Auth-Token** for automation instead. Alias CRUD (`POST`/`PUT`/`DELETE /api/v4/aliases`), agent-subscription writes (`POST`/`PUT`/`DELETE /api/v4/agents/subscriptions`), and `DELETE /api/v4/alerts` require admin: create the token while signed in as an admin user so `user_object.user_group` is `admin`. `POST /api/v4/alerts` stays open to any valid token so a Grafana webhook can ingest alerts.

1. Set `coordinator.api_settings.enable_token_access` to `true` and restart.
2. Sign in once via OAuth as an admin (Settings → Auth tokens).
3. Call the API with **`Auth-Token: <secret>`** (not `Authorization: Bearer`):

```bash
# list
curl -sS -H "Auth-Token: <secret>" http://127.0.0.1:8080/api/v4/aliases

# create
curl -sS -H "Auth-Token: <secret>" -H "Content-Type: application/json" \
  -X POST http://127.0.0.1:8080/api/v4/aliases \
  -d '{"alias":"sbc-1","ip":"10.0.0.1","port":0,"mask":32,"status":true}'

# update (guid from the list/create response)
curl -sS -H "Auth-Token: <secret>" -H "Content-Type: application/json" \
  -X PUT http://127.0.0.1:8080/api/v4/aliases/<guid> \
  -d '{"alias":"sbc-1","ip":"10.0.0.1","port":0,"mask":32,"status":true}'

# delete
curl -sS -H "Auth-Token: <secret>" \
  -X DELETE http://127.0.0.1:8080/api/v4/aliases/<guid>
```

The same token works with `homer search --token <secret>`. There is no dedicated `homer alias` subcommand.

If the UI is unreachable even via OAuth, temporarily set `disable_password_login` to `false`, create the token, then turn OAuth-only back on. Direct writes into the settings DuckDB `alias` table are possible but not recommended while Homer is running (file lock + in-memory alias cache).

Alias endpoints are listed in [COORDINATOR.md](./COORDINATOR.md#settings--configuration). OAuth-only config: [AUTH_LDAP_AND_OAUTH.md](./AUTH_LDAP_AND_OAUTH.md#oauth-only-login-hide-usernamepassword).

---

## Summary table

| Goal | Mechanism |
|------|-----------|
| Local users | DuckDB `users` + `POST /auth/sessions` with `type` omitted or `internal`. Prefer **`{"type":"internal"}`** / omitted `auth` / string **`"internal"`** for bootstrap; use **`--reset-admin-password`** with `admin_password_hash` in config (or env) for recovery — [AUTH_LDAP_AND_OAUTH.md](./AUTH_LDAP_AND_OAUTH.md#reset-admin-password). |
| LDAP users | Configure LDAP; `POST /auth/sessions` with `"type":"ldap"`. |
| OAuth2 users | Configure single `oauth2_provider`; redirect + **`POST /auth/oauth2/token`**. |
| Scripts / integrations without JWT | Enable `api_settings.enable_token_access`; send **`Auth-Token`**. |
| OAuth-only + alias CLI | Admin Auth-Token + `POST`/`PUT`/`DELETE /api/v4/aliases` ([details](#oauth-only-cli--scripts-without-password-login)). |
| Revoke JWT session (UI logout) | `DELETE /api/v4/auth/sessions/current`. |
| Revoke specific session | `DELETE /api/v4/auth/sessions/{jti}`. |

---

## See also

- **[AUTH_LDAP_AND_OAUTH.md](./AUTH_LDAP_AND_OAUTH.md)** — LDAP and OAuth2 configuration, examples, operational notes.
- **[AUTH_OAUTH.md](./AUTH_OAUTH.md)** — pointer to the canonical LDAP+OAuth doc.
- `src/coordinator/handlers/auth.go`, `auth_v4.go` — session creation, JWT middleware, Auth-Token path.
- `src/ui/src/LoginPage.tsx`, `loginProviders.ts` — UI discovery and password `type` behaviour.
