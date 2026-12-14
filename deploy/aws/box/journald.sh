#!/bin/sh
set -eu

conf_dir=${GKG_JOURNALD_CONF_DIR:-/etc/systemd/journald.conf.d}
conf=$conf_dir/50-gkg.conf

fail() { printf 'gkg-box: %s\n' "$1" >&2; exit 1; }

[ "$#" -eq 2 ] || fail 'usage: journald.sh <max-use> <burst>'
max_use=$1
burst=$2
case "$max_use" in
  *[KMGTPE]) size=${max_use%?} ;;
  *) size=$max_use ;;
esac
case "$size" in ''|*[!0-9]*) fail 'invalid journal disk limit' ;; esac
case "$burst" in ''|*[!0-9]*) fail 'invalid journal rate burst' ;; esac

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
