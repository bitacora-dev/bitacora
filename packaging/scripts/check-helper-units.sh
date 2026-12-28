#!/usr/bin/env bash
# End-to-end check of the ADR-0005 spool helpers (bitacora-smart, bitacora-vpn,
# bitacora-dnf) against a real systemd and the directory tree that
# provision-user.sh creates. Unit tests cannot show this: whether a root helper
# with a restricted capability set can reach /var/lib/bitacora/spool, and
# whether the agent can then read what it wrote, depends on the real unit
# sandbox and the real ownership on disk.
#
# For each helper it starts the real unit once, requires it to exit 0, and
# checks the entry it published: root:bitacora 0640 inside the root:bitacora
# 0750 spool, readable and parseable by the unprivileged `bitacora` user (the
# agent's user), who still cannot write the directory, so it can never forge a
# helper's entry. A second run must replace the entry in place. A helper that
# finds nothing to read (no SMART-capable disk, no WireGuard or Tailscale, no
# dnf) still exits 0 and writes its entry with the reason in "errors". It also
# fails on any directive systemd reports as ignored or unknown in these units.
#
# Creates the bitacora user and its directories and installs the helpers and
# their units under /usr/libexec/bitacora and /etc/systemd/system. Timers are
# installed but never enabled. Run it only on a disposable host: a VM or a CI
# runner.
#
# Usage (as root):
#   check-helper-units.sh --install <repo-root> <binary-dir>
#
#   <binary-dir> holds bitacora-smart, bitacora-vpn and bitacora-dnf built with
#   CGO_ENABLED=0.
set -euo pipefail

SPOOL=/var/lib/bitacora/spool
LIBEXEC=/usr/libexec/bitacora
# helper name -> collector name of the entry it publishes
declare -A COLLECTOR=([bitacora-smart]=smart [bitacora-vpn]=vpn [bitacora-dnf]=dnfupdates)
HELPERS=(bitacora-smart bitacora-vpn bitacora-dnf)

fail() { echo "FAIL: $*" >&2; exit 1; }
step() { echo; echo "=== $* ==="; }

root=
bindir=
while [ $# -gt 0 ]; do
  case "$1" in
    --install) root=$2; bindir=$3; shift 3 ;;
    *) fail "unknown argument $1" ;;
  esac
done
[ -n "$root" ] && [ -n "$bindir" ] || fail "usage: $0 --install <repo-root> <binary-dir>"
[ "$(id -u)" -eq 0 ] || fail "must run as root"
[ -d /run/systemd/system ] || fail "systemd is not PID 1 here"
for tool in python3 runuser stat systemd-analyze journalctl; do
  command -v "$tool" >/dev/null || fail "$tool is required"
done

started_at=$(date +%s)

step "provision and install the helpers"
bash "$root/packaging/scripts/provision-user.sh"
install -d -o root -g root -m 0755 "$LIBEXEC"
for h in "${HELPERS[@]}"; do
  [ -x "$bindir/$h" ] || fail "$bindir/$h is missing"
  install -o root -g root -m 0755 "$bindir/$h" "$LIBEXEC/$h"
  install -o root -g root -m 0644 "$root/packaging/systemd/$h.service" \
    "$root/packaging/systemd/$h.timer" /etc/systemd/system/
done
systemctl daemon-reload

# The state directory is what a capability-restricted root cannot traverse
# without the bitacora group; check it is really the provisioned tree.
[ "$(stat -c '%U:%G %a' /var/lib/bitacora)" = "bitacora:bitacora 750" ] ||
  fail "/var/lib/bitacora is $(stat -c '%U:%G %a' /var/lib/bitacora)"
[ "$(stat -c '%U:%G %a' "$SPOOL")" = "root:bitacora 750" ] ||
  fail "$SPOOL is $(stat -c '%U:%G %a' "$SPOOL")"

step "no directive in the helper units is ignored or unknown"
units=()
for h in "${HELPERS[@]}"; do units+=("/etc/systemd/system/$h.service" "/etc/systemd/system/$h.timer"); done
verify_out=$(systemd-analyze verify "${units[@]}" 2>&1 || true)
echo "$verify_out" | grep -E 'bitacora-(smart|vpn|dnf)' && fail "systemd-analyze verify reports the lines above"

run_helper() { # helper
  local h=$1 status
  if ! systemctl start "$h.service"; then
    systemctl status "$h.service" --no-pager || true
    fail "$h.service did not exit 0"
  fi
  status="$(systemctl show -p Result --value "$h.service") $(systemctl show -p ExecMainStatus --value "$h.service")"
  [ "$status" = "success 0" ] || fail "$h.service ended with Result/ExecMainStatus '$status'"
}

# read_as_agent prints the collector name and timestamp of an entry, read by the
# bitacora user exactly as the agent reads it.
read_as_agent() { # path
  runuser -u bitacora -- cat "$1" |
    python3 -I -c 'import json,sys; e=json.load(sys.stdin); assert e["schema"]==1, e; print(e["collector"], e["ts"])'
}

for h in "${HELPERS[@]}"; do
  c=${COLLECTOR[$h]}
  entry=$SPOOL/$c.json
  step "$h: run once through its unit"
  rm -f "$entry"
  run_helper "$h"
  [ -f "$entry" ] || fail "$h exited 0 but wrote no $entry"
  meta=$(stat -c '%U:%G %a' "$entry")
  [ "$meta" = "root:bitacora 640" ] || fail "$entry is $meta, want root:bitacora 640"
  first=$(read_as_agent "$entry") || fail "the bitacora user cannot read or parse $entry"
  [ "${first%% *}" = "$c" ] || fail "$entry names collector '${first%% *}', want '$c'"
  echo "published $entry ($meta): $(python3 -I -c 'import json,sys; print(json.load(open(sys.argv[1])).get("errors"))' "$entry")"
  if runuser -u bitacora -- touch "$SPOOL/.agent-forgery" 2>/dev/null; then
    rm -f "$SPOOL/.agent-forgery"
    fail "the bitacora user can write $SPOOL and could forge helper entries"
  fi
  ls -A "$SPOOL" | grep -E "^\.$c-.*\.tmp$" && fail "$h left a temporary file behind"

  step "$h: a second run replaces the entry in place"
  sleep 1
  run_helper "$h"
  second=$(read_as_agent "$entry") || fail "the bitacora user cannot read $entry after the second run"
  [ "$second" != "$first" ] || fail "$h did not replace $entry"
  [ "$(stat -c '%U:%G %a' "$entry")" = "root:bitacora 640" ] || fail "$entry changed ownership on replace"
done

step "systemd reported nothing ignored for these units"
if journalctl --no-pager -o cat --since "@$started_at" \
  -u bitacora-smart.service -u bitacora-vpn.service -u bitacora-dnf.service |
  grep -iE 'ignoring|unknown (key|section)|has no effect'; then
  fail "systemd ignored a directive in a helper unit (lines above)"
fi

echo
echo "OK: ${HELPERS[*]} exit 0 under systemd and publish entries the agent can read"
