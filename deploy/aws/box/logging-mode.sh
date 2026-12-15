#!/bin/sh
# Print the additional Compose file for the operator's selected logging mode.
set -eu

mode_file=${1:-/opt/gkg/logging.mode}
conf_dir=${GKG_JOURNALD_CONF_DIR:-/etc/systemd/journald.conf.d}
fail() { printf 'gkg-box: %s\n' "$1" >&2; exit 1; }
warn_volatile() {
  printf '%s\n' 'gkg-box: warning: logs go to the volatile journal until deploy/aws/box/journald.sh is run' >&2
}

# Setup owns the warning when applying the drop-in fails.
if [ "${2:-}" = warn-volatile ]; then
  warn_volatile
  exit 0
fi

if [ ! -e "$mode_file" ] && [ ! -L "$mode_file" ]; then
  # A status check also looks missing below an unsearchable parent. Walk
  # past absent directories to check the nearest existing ancestor.
  parent=$(dirname -- "$mode_file")
  while [ ! -d "$parent" ]; do
    if [ -e "$parent" ] || [ -L "$parent" ]; then
      fail 'logging.mode parent is inaccessible'
    fi
    parent=$(dirname -- "$parent")
  done
  [ -x "$parent" ] || fail 'logging.mode parent is inaccessible'
  exit 0
fi
[ -f "$mode_file" ] || fail 'logging.mode must be a regular file'
[ -r "$mode_file" ] || fail 'logging.mode is unreadable'

# Compare bytes so only a single optional final newline is accepted.
matches() {
  printf '%s' "$1" | cmp -s -- "$mode_file" - ||
    printf '%s\n' "$1" | cmp -s -- "$mode_file" -
}

if matches json-file; then
  exit 0
fi
matches journald || fail 'invalid or unreadable logging.mode; use journald or json-file'
if [ "${2:-}" != select-only ] && [ ! -f "$conf_dir/50-gkg.conf" ]; then
  warn_volatile
fi
printf '%s\n' deploy/compose.journald.yml
