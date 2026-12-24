#!/usr/bin/env bash
# Called under the host operations lock. Backups never enter the repo or image.
set -euo pipefail
umask 077
root=${GKG_ROOT:-/opt/gkg}
cd "$root"
compose=(docker compose --env-file "${GKG_ENV_FILE:-$root/.env}" -f deploy/docker-compose.yml)
backup=/var/backups/gkg
work=$(mktemp -d)
archive_tmp=
trap 'rm -rf "$work"; rm -f ${archive_tmp:+"$archive_tmp"}' EXIT
trap 'exit 1' HUP INT TERM
failed() { printf 'gkg-box: %s (private diagnostics withheld)\n' "$1" >&2; exit 1; }

# Both credentials expand in the Memgraph container, never on the host.
# shellcheck disable=SC2016
"${compose[@]}" exec -T memgraph sh -c '
  set -eu
  dir=/var/lib/memgraph/snapshots
  result=$(printf "CREATE SNAPSHOT;\n" |
    mgconsole --username "$MEMGRAPH_USER" --password "$MEMGRAPH_PASSWORD" --output-format=csv) || exit 1
  # mgconsole CSV emits a "path" header and a triple-quoted string value.
  # Use only the returned file, even if a scheduled snapshot is newer.
  quote="\"\"\""
  prefix=$(printf "\"path\"\n%s%s/" "$quote" "$dir")
  case "$result" in
    "$prefix"*"$quote") snapshot=${result#"$prefix"}; snapshot=${snapshot%"$quote"} ;;
    *) exit 2 ;;
  esac
  case "$snapshot" in
    ""|[!A-Za-z0-9_]*|*[!A-Za-z0-9_.-]*|*.tmp) exit 2 ;;
  esac
  [ -f "$dir/$snapshot" ] && [ ! -L "$dir/$snapshot" ] || exit 2
  printf "%s\n" "$snapshot"
  wc -c <"$dir/$snapshot"
' >"$work/snapshot" 2>"$work/error" || {
  [ "$?" -ne 2 ] || failed 'no completed snapshot found'
  failed 'snapshot command failed'
}
snapshot=$(sed -n '1p' "$work/snapshot")
bytes=$(awk 'NR==2 {print $1}' "$work/snapshot")
[[ "$bytes" =~ ^[0-9]+$ ]] && [ "$bytes" -gt 0 ] || failed 'invalid snapshot size'
mkdir -p "$backup"
available=$(df -Pk "$backup" | awk 'NR==2 {print $4}')
[[ "$available" =~ ^[0-9]+$ ]] || failed 'cannot determine free backup disk'
[ "$((available*1024))" -ge "$((bytes*2))" ] || failed 'free disk is less than twice the snapshot size'
archive=$backup/$(date -u +%Y%m%dT%H%M%SZ).tar
[ ! -e "$archive" ] || failed 'snapshot archive already exists for this timestamp'
archive_tmp=$(mktemp "$backup/.snapshot.XXXXXX")
# shellcheck disable=SC2016
"${compose[@]}" exec -T memgraph sh -c 'exec tar -C /var/lib/memgraph/snapshots -cf - "$1"' sh "$snapshot" >"$archive_tmp" 2>"$work/error" || failed 'snapshot archive failed'
chmod 0600 "$archive_tmp"
mv -f "$archive_tmp" "$archive"
printf '%s\n' "$archive"
