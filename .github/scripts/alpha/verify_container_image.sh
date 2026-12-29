#!/usr/bin/env bash
set -euo pipefail
image="$1"
platform="$2"
config="$3"
name="ww-alpha-ci-${platform##*/}"
volume="$name-data"
base=http://127.0.0.1:18081
push=ci-push-test-token-01234567890123456789
admin=ci-admin-test-token-0123456789012345678
cleanup() {
  local status=$?
  if [[ "$status" != 0 ]]; then
    echo "Smoke test failed for $platform" >&2
    docker logs "$name" 2>&1 || true
  fi
  docker rm -f "$name" >/dev/null 2>&1 || true
  docker volume rm "$volume" >/dev/null 2>&1 || true
  exit "$status"
}
trap cleanup EXIT
echo "Verifying loaded runtime image: $platform"
# Skopeo/Docker may normalize config JSON when importing into the Docker daemon.
# Verify exact uncompressed layer IDs and all OCI runtime configuration fields
# against the verified source config if the daemon's config digest differs.
docker image inspect "$image" | python3 -c '
import json, sys
from pathlib import Path
platform, digest = sys.argv[1:]
actual = json.load(sys.stdin)[0]
assert actual["Os"] + "/" + actual["Architecture"] == platform, actual["Architecture"]
expected = json.loads((Path("/tmp/watchweaver-alpha-oci-" + platform.split("/")[-1]) / "blobs" / "sha256" / digest.split(":")[-1]).read_text())
assert actual["RootFS"]["Layers"] == expected["rootfs"]["diff_ids"], "OCI rootfs layer mismatch"
for field, value in expected["config"].items():
    assert actual["Config"].get(field) == value, f"OCI runtime field mismatch: {field}"
print("Verified OCI rootfs and runtime config", digest, "loaded image", actual["Id"])
' "$platform" "$config"
docker run --rm --platform "$platform" --entrypoint sh "$image" -ec '
  test "$(id -u)" = 10001
  test -x /usr/local/bin/watchweaver-alpha
  test ! -e /src && test ! -e /data/watchweaver.db && test ! -e /data/watchweaver-alpha.db
  for bin in go node npm gcc git python3; do
    if command -v "$bin" >/dev/null; then echo "Unexpected tool: $bin" >&2; exit 1; fi
  done
'
echo "Verifying non-root startup, ingestion and restart: $platform"
docker volume create "$volume" >/dev/null
start() {
  docker run -d --name "$name" --platform "$platform" --read-only --cap-drop ALL \
    --security-opt no-new-privileges -p 127.0.0.1:18081:8080 \
    -e WATCHWEAVER_ALPHA_ADMIN_TOKEN="$admin" -e WATCHWEAVER_ALPHA_PUSH_TOKEN="$push" \
    -v "$volume:/data" "$image" >/dev/null
  for attempt in $(seq 1 60); do
    if curl -fsS "$base/readyz" >/dev/null; then return; fi
    sleep 1
  done
  docker logs "$name"
  return 1
}
event='{"schema_version":1,"event_id":"ci-event","event_type":"played","occurred_at":"2026-09-03T16:00:00Z","server":{"id":"ci-server","version":"10.11.0"},"plugin":{"version":"0.1.0","target_abi":"10.11.0.0"},"user":{"id":"ci-user"},"item":{"id":"ci-item","type":"movie","title":"Synthetic CI movie"},"playback":{"played":true}}'
post() {
  curl -sS -o /dev/null -w '%{http_code}' -X POST \
    -H "Authorization: Bearer $1" -H 'Content-Type: application/json' \
    -H 'Idempotency-Key: ci-event' -d "$event" "$base/api/v1/ingest/jellyfin/events"
}
start
curl -fsS "$base/healthz" >/dev/null
test "$(curl -sS -I -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $push" "$base/api/v1/ingest/jellyfin/events")" = 204
test "$(post wrong)" = 401
test "$(post "$push")" = 202
test "$(post "$push")" = 200
test "$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $push" "$base/api/status")" = 401
# Verify that server configuration is protected, redacted and persisted in the
# same isolated volume. The test remote points only at a closed container-local port.
test "$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $push" "$base/servers")" = 401
settings="$(curl -fsS -u "admin:$admin" "$base/servers")"
csrf="$(printf '%s' "$settings" | sed -n 's/.*name="csrf" value="\([^"]*\)".*/\1/p' | head -1)"
test -n "$csrf"
test "$(curl -sS -o /dev/null -w '%{http_code}' -u "admin:$admin" \
  --data-urlencode "csrf=$csrf" --data revision=1 --data action=save \
  --data name=ci-remote --data-urlencode url=http://127.0.0.1:1 \
  --data api_key=ci-remote-secret --data server_id=ci-server --data allow_http=1 "$base/servers")" = 303
# Create an explicit local identity and link the synthetic observed account.
test "$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $push" "$base/api/users")" = 401
curl -fsS -H "Authorization: Bearer $admin" "$base/api/diagnostics" | python3 -c 'import json,sys; d=json.load(sys.stdin); assert d["push"]["accepted"]==1 and d["push"]["duplicates"]==1 and d["stored_by_server"][0]["events"]==1'
test "$(curl -sS -o /dev/null -w '%{http_code}' -u "admin:$admin" \
  --data-urlencode "csrf=$csrf" --data revision=1 --data action=create --data name=CI-person "$base/users")" = 303
test "$(curl -sS -o /dev/null -w '%{http_code}' -u "admin:$admin" \
  --data-urlencode "csrf=$csrf" --data revision=2 --data action=link --data person_id=1 \
  --data source=jellyfin --data server_id=ci-server --data user_id=ci-user "$base/users")" = 303
# Verify history and an online SQLite snapshot before restarting the container.
curl -fsS -H "Authorization: Bearer $admin" "$base/api/history?person=1&media=movie" | python3 -c 'import json,sys; h=json.load(sys.stdin); assert len(h["events"])==1 and h["events"][0]["person_name"]=="CI-person"'
test "$(curl -sS -o /dev/null -w '%{http_code}' -u "admin:$admin" \
  --data-urlencode "csrf=$csrf" --data action=backup "$base/maintenance")" = 303
for attempt in $(seq 1 60); do
  job="$(curl -fsS -H "Authorization: Bearer $admin" "$base/api/maintenance" | python3 -c 'import json,sys; print(json.load(sys.stdin)["job"]["state"])')"
  if [[ "$job" == succeeded ]]; then break; fi
  if [[ "$job" == failed ]]; then exit 1; fi
  sleep 1
done
test "$job" = succeeded
curl -fsS -H "Authorization: Bearer $admin" "$base/api/maintenance" | python3 -c 'import json,sys; d=json.load(sys.stdin); assert len(d["backups"])==1 and d["backup_bytes"]>0'
docker stop "$name" >/dev/null
docker rm "$name" >/dev/null
start
test "$(post "$push")" = 200
curl -fsS -H "Authorization: Bearer $admin" "$base/api/status" | python3 -c 'import json,sys; s=json.load(sys.stdin); assert s["events"]==1; assert s["version"]==open("alpha/VERSION").read().strip()'
curl -fsS -H "Authorization: Bearer $admin" "$base/api/events/1" | python3 -c 'import json,sys; assert json.load(sys.stdin)["event_id"]=="ci-event"'
curl -fsS -u "admin:$admin" "$base/" | grep -F 'Synthetic CI movie' >/dev/null
curl -fsS -H "Authorization: Bearer $admin" "$base/api/users" | python3 -c 'import json,sys; d=json.load(sys.stdin); assert d["accounts"][0]["person_name"]=="CI-person"'
curl -fsS -H "Authorization: Bearer $admin" "$base/api/events" | python3 -c 'import json,sys; assert json.load(sys.stdin)[0]["person_name"]=="CI-person"'
curl -fsS -H "Authorization: Bearer $admin" "$base/api/maintenance" | python3 -c 'import json,sys; assert len(json.load(sys.stdin)["backups"])==1'


settings="$(curl -fsS -u "admin:$admin" "$base/servers")"
grep -F 'ci-remote' <<< "$settings" >/dev/null
if grep -F 'ci-remote-secret' <<< "$settings"; then echo "Remote key leaked" >&2; exit 1; fi
csrf="$(printf '%s' "$settings" | sed -n 's/.*name="csrf" value="\([^"]*\)".*/\1/p' | head -1)"
test -n "$csrf"
test "$(curl -sS -o /dev/null -w '%{http_code}' -u "admin:$admin" \
  --data-urlencode "csrf=$csrf" --data revision=1 --data action=delete --data original=ci-remote "$base/servers")" = 303
curl -fsS -H "Authorization: Bearer $admin" "$base/api/status" | python3 -c 'import json,sys; s=json.load(sys.stdin); assert s["events"]==1 and s["remotes"]==[]'

size="$(docker image inspect "$image" --format '{{.Size}}')"
stats="$(docker stats --no-stream --format '{{.MemUsage}} / {{.CPUPerc}}' "$name")"
echo "$platform: image bytes=$size; runtime memory / CPU: $stats"
if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  echo "- $platform: image bytes=$size; runtime memory / CPU: $stats; restart, settings, identity and backup persistence, history, diagnostics and dedup verified" >> "$GITHUB_STEP_SUMMARY"
fi
