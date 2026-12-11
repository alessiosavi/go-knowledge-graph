#!/bin/sh
# Sourced as 15-validate-env.envsh before envsubst: validate directive values
# and export derived values into the template renderer's environment.
set -eu
LC_ALL=C
export LC_ALL
fail() { printf 'edge: invalid %s\n' "$1" >&2; exit 1; }
key=${GKG_API_KEY:-}
case "$key" in ''|*[!A-Za-z0-9._~+/=-]*) fail GKG_API_KEY ;; esac
[ "${#key}" -ge 16 ] && [ "${#key}" -le 256 ] || fail GKG_API_KEY
GKG_EDGE_ASSERTION_KEY=${GKG_EDGE_ASSERTION_KEY:-}
if [ "${GKG_AGENT_STATE:-off}" != off ] && [ -z "$GKG_EDGE_ASSERTION_KEY" ]; then
 fail 'GKG_EDGE_ASSERTION_KEY (required when GKG_AGENT_STATE is enabled)'
fi
if [ -n "$GKG_EDGE_ASSERTION_KEY" ]; then
 case "$GKG_EDGE_ASSERTION_KEY" in *[!A-Za-z0-9._~+/=-]*) fail GKG_EDGE_ASSERTION_KEY ;; esac
 [ "${#GKG_EDGE_ASSERTION_KEY}" -ge 16 ] && [ "${#GKG_EDGE_ASSERTION_KEY}" -le 256 ] || fail GKG_EDGE_ASSERTION_KEY
 [ "$GKG_EDGE_ASSERTION_KEY" != "$key" ] || fail GKG_EDGE_ASSERTION_KEY
fi
export GKG_EDGE_ASSERTION_KEY
name=${SERVER_NAME:-}
case "$name" in ''|*[!A-Za-z0-9.-]*) fail SERVER_NAME ;; esac
[ "${#name}" -le 253 ] || fail SERVER_NAME
printf '%s\n' "$name" | awk -F. '{
 for (i=1;i<=NF;i++) {
  if (i==NF && $i=="" && NF>1) continue
  if (length($i)<1 || length($i)>63 || $i ~ /^-/ || $i ~ /-$/) exit 1
 }
}' || fail SERVER_NAME
# These values also enter nginx directives; accept decimal numbers only.
number() {
 case "$2" in ''|*[!0-9]*) fail "$1" ;; esac
 [ "${#2}" -le 9 ] || fail "$1"
}
number EDGE_HSTS_MAX_AGE "${EDGE_HSTS_MAX_AGE:-0}"
# Ingest fetches and converts inside the request: the whole fetch budget
# (every proxied attempt and the waits between them) + converter budget +
# 60 s margin.
converter_timeout=${GKG_CONVERTER_TIMEOUT_S:-300}
number GKG_CONVERTER_TIMEOUT_S "$converter_timeout"
converter_timeout=$(printf '%s\n' "$converter_timeout" | awk '{printf "%d", $0}')
[ "$converter_timeout" -gt 0 ] || converter_timeout=300
fetch_timeout=${GKG_INGEST_FETCH_TIMEOUT_S:-30}
number GKG_INGEST_FETCH_TIMEOUT_S "$fetch_timeout"
fetch_timeout=$(printf '%s\n' "$fetch_timeout" | awk '{printf "%d", $0}')
[ "$fetch_timeout" -gt 0 ] || fetch_timeout=30
fetch_retries=${GKG_INGEST_FETCH_RETRIES:-3}
number GKG_INGEST_FETCH_RETRIES "$fetch_retries"
fetch_retries=$(printf '%s\n' "$fetch_retries" | awk '{printf "%d", $0}')
[ "$fetch_retries" -le 10 ] || fail 'GKG_INGEST_FETCH_RETRIES (must be between 0 and 10)'
# Waits before retries are 1, 2, 4, then 8 s each (gkg's backoff).
fetch_budget=$(( (fetch_retries + 1) * fetch_timeout ))
fetch_wait=1 fetch_try=0
while [ "$fetch_try" -lt "$fetch_retries" ]; do
 fetch_budget=$((fetch_budget + fetch_wait))
 [ "$fetch_wait" -ge 8 ] || fetch_wait=$((fetch_wait * 2))
 fetch_try=$((fetch_try + 1))
done
if [ -z "${EDGE_INGEST_TIMEOUT_S:-}" ]; then
 EDGE_INGEST_TIMEOUT_S=$((converter_timeout + fetch_budget + 60))
fi
number EDGE_INGEST_TIMEOUT_S "$EDGE_INGEST_TIMEOUT_S"
EDGE_INGEST_TIMEOUT_S=$(printf '%s\n' "$EDGE_INGEST_TIMEOUT_S" | awk '{printf "%d", $0}')
[ "$EDGE_INGEST_TIMEOUT_S" -ge "$((converter_timeout + 30))" ] || fail 'EDGE_INGEST_TIMEOUT_S (must be at least GKG_CONVERTER_TIMEOUT_S + 30 seconds)'
export EDGE_INGEST_TIMEOUT_S
# The image sources executable *.envsh files, but executes *.sh files.
# Compose mounts this script with the .envsh suffix so exports reach 20-envsubst.
# Upstream: https://github.com/nginx/docker-nginx-unprivileged/blob/main/entrypoint/docker-entrypoint.sh
agent_timeout=${GKG_AGENT_TIMEOUT_S:-60}
number GKG_AGENT_TIMEOUT_S "$agent_timeout"
# Normalize decimal inputs before shell arithmetic (leading zeros mean octal).
agent_timeout=$(printf '%s\n' "$agent_timeout" | awk '{printf "%d", $0}')
[ "$agent_timeout" -gt 0 ] || agent_timeout=60
if [ -z "${EDGE_ASK_TIMEOUT_S:-}" ]; then
 EDGE_ASK_TIMEOUT_S=$((agent_timeout + 30))
fi
number EDGE_ASK_TIMEOUT_S "$EDGE_ASK_TIMEOUT_S"
EDGE_ASK_TIMEOUT_S=$(printf '%s\n' "$EDGE_ASK_TIMEOUT_S" | awk '{printf "%d", $0}')
[ "$EDGE_ASK_TIMEOUT_S" -ge "$((agent_timeout + 15))" ] || fail 'EDGE_ASK_TIMEOUT_S (must be at least GKG_AGENT_TIMEOUT_S + 15 seconds)'
export EDGE_ASK_TIMEOUT_S
number EDGE_HTTPS_PORT "${EDGE_HTTPS_PORT:-443}"

# These blocks expand to zero bytes unless write maintenance is enabled.
EDGE_MAINTENANCE_MAP=
EDGE_MAINTENANCE_SERVER=
case "${EDGE_MAINTENANCE_MODE:-0}" in
 0) ;;
 1)
  EDGE_MAINTENANCE_MAP='map "$request_method:$uri" $edge_maintenance_write {
    default 0;
    "~^[^:]+:/healthz$" 0;
    "~^(POST|PUT|PATCH|DELETE):" 1;
}
'
  # Use an internal status reserved for the write guard so other local
  # errors keep their existing response, including any unrelated 503s.
  EDGE_MAINTENANCE_SERVER='    error_page 418 = @edge_maintenance;
    if ($edge_maintenance_write) { return 418; }
    location @edge_maintenance {
        auth_basic off;
        limit_req_dry_run on;
        default_type application/json;
        return 503 '\''{"error":"maintenance"}'\'';
    }
'
  ;;
 *) fail EDGE_MAINTENANCE_MODE ;;
esac
export EDGE_MAINTENANCE_MAP EDGE_MAINTENANCE_SERVER
