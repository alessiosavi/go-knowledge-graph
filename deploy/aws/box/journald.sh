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
check_destination() {
  if [ -L "$conf" ] || { [ -e "$conf" ] && [ ! -f "$conf" ]; }; then
    fail 'journal drop-in destination must be a regular file'
  fi
}
check_destination
selector=$(dirname -- "$0")/logging-mode.sh
mode_file=${LOGGING_MODE_FILE:-}
journal_override=$(/bin/sh "$selector" "$mode_file" select-only) || exit 1

tmp=
unapplied=0
discard_unapplied() {
  if [ "$unapplied" = 1 ] && rm -f -- "$conf" 2>/dev/null; then
    unapplied=0
  fi
}
cleanup() {
  discard_unapplied
  if [ -n "$tmp" ]; then rm -f -- "$tmp" 2>/dev/null || :; fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

setup() {
  mkdir -p -- "$conf_dir" || return 1
  tmp=$(mktemp "$conf_dir/.50-gkg.XXXXXX") || return 1
  printf '%s\n' '[Journal]' 'Storage=persistent' 'MaxRetentionSec=30day' \
    "SystemMaxUse=$max_use" 'RateLimitIntervalSec=30s' "RateLimitBurst=$burst" >"$tmp" || return 1
  if ! cmp -s "$tmp" "$conf"; then
    chmod 644 "$tmp" && mv -fT -- "$tmp" "$conf" || return 1
    unapplied=1
    systemctl restart systemd-journald.service || return 1
  fi
  unapplied=1
  journalctl --flush || return 1
  unapplied=0
}
if ! setup >/dev/null 2>&1; then
  check_destination
  # A missing drop-in lets startup warn and lets the next setup retry.
  discard_unapplied
  [ -n "$journal_override" ] || fail 'journal setup failed'
  /bin/sh "$selector" "$mode_file" warn-volatile
fi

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
