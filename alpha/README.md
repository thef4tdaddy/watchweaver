# WatchWeaver 0.2.0-alpha.7 — isolated ingestion core

This is a standalone candidate, not an upgrade to the legacy app. It intentionally leaves the existing root Dockerfile, Compose, database, frontend unchanged; the draft branch prepares an isolated alpha-specific CI/release pipeline (see [CI policy](CI.md)). This binary imports only the standard library and the existing pinned SQLite driver (modernc.org/sqlite). No Node runtime, React, Trakt, ratings, external metadata, exports or background workers besides configured SSE connections. Alpha.2 added an authenticated server editor and security hardening. Alpha.3 adds diagnostics; Alpha.4 adds explicit local user identity mapping. Alpha.5 adds bounded history browsing and Alpha.6 adds on-demand maintenance.

## Local build and tests (repository root)

```sh
go test ./alpha
go test ./alpha -run '^$' -bench BenchmarkIngest -benchmem
go build -trimpath -ldflags="-s -w" -o /tmp/watchweaver-alpha ./alpha
docker build -f alpha/Dockerfile -t watchweaver-alpha:0.2.0-alpha.7-local .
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

Open http://127.0.0.1:18081/ with username **admin** and the admin token as password. The status page shows the latest 10 received events. Full history is a separate paginated page; the existing /api/events still returns the latest 100. Follow **Servers** to add, edit, or remove outbound Jellyfin connections. /api/status, /api/events and /api/events/{id} accept the same Basic credentials or an admin bearer token; /healthz and /readyz report only service health. To allow a disposable local plugin to reach the alpha, explicitly set WW_ALPHA_BIND to a reachable trusted LAN IP; default is loopback. Existing production configuration remains unchanged.

For local execution instead of Docker, environment variables WATCHWEAVER_ALPHA_CONFIG (config file), WATCHWEAVER_ALPHA_DATABASE (default watchweaver-alpha.db), WATCHWEAVER_ALPHA_LISTEN (default 127.0.0.1:8080), WATCHWEAVER_ALPHA_ADMIN_TOKEN and WATCHWEAVER_ALPHA_PUSH_TOKEN are supported. Environment tokens override file tokens. The admin and shared push tokens are still startup-only: restart to rotate them. The file's remotes seed the SQLite settings on first start only (including when the seed list is empty). Thereafter the authenticated server editor owns the remote list; changes persist across restarts. A valid admin token alone is sufficient to bootstrap an empty installation. Removing a remote stops its worker but does not erase events. A changed URL requires re-entering its API key; an unchanged URL can retain the existing key with a blank password field. Unchanged workers are not restarted. Each connection checks the configured server ID and optional user IDs.

The schema 1 → 2 → 3 → 4 migration is confined to a recognized alpha database and preserves events. Existing legacy/foreign databases, symlinks and files accessible to group/others are refused; use a dedicated private directory and a 0600 alpha database. For a manual filesystem-level copy, stop the alpha and retain its SQLite volume including WAL/SHM if present; alternatively use the consistent online snapshot below. The stored remote API keys and event data are **not encrypted at rest**; restrict access to the volume and backups. The admin is trusted to configure network destinations, including private LAN endpoints; use a private management network and least-privilege Jellyfin credentials.

## Protocol and durability

Based on the existing WatchWeaver develop receiver/remote manager and plugin main protocol-v1.md, EventEnvelope.cs, Dispatcher.cs, EventsController.cs and EventBroadcaster.cs. No plugin changes. The push endpoint handles authenticated HEAD probes, browser OPTIONS, POST with optional matching Idempotency-Key, 202 after durable commit, 200 duplicate, 400 invalid, 401 unauthenticated, 409 identity conflict, 413 oversized, 503 on storage error. SSE uses GET /api/watchweaver/events and X-Emby-Token; understands hello protocol_version 1, ping and watchweaver.event. Stale streams cancel after 65 seconds; reconnects back off to ~60 seconds with jitter. Maximum request or accumulated SSE data frame is 64 KiB. All sources share one SQLite writer and source/server/event unique constraint; true rewatches retain separate event IDs. Original typed metadata and timestamps are retained; there is no title-based merging or season guessing. The status JSON never prints API keys/URLs; the authenticated server editor displays base URLs but never returns saved API keys. Logs do not include event payloads. At most 32 authenticated push requests are processed concurrently; excess requests receive retryable 429 responses. Data is private, but not encrypted at rest.

The installed plugin's SSE replay buffer is only 256 in-memory events; the alpha does not add polling/backfill or promise lossless recovery after plugin restarts or replay overflow. Push retains the plugin's existing durable delivery queue. Duplicate SSE and push deliveries of the same event collapse even across restart. Source-level push auth intentionally matches the current shared connection token, not per-server credentials. Connection status and delivery counters are in-memory; accepted events, server configuration and identity links are durable. See [security and durability audit](AUDIT.md). No production history migration in this alpha.

## Diagnostics and user mapping

Open **Diagnostics** (or `/api/diagnostics`) for push outcomes, SSE attempts/failures/recoveries, last activity, next retry, redacted error codes, rejected vs intentionally filtered events, and durable totals for the first 100 observed server IDs. Counts for push/SSE first receipt are based on the stored transport, not total deliveries. Live counters reset on service restart; remote counters also reset when the connection is edited. Push failures are counted globally because the existing shared token does not authenticate an individual server identity. A reconnect following a completed handshake flags a potential history gap for that worker's lifetime. The plugin has no durable replay cursor, so this does not detect exact missed events, guarantee backfill, or prove completeness. Do not retry a rejected envelope blindly. For reliable retry, the existing plugin push queue remains authoritative.

Open **Users** (or read-only `/api/users?page=1`) to create named local people and explicitly link observed accounts, 50 per page. Accounts appear after their first durable event. Identity is the exact tuple (source, server ID, user ID), never a username; identical IDs on different servers are unrelated unless explicitly linked. Link/unlink/rename is reversible and applies to both historical and future event inspection without changing raw payloads, dedup keys or original timestamps. A person can have multiple distinct accounts, including accounts across servers. There are at most 128 local people; only unlinked people can be deleted. This is an admin-only mapping model, not user login/access control or automatic Jellyfin account synchronization. The source field leaves room for future connectors; no new event ingestion adapters are active yet.

No new services, dependencies, periodic jobs or per-heartbeat disk writes. One SQLite account index is added; the migration creates empty identity tables and indexes existing events, so back up and allow time on larger alpha databases. Rollback to Alpha.2 requires a stopped pre-upgrade backup (the old binary refuses schema 3).

## Watch history

Open **History** at `/history` for literal title/series substring search (SQLite ASCII case-folding), exact server and account IDs, linked person or unmapped accounts, movie/episode, first-receipt transport, and inclusive UTC date ranges. Events are ordered by receipt ID newest first. Each page is limited to 50; Newer/Older use event-ID cursors rather than offset pagination, so newly arriving events do not shift older pages. Queries have a four-second deadline to avoid monopolizing the single writer. No new search index, full-text engine or background job; broad substring searches may be slower on very large databases.

The authenticated `/api/history` endpoint returns the same filters and cursor links (JSON), with parameters `q,server,user,person,media,transport,from,through,before,after`; person is the numeric ID or `unmapped`, dates are YYYY-MM-DD, and before/after are mutually exclusive positive event IDs. Event detail at `/history/<id>` displays the original envelope as escaped, pretty-printed JSON; the existing `/api/events/<id>` returns the unchanged stored payload.

## Maintenance and backups

Open **Maintenance** at `/maintenance` (read-only JSON at `/api/maintenance`) to see database/WAL/SHM bytes, local snapshot names and sizes, and the last job state. Start **Create backup** or **Check integrity** manually using the admin interface; one operation can run at a time, with a 15-minute deadline. No scheduler or additional service. The job state resets on restart, but completed backup files remain.

Backups use a separate read-only SQLite connection and `VACUUM INTO` to create a transactionally consistent, self-contained snapshot, including committed WAL data, remote settings, profiles and deduplication. Each snapshot is checked with SQLite quick_check and foreign_key_check, synced and published atomically without overwriting an existing file. On-demand integrity check uses full integrity_check and foreign_key_check on the source. Long reads can increase WAL size or compete for I/O, so run them during low activity.

Snapshots live under `<database filename>.backups/` beside the dedicated alpha database (Docker default: `/data/watchweaver-alpha.db.backups/`). The directory must be private (0700), files private (0600); at most 20 snapshots are created, with no automatic deletion, download or restore endpoint. Snapshot publication requires a filesystem supporting hard links and directory fsync. Copy snapshots securely to an independent backup destination; local snapshots alone do not protect against loss of the disk/volume. A terminated job may leave a hidden .partial-* file; remove only confirmed abandoned partial files while the alpha is stopped. The backup includes plaintext remote API credentials and viewing history, not the startup token file/environment.

**Restore drill:** stop the disposable alpha; preserve the current entire volume as a separate backup. Copy the chosen snapshot to a new, empty private directory under the dedicated alpha volume (filename `watchweaver-alpha.db`, UID/GID 10001 in Docker, mode 0600). Point only the disposable alpha's WATCHWEAVER_ALPHA_DATABASE at that new file and start with the original private startup configuration. Check integrity, event counts, profile links, settings and dedup receipts before considering any cutover. Never overwrite an open SQLite database or pair a restored snapshot with old WAL/SHM files. Never point this process at the legacy database. Alpha.7 migrates schema 3 to 4 by adding the integrations table. Save a pre-upgrade backup before upgrading; Alpha.6 refuses schema 4.

**Uptime Kuma:** use HTTP(s) monitors against `/healthz` for process liveness and `/readyz` for database responsiveness (HTTP 200 ready, 503 on failure or a two-second wait). Neither endpoint exposes private data or requires credentials. On a reachable private alpha address use the mapped port (default 18081); do not expose the app to the internet. These probes do not guarantee every upstream Jellyfin connection is working; inspect authenticated diagnostics for that.

## Verification before deployment

Run the tests and Docker build on CI or a local Docker host. Use a disposable Jellyfin instance or a controlled test configuration to verify both connection directions, plugin version, two servers, reconnect and duplicate replay. Do not change production until that is explicitly approved. Resource tests must measure idle CPU/RSS and actual compressed image on target hardware; benchmark results are not those measurements.

## Kavita and Audiobookshelf groundwork (Alpha.7)

Open **Integrations** from the status or Jellyfin server settings page. Add up to 32 saved connections across both sources. Each has a stable local ID, name, base URL, API key and future sync interval (manual only, 15/30/60 minutes, 6/24 hours; default 60 minutes). No new environment variables, file-based credentials or additional containers are needed. Saved keys never appear in page HTML, status JSON or errors. Blank passwords retain a saved key only when the URL is unchanged; changing the URL requires re-entering the key. HTTPS is required unless explicitly allowing HTTP on a trusted LAN.

After saving, **Test saved connection** performs one bounded, read-only request using the saved configuration: Kavita Auth Key via X-Api-Key to /api/Stats/reading-history (one page), or Audiobookshelf Bearer API key to /api/me. A successful test verifies this endpoint's response, not access to all users or complete history. Requests have an eight-second deadline, one MiB response limit, no redirects or proxy and a global one-test-at-a-time guard. The test stores no activity and never displays returned content. Errors are fixed codes. Older Kavita versions may lack the tested endpoint.

Configuration is stored with the existing private SQLite data and included in backups; keys are **not encrypted at rest**, as with existing Jellyfin keys. Protect the data directory and backups. This release does not start polling, create a sync worker, infer identity, or write reading/listening events. The future sync interval is saved groundwork only; history imports, per-account selection, durable cursors and Sync Now are follow-up adapter work. No change to Jellyfin ingestion or plugin.
