#!/bin/sh
# Print the additional Compose file for the operator's selected logging mode.
set -eu

mode_file=${1:-/opt/gkg/logging.mode}
conf_dir=${GKG_JOURNALD_CONF_DIR:-/etc/systemd/journald.conf.d}
fail() { printf 'gkg-box: %s\n' "$1" >&2; exit 1; }

if [ ! -e "$mode_file" ] && [ ! -L "$mode_file" ]; then
  exit 0
fi
[ -f "$mode_file" ] || fail 'logging.mode must be a regular file'

# Compare bytes so only a single optional final newline is accepted.
matches() {
  printf '%s' "$1" | cmp -s -- "$mode_file" - ||
    printf '%s\n' "$1" | cmp -s -- "$mode_file" -
}

if matches json-file; then
  exit 0
fi
matches journald || fail 'invalid or unreadable logging.mode; use journald or json-file'
[ -f "$conf_dir/50-gkg.conf" ] || fail 'journald requires the host drop-in 50-gkg.conf; run journald.sh first'
printf '%s\n' deploy/compose.journald.yml
