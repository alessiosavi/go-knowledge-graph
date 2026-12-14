#!/bin/sh
set -eu

mode=configure
case "${1:-}" in
  --compose-file|--checked-compose-file) mode=$1; shift ;;
esac
env_file=${1:-${GKG_ENV_FILE:-/opt/gkg/.env}}
conf_dir=${GKG_JOURNALD_CONF_DIR:-/etc/systemd/journald.conf.d}
conf=$conf_dir/50-gkg.conf

fail() { printf 'gkg-box: %s\n' "$1" >&2; exit 1; }

# Read only the operational keys, using the box's single-line dotenv format.
# Quoting and comments around these literal values are allowed.
setting() {
  [ -e "$env_file" ] || return 0
  [ -f "$env_file" ] || fail 'journal environment must be a regular file'
  awk -v key="$1" -v literal="$2" '
    {
      sub(/^[[:space:]]*/, "")
      sub(/^export[[:space:]]+/, "")
      if ($0 !~ ("^" key "([^A-Za-z0-9_]|$)")) next
      if ($0 !~ ("^" key "[[:space:]]*=")) exit 1
      sub(/^[^=]*=/, "")
      sub(/[[:space:]]+#.*/, "")
      sub(/^[[:space:]]+/, "")
      sub(/[[:space:]]+$/, "")
      first = substr($0, 1, 1)
      if (length($0) >= 2 && (first == "\042" || first == "\047") && substr($0, length($0)) == first) {
        $0 = substr($0, 2, length($0) - 2)
      }
      if ($0 != "" && $0 !~ ("^(" literal ")$")) exit 1
      value = $0
    }
    END { print value }
  ' <"$env_file" || fail "invalid $1; use a single-line literal assignment"
}

driver=$(setting GKG_LOG_DRIVER 'journald|json-file')
case "${driver:-${GKG_LOG_DRIVER:-}}" in
  ''|json-file) exit 0 ;;
  journald) ;;
  *) fail 'invalid GKG_LOG_DRIVER; use journald or json-file' ;;
esac
if [ "$mode" != configure ]; then
  if [ "$mode" = --checked-compose-file ] && [ ! -f "$conf" ]; then
    fail 'journald requires the host drop-in 50-gkg.conf; configure the host journal first'
  fi
  printf '%s\n' deploy/compose.journald.yml
  exit 0
fi

max_use=$(setting GKG_JOURNAL_MAX_USE '[0-9]+[KMGTPE]?')
max_use=${max_use:-${GKG_JOURNAL_MAX_USE:-2G}}
burst=$(setting GKG_JOURNAL_RATE_BURST '[0-9]+')
burst=${burst:-${GKG_JOURNAL_RATE_BURST:-20000}}
printf '%s\n' "$max_use" | awk 'NR == 1 && /^[0-9]+[KMGTPE]?$/ { valid = 1 } END { exit !(NR == 1 && valid) }' || fail 'invalid journal disk limit'
case "$burst" in *[!0-9]*) fail 'invalid journal rate burst' ;; esac

umask 022
pending=$conf_dir/.50-gkg.restart-pending
mkdir -p "$conf_dir"
tmp=$(mktemp "$conf_dir/.50-gkg.XXXXXX")
trap 'rm -f "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
printf '%s\n' '[Journal]' 'Storage=persistent' 'MaxRetentionSec=30day' \
  "SystemMaxUse=$max_use" 'RateLimitIntervalSec=30s' "RateLimitBurst=$burst" >"$tmp"
if ! cmp -s "$tmp" "$conf"; then
  # A retry must restart journald if the previous invocation published the
  # drop-in but did not complete the restart.
  : >"$pending"
  chmod 644 "$tmp"
  mv -f "$tmp" "$conf"
fi
if [ -f "$pending" ]; then
  systemctl restart systemd-journald.service >/dev/null 2>&1 || fail 'journal restart failed'
  rm -f "$pending"
fi
journalctl --flush >/dev/null 2>&1 || fail 'journal flush failed'

# Read oldest first and retain only the timestamp. Let awk drain the stream
# so journalctl can report read errors, and publish the timestamp on success.
oldest=$(bash -o pipefail -c '
  journalctl --quiet --no-pager --utc -o short-iso CONTAINER_TAG=gkg 2>/dev/null |
    awk "$1"
' -- 'NR == 1 && $1 ~ /^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}[+-][0-9]{4}$/ { print $1 }') ||
  fail 'journal read failed'
if [ -n "$oldest" ]; then
  printf '%s\n' "$oldest"
fi
