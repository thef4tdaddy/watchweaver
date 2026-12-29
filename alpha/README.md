# WatchWeaver 0.2.0-alpha.4 — isolated ingestion core

This is a standalone candidate, not an upgrade to the legacy app. It intentionally leaves the existing root Dockerfile, Compose, database, frontend unchanged; the draft branch prepares an isolated alpha-specific CI/release pipeline (see [CI policy](CI.md)). This binary imports only the standard library and the existing pinned SQLite driver (modernc.org/sqlite). No Node runtime, React, Trakt, ratings, external metadata, exports or background workers besides configured SSE connections. Alpha.2 added an authenticated server editor and security hardening. Alpha.3 adds diagnostics; Alpha.4 adds explicit local user identity mapping.

## Local build and tests (repository root)

```sh
go test ./alpha
go test ./alpha -run '^$' -bench BenchmarkIngest -benchmem
go build -trimpath -ldflags="-s -w" -o /tmp/watchweaver-alpha ./alpha
docker build -f alpha/Dockerfile -t watchweaver-alpha:0.2.0-alpha.4-local .
```

## Disposable container

Do not repoint the existing production plugin or mount the old data volume. Create `alpha/config.local.json` privately (ignored by Git). Use independent high-entropy tokens (e.g. generate each with `openssl rand -hex 32`). The plugin's existing token can be used if known, but for a disposable install keep secrets separate. Never commit the real file. Example shape:

```json
{
  "admin_token": "REPLACE_WITH_A_RANDOM_32_OR_MORE_CHARACTER_TOKEN",
  "push_token": "REPLACE_WITH_A_DIFFERENT_RANDOM_TOKEN",
  "remotes": [
    {
      "name": "remote-test",
      "url": "https://jellyfin.example.invalid",
      "api_key": "REPLACE_WITH_JELLYFIN_API_KEY",
      "server_id": "EXPECTED_JELLYFIN_SERVER_ID",
      "user_ids": [],
      "allow_http": false
    }
  ]
}
```

Remove unused remotes; blank push_token disables push. Set server_id to the remote Jellyfin server's stable ID (the Id from authenticated /System/Info, matching the plugin envelope). Empty user_ids trusts the plugin's own capture selection; specify IDs to additionally filter. Each remote has an independent SSE worker. HTTP URLs require explicit allow_http and should be used only on a trusted private LAN. Redirects and environment proxies are not followed. Admin/read and push tokens must be distinct and at least 32 characters; set file permissions to allow container UID/GID 10001 to read but not other users. Use HTTPS or a trusted VPN/LAN; do not expose this alpha directly to the public internet. Basic auth is not encryption.

```sh
docker compose -f alpha/compose.yaml up --build -d
```

Open http://127.0.0.1:18081/ with username **admin** and the admin token as password. The status page shows the latest 100 received events. Follow **Servers** to add, edit, or remove outbound Jellyfin connections. /api/status, /api/events and /api/events/{id} accept the same Basic credentials or an admin bearer token; /healthz and /readyz report only service health. To allow a disposable local plugin to reach the alpha, explicitly set WW_ALPHA_BIND to a reachable trusted LAN IP; default is loopback. Existing production configuration remains unchanged.

For local execution instead of Docker, environment variables WATCHWEAVER_ALPHA_CONFIG (config file), WATCHWEAVER_ALPHA_DATABASE (default watchweaver-alpha.db), WATCHWEAVER_ALPHA_LISTEN (default 127.0.0.1:8080), WATCHWEAVER_ALPHA_ADMIN_TOKEN and WATCHWEAVER_ALPHA_PUSH_TOKEN are supported. Environment tokens override file tokens. The admin and shared push tokens are still startup-only: restart to rotate them. The file's remotes seed the SQLite settings on first start only (including when the seed list is empty). Thereafter the authenticated server editor owns the remote list; changes persist across restarts. A valid admin token alone is sufficient to bootstrap an empty installation. Removing a remote stops its worker but does not erase events. A changed URL requires re-entering its API key; an unchanged URL can retain the existing key with a blank password field. Unchanged workers are not restarted. Each connection checks the configured server ID and optional user IDs.

The schema 1 → 2 → 3 migration is confined to a recognized alpha database and preserves events. Existing legacy/foreign databases, symlinks and files accessible to group/others are refused; use a dedicated private directory and a 0600 alpha database. When backing up, stop the alpha and retain its SQLite volume including WAL/SHM if present. The stored remote API keys and event data are **not encrypted at rest**; restrict access to the volume and backups. The admin is trusted to configure network destinations, including private LAN endpoints; use a private management network and least-privilege Jellyfin credentials.

## Protocol and durability

Based on the existing WatchWeaver develop receiver/remote manager and plugin main protocol-v1.md, EventEnvelope.cs, Dispatcher.cs, EventsController.cs and EventBroadcaster.cs. No plugin changes. The push endpoint handles authenticated HEAD probes, browser OPTIONS, POST with optional matching Idempotency-Key, 202 after durable commit, 200 duplicate, 400 invalid, 401 unauthenticated, 409 identity conflict, 413 oversized, 503 on storage error. SSE uses GET /api/watchweaver/events and X-Emby-Token; understands hello protocol_version 1, ping and watchweaver.event. Stale streams cancel after 65 seconds; reconnects back off to ~60 seconds with jitter. Maximum request or accumulated SSE data frame is 64 KiB. All sources share one SQLite writer and source/server/event unique constraint; true rewatches retain separate event IDs. Original typed metadata and timestamps are retained; there is no title-based merging or season guessing. The status JSON never prints API keys/URLs; the authenticated server editor displays base URLs but never returns saved API keys. Logs do not include event payloads. At most 32 authenticated push requests are processed concurrently; excess requests receive retryable 429 responses. Data is private, but not encrypted at rest.

The installed plugin's SSE replay buffer is only 256 in-memory events; the alpha does not add polling/backfill or promise lossless recovery after plugin restarts or replay overflow. Push retains the plugin's existing durable delivery queue. Duplicate SSE and push deliveries of the same event collapse even across restart. Source-level push auth intentionally matches the current shared connection token, not per-server credentials. Connection status and delivery counters are in-memory; accepted events, server configuration and identity links are durable. See [security and durability audit](AUDIT.md). No production history migration in this alpha.

## Diagnostics and user mapping

Open **Diagnostics** (or `/api/diagnostics`) for push outcomes, SSE attempts/failures/recoveries, last activity, next retry, redacted error codes, rejected vs intentionally filtered events, and durable totals for the first 100 observed server IDs. Counts for push/SSE first receipt are based on the stored transport, not total deliveries. Live counters reset on service restart; remote counters also reset when the connection is edited. Push failures are counted globally because the existing shared token does not authenticate an individual server identity. A reconnect following a completed handshake flags a potential history gap for that worker's lifetime. The plugin has no durable replay cursor, so this does not detect exact missed events, guarantee backfill, or prove completeness. Do not retry a rejected envelope blindly. For reliable retry, the existing plugin push queue remains authoritative.

Open **Users** (or read-only `/api/users?page=1`) to create named local people and explicitly link observed accounts, 50 per page. Accounts appear after their first durable event. Identity is the exact tuple (source, server ID, user ID), never a username; identical IDs on different servers are unrelated unless explicitly linked. Link/unlink/rename is reversible and applies to both historical and future event inspection without changing raw payloads, dedup keys or original timestamps. A person can have multiple distinct accounts, including accounts across servers. There are at most 128 local people; only unlinked people can be deleted. This is an admin-only mapping model, not user login/access control or automatic Jellyfin account synchronization. The source field leaves room for future connectors; none are added here.

No new services, dependencies, periodic jobs or per-heartbeat disk writes. One SQLite account index is added; the migration creates empty identity tables and indexes existing events, so back up and allow time on larger alpha databases. Rollback to Alpha.2 requires a stopped pre-upgrade backup (the old binary refuses schema 3).

## Verification before deployment

Run the tests and Docker build on CI or a local Docker host. Use a disposable Jellyfin instance or a controlled test configuration to verify both connection directions, plugin version, two servers, reconnect and duplicate replay. Do not change production until that is explicitly approved. Resource tests must measure idle CPU/RSS and actual compressed image on target hardware; benchmark results are not those measurements.
