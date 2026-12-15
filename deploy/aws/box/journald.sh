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
/bin/sh "$selector" "$mode_file" select-only >/dev/null || exit 1

cleanup() {
  # A successful rename consumes the temporary file, even if a signal
  # interrupted setup immediately after the rename.
  if [ "$installing" = 1 ] && [ ! -e "$tmp" ]; then
    if [ -n "$backup" ]; then
      mv -fT -- "$backup" "$conf" || exit 2
    else
      rm -f -- "$conf" || exit 1
    fi
    systemctl restart systemd-journald.service || :
  fi
  if [ -n "$tmp" ]; then rm -f -- "$tmp" || :; fi
  if [ -n "$backup" ]; then rm -f -- "$backup" || :; fi
}

setup() (
  tmp=
  backup=
  installing=0
  trap cleanup EXIT
  trap 'exit 1' HUP INT TERM

  # Hold the directory lock through cleanup so two setup runs cannot roll
  # back one another's changes.
  flock 9 || return 1
  check_destination
  tmp=$(mktemp "$conf_dir/.50-gkg.XXXXXX") || return 1
  printf '%s\n' '[Journal]' 'Storage=persistent' 'MaxRetentionSec=30day' \
    "SystemMaxUse=$max_use" 'RateLimitIntervalSec=30s' "RateLimitBurst=$burst" >"$tmp" || return 1
  if ! cmp -s "$tmp" "$conf"; then
    if [ -f "$conf" ]; then
      backup=$(mktemp "$conf_dir/.50-gkg.previous.XXXXXX") || return 1
      cp -p -- "$conf" "$backup" || return 1
    fi
    chmod 644 "$tmp" || return 1
    installing=1
    mv -fT -- "$tmp" "$conf" || return 1
  fi
  # Restart even when the drop-in is unchanged: an earlier run may have been
  # killed after publishing it and before journald applied it.
  systemctl restart systemd-journald.service || return 1
  journalctl --flush || return 1
  installing=0
)
status=0
{ mkdir -p -- "$conf_dir" && setup 9<"$conf_dir"; } >/dev/null 2>&1 || status=$?
case "$status" in
  0) ;;
  2) fail 'journal setup failed; previous drop-in saved in a .50-gkg.previous.* file' ;;
  *) fail 'journal setup failed' ;;
esac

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
