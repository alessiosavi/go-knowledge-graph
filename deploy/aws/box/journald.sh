#!/bin/sh
set -eu

mode=configure
if [ "${1:-}" = --compose-file ]; then
  mode=compose_file
  shift
fi
env_file=${1:-${GKG_ENV_FILE:-/opt/gkg/.env}}

# Read only the operational keys, using the box's single-line dotenv format.
# Quoting and comments around these literal values are allowed.
setting() {
  [ -f "$env_file" ] || return 0
  awk -v key="$1" '
    $0 ~ "^[[:space:]]*(export[[:space:]]+)?" key "[[:space:]]*=" {
      sub(/^[^=]*=[[:space:]]*/, "")
      sub(/[[:space:]]+#.*/, "")
      sub(/[[:space:]]+$/, "")
      first = substr($0, 1, 1)
      if ((first == "\042" || first == "\047") && substr($0, length($0)) == first) {
        $0 = substr($0, 2, length($0) - 2)
      }
      value = $0
    }
    END { print value }
  ' <"$env_file"
}

driver=$(setting GKG_LOG_DRIVER)
[ "${driver:-${GKG_LOG_DRIVER:-}}" = journald ] || exit 0
if [ "$mode" = compose_file ]; then
  printf '%s\n' deploy/compose.journald.yml
  exit 0
fi

fail() { printf 'gkg-box: %s\n' "$1" >&2; exit 1; }
max_use=$(setting GKG_JOURNAL_MAX_USE)
max_use=${max_use:-${GKG_JOURNAL_MAX_USE:-2G}}
burst=$(setting GKG_JOURNAL_RATE_BURST)
burst=${burst:-${GKG_JOURNAL_RATE_BURST:-20000}}
printf '%s\n' "$max_use" | awk 'NR == 1 && /^[0-9]+[KMGTPE]?$/ { valid = 1 } END { exit !(NR == 1 && valid) }' || fail 'invalid journal disk limit'
case "$burst" in *[!0-9]*) fail 'invalid journal rate burst' ;; esac

umask 022
conf_dir=${GKG_JOURNALD_CONF_DIR:-/etc/systemd/journald.conf.d}
conf=$conf_dir/50-gkg.conf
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

# journalctl reads oldest first. Emit only the timestamp, even if the entry
# includes multiline text. An empty journal produces no output.
journalctl --quiet --no-pager --utc -o short-iso CONTAINER_TAG=gkg 2>/dev/null |
  awk 'NR == 1 { if ($1 ~ /^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}[+-][0-9]{4}$/) print $1; exit }'
