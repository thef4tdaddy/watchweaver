# WatchWeaver 0.2.0-alpha.1 — isolated ingestion core

This is a standalone candidate, not an upgrade to the legacy app. It intentionally leaves the existing root Dockerfile, Compose, database, frontend unchanged; the draft branch prepares an isolated alpha-specific CI/release pipeline (see [CI policy](CI.md)). This binary imports only the standard library and the existing pinned SQLite driver (modernc.org/sqlite). No Node runtime, React, Trakt, ratings, external metadata, exports or background workers besides configured SSE connections.

## Local build and tests (repository root)

```sh
go test ./alpha
go test ./alpha -run '^$' -bench BenchmarkIngest -benchmem
go build -trimpath -ldflags="-s -w" -o /tmp/watchweaver-alpha ./alpha
docker build -f alpha/Dockerfile -t watchweaver-alpha:0.2.0-alpha.1-local .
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

Open http://127.0.0.1:18081/ with username **admin** and the admin token as password. This is a read-only status and latest 100 received events page. /api/status, /api/events and /api/events/{id} accept the same Basic credentials or an admin bearer token; /healthz and /readyz report only service health. To allow a disposable local plugin to reach the alpha, explicitly set WW_ALPHA_BIND to a reachable trusted LAN IP; default is loopback. Existing production configuration remains unchanged.

For local execution instead of Docker, environment variables WATCHWEAVER_ALPHA_CONFIG (config file), WATCHWEAVER_ALPHA_DATABASE (default watchweaver-alpha.db), WATCHWEAVER_ALPHA_LISTEN (default 127.0.0.1:8080), WATCHWEAVER_ALPHA_ADMIN_TOKEN and WATCHWEAVER_ALPHA_PUSH_TOKEN are supported. Environment tokens override file tokens. Restart to change config. Existing files without the alpha application ID and schema are refused, not migrated. Back up only when stopped in this slice; retain the SQLite volume including WAL/SHM if present.

## Protocol and durability

Based on the existing WatchWeaver develop receiver/remote manager and plugin main protocol-v1.md, EventEnvelope.cs, Dispatcher.cs, EventsController.cs and EventBroadcaster.cs. No plugin changes. The push endpoint handles authenticated HEAD probes, browser OPTIONS, POST with optional matching Idempotency-Key, 202 after durable commit, 200 duplicate, 400 invalid, 401 unauthenticated, 409 identity conflict, 413 oversized, 503 on storage error. SSE uses GET /api/watchweaver/events and X-Emby-Token; understands hello protocol_version 1, ping and watchweaver.event. Stale streams cancel after 65 seconds; reconnects back off to ~60 seconds with jitter. Maximum request or accumulated SSE data frame is 64 KiB. All sources share one SQLite writer and source/server/event unique constraint; true rewatches retain separate event IDs. Original typed metadata and timestamps are retained; there is no title-based merging or season guessing. Status never prints API keys/URLs, logs do not include event payloads. Data is private, but not encrypted at rest.

The installed plugin's SSE replay buffer is only 256 in-memory events; the alpha does not add polling/backfill or promise lossless recovery after plugin restarts or replay overflow. Push retains the plugin's existing durable delivery queue. Duplicate SSE and push deliveries of the same event collapse even across restart. Source-level push auth intentionally matches the current shared connection token, not per-server credentials. Connection status is in-memory; accepted events are durable. No production history migration in this alpha.

## Verification before deployment

Run the tests and Docker build on CI or a local Docker host. Use a disposable Jellyfin instance or a controlled test configuration to verify both connection directions, plugin version, two servers, reconnect and duplicate replay. Do not change production until that is explicitly approved. Resource tests must measure idle CPU/RSS and actual compressed image on target hardware; benchmark results are not those measurements.
