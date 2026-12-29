# Alpha.1 ingestion audit and Alpha.2 changes

Scope: isolated Go receiver, SQLite transactions, outbound plugin SSE, configuration, admin inspection, Docker/CI. No plugin or production changes. Reviewed existing plugin v1 contract (HEAD/POST, 202 durable acceptance, 200 duplicate, retryable 429/5xx, and SSE). This is a code review and regression suite, not an external penetration test.

| Finding | Change or retained control |
| --- | --- |
| SQLite settings must survive restart without touching legacy data | Schema 2 adds a singleton remote configuration row; schema 1 alpha events and fingerprints are preserved. Legacy application IDs remain rejected. |
| SQLite filename ambiguity and permissions | Resolve literal filenames as encoded file URIs; refuse symlinks, nonregular files and group/other-accessible databases. Require WAL; configure FULL synchronous and busy timeout on every connection. Use a private volume/directory. |
| Durable acknowledgment and concurrent duplicates | Unique source/server/event key and serialized SQL transaction retained. No success on failed writes; concurrent duplicate, conflict, cross-transport and restart tests retained. |
| Resource exhaustion from concurrent push | 32 in-flight authenticated push requests, 64 KiB body, read/header timeouts; return retryable 429 under load. SSE frame size bounded and stale stream cancelled. No unbounded queue. |
| Admin access and browser safety | Separate admin/push tokens, constant-time checks, no-store, deny framing, strict CSP and no-referrer. Explicit POST-only mutations, per-process random CSRF token, cross-site fetch rejection and stale revision checks. |
| Outbound credential disclosure | HTTPS default, HTTP explicit LAN opt-in, rejects userinfo/query/fragment, no proxies or redirects; server ID pin, optional user filters. Saved keys never returned by UI or status; changed URLs require a newly entered key. |
| Applying edits while receiving events | Persist first, cancel/join modified or removed workers, retain other workers, then start new ones. Deletion does not delete event data. Status resets for changed connections. |
| Bootstrap and rollback | Startup file seeds only once, including empty lists; SQLite then owns remotes. Rollback to alpha.1 requires a stopped pre-upgrade backup, not opening schema 2 with the older binary. |

## Remaining boundaries

- Shared push token authenticates the existing plugin connection, not individual server identity. Anyone with that token can claim a server ID. Per-server push credentials would require a deliberate compatibility design; keep the token private.
- SSE plugin replay is bounded to 256 in-memory events; outages, plugin restart, or prolonged database failure can lose history. No backfill added; push's existing durable queue remains the stronger delivery mode.
- API keys and viewing records are plaintext at rest. Protect the data volume, backups and startup config. Separate TLS/VPN transport is required on untrusted networks. Admin is a privileged operator permitted to reach private LAN addresses; no arbitrary untrusted user-controlled remote URLs.
- SQLite disk exhaustion, unexpected termination, or operator deletion cannot be made impossible by this application. No online backup/retention tooling or multi-instance support in this slice.
- Verification here uses synthetic fixtures and disposable databases; actual plugin traffic from multiple real Jellyfin servers, target-host idle resource usage and a restore drill remain acceptance tasks.

## Alpha.3–4 follow-up

- Bounded in-memory counters and redacted error codes separate new/replayed/filtered/rejected SSE events, retry attempts, reconnects and push outcomes. Durable server totals derive from committed rows. No telemetry writes or unbounded logs. The replay gap indicator warns after a disconnect; exact missed event counts are not possible with the current plugin.
- Schema 3 introduces explicit local profiles and unique source/server/user account links. Foreign keys are enabled for every connection; identity edits are authenticated, CSRF-protected, revision-checked and transactional. No automatic username merge, no changes to event fingerprints, no deletion of linked profiles. Existing events are discovered through an index rather than backfilled into a second event table.
- Identity mappings change the current display of historical events; raw event JSON remains immutable. This is not a per-user authorization boundary. A compromised shared push token can still spoof server/user IDs; treat observed accounts as untrusted until explicitly verified.

## Alpha.5–6 follow-up

- History is admin-only, parameterized, cursor-paginated and limited to 50 results. Search is literal and bounded; four-second query deadline, no new dependency or index. Original envelopes are escaped when displayed and never edited.
- Maintenance is explicit and CSRF-protected; one on-demand job, no periodic disk work. Separate read-only source connection, private snapshot directory, no overwrite, quick integrity/foreign-key checks, file and directory sync, maximum 20 backups. Full integrity check is manual. No export/download, remote upload, automated retention or restore endpoint. Status contains filenames/sizes and fixed result codes only.
- Backups contain the unencrypted remote credentials and event records. Local snapshots cannot replace off-host backups. Large databases can incur temporary disk/WAL usage. A cancelled job can leave a hidden partial file after abrupt shutdown; only remove such files when stopped and confirmed abandoned.
- Health probes expose status only; database readiness has a two-second deadline. No upstream completeness guarantee. No schema change from Alpha.4.
