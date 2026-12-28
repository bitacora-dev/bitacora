#!/usr/bin/env bash
# End-to-end check of the ADR-0022 package executor against a real systemd and
# a real apt/dpkg. It plays the agent's part exactly as the agent does it —
# as the unprivileged `bitacora` user it stages a request in
# /var/lib/bitacora/package-actions/requests, reads the result the helper
# publishes, and acknowledges it — and checks what the helper reports.
#
# DESTRUCTIVE: it installs, upgrades and purges packages and, with
# --isolate-sources, disables every apt source but its own. Run it only on a
# disposable host: a VM or a CI runner. Never on a host you care about.
#
# Usage (as root):
#   check-package-executor.sh [--install <repo-root> <executor-binary>] [--isolate-sources] [scenario...]
#
#   --install          install the executor and its units as packaging/README.md
#                      describes ("Install the package executor") before checking.
#   --isolate-sources  keep only the local test repository, so `apt-get -y
#                      upgrade` upgrades nothing but the test packages (CI).
#                      Without it the upgrade also applies the host's real
#                      pending updates.
#   --jit-deb         test an upgrade of the supplied real ca-certificates-java
#                      deb with an already installed JRE (disposable CI only).
#   scenario           any of: success failure timeout (default: all three),
#                      or `prepare` alone: build the test packages, publish the
#                      conffile upgrade and leave the repository configured, to
#                      drive the same packages from real hub orders instead.
#
# Scenarios:
#   success  refresh, then apply an upgrade with a locally modified conffile:
#            both succeed, the result is readable by `bitacora`, the local
#            conffile is kept (new version left as .dpkg-dist), and the
#            acknowledged result is removed by the helper.
#   failure  apply an upgrade whose postinst fails: reported as failed with the
#            apt output and the `dpkg --audit` / `apt-get check` state.
#   timeout  apply an upgrade whose postinst hangs, with a 20s operation
#            timeout: reported as failed, timed out, with the same state; no
#            process of the upgrade survives.
# After each failing scenario the script, acting as the operator, purges the
# broken test package. The helper itself never repairs anything.
set -euo pipefail

WORK=/var/lib/bitacora-check
REPO=$WORK/repo
LIST=/etc/apt/sources.list.d/bitacora-check.list
DROPIN_DIR=/etc/systemd/system/bitacora-package-executor.service.d
DROPIN=$DROPIN_DIR/bitacora-check-timeout.conf
ACTIONS=/var/lib/bitacora/package-actions
UNIT=bitacora-package-executor.service
HOST_ID=check-host
isolate=0
scenarios=()

fail() { echo "FAIL: $*" >&2; exit 1; }
step() { echo; echo "=== $* ==="; }

while [ $# -gt 0 ]; do
  case "$1" in
    --install) install_root=$2; install_binary=$3; shift 3 ;;
    --isolate-sources) isolate=1; shift ;;
    --jit-deb) jit_deb=$2; shift 2 ;;
    success|failure|timeout|prepare) scenarios+=("$1"); shift ;;
    *) fail "unknown argument $1" ;;
  esac
done
[ ${#scenarios[@]} -gt 0 ] || scenarios=(success failure timeout)
[ "$(id -u)" -eq 0 ] || fail "must run as root"
[ -d /run/systemd/system ] || fail "systemd is not PID 1 here"
for tool in dpkg-deb apt-ftparchive python3 runuser; do
  command -v "$tool" >/dev/null || fail "$tool is required"
done

install_executor() {
  local root=$1 binary=$2
  step "install the executor as packaging/README.md describes"
  bash "$root/packaging/scripts/provision-user.sh"
  install -d -o root -g root -m 0755 /usr/libexec/bitacora
  install -o root -g root -m 0755 "$binary" /usr/libexec/bitacora/bitacora-package-executor
  install -o root -g root -m 0644 "$root/packaging/systemd/bitacora-package-executor.service" \
    "$root/packaging/systemd/bitacora-package-executor.path" /etc/systemd/system/
  install -d -o root -g bitacora -m 0750 /etc/bitacora
  if [ ! -f /etc/bitacora/actions.json ]; then
    printf '{"refresh_package_cache":true,"apply_pending_package_updates":true}\n' >/etc/bitacora/actions.json
    chown root:bitacora /etc/bitacora/actions.json
    chmod 0640 /etc/bitacora/actions.json
  fi
  systemctl daemon-reload
  systemctl enable --now bitacora-package-executor.path
}

restore() {
  rm -f "$LIST" "$DROPIN"
  systemctl daemon-reload || true
  if [ -d "$WORK/sources-backup" ]; then
    cp -a "$WORK/sources-backup/." /etc/apt/
    rm -rf "$WORK/sources-backup"
  fi
}
trap restore EXIT

# --- test packages ---------------------------------------------------------

build_deb() { # name version [postinst-body] [conffile-content]
  local name=$1 version=$2 postinst=${3:-} conffile=${4:-}
  local root=$WORK/build/$name-$version
  rm -rf "$root"
  mkdir -p "$root/DEBIAN" "$root/usr/share/$name"
  printf 'Package: %s\nVersion: %s\nArchitecture: all\nMaintainer: Bitacora check <check@bitacora.invalid>\nDescription: Bitacora package executor check package\n' \
    "$name" "$version" >"$root/DEBIAN/control"
  echo "$name $version" >"$root/usr/share/$name/version"
  if [ -n "$conffile" ]; then
    mkdir -p "$root/etc/bitacora-check"
    echo "$conffile" >"$root/etc/bitacora-check/$name.conf"
    echo "/etc/bitacora-check/$name.conf" >"$root/DEBIAN/conffiles"
  fi
  if [ -n "$postinst" ]; then
    printf '#!/bin/sh\n%s\n' "$postinst" >"$root/DEBIAN/postinst"
    chmod 0755 "$root/DEBIAN/postinst"
  fi
  dpkg-deb --root-owner-group --build "$root" "$WORK/debs/${name}_${version}_all.deb" >/dev/null
}

publish() { # deb basenames to place in the local repository
  rm -f "$REPO"/*.deb
  for deb in "$@"; do cp "$WORK/debs/$deb" "$REPO/"; done
  (cd "$REPO" && apt-ftparchive packages . >Packages)
  chmod -R a+rX "$WORK"
}

prepare() {
  step "prepare the local test repository and install version 1 of the test packages"
  rm -rf "$WORK/build" "$WORK/debs" "$REPO"
  mkdir -p "$WORK/debs" "$REPO"
  chmod 0755 "$WORK"
  build_deb bitacora-check-conffile 1 "" "setting=1"
  build_deb bitacora-check-conffile 2 "" "setting=2"
  build_deb bitacora-check-fail 1
  build_deb bitacora-check-fail 2 'echo "bitacora-check-fail: simulated configure failure" >&2; exit 1'
  build_deb bitacora-check-slow 1
  build_deb bitacora-check-slow 2 'echo "bitacora-check-slow: configuring"; exec sleep 600'
  if [ "$isolate" = 1 ] && [ ! -d "$WORK/sources-backup" ]; then
    mkdir -p "$WORK/sources-backup/sources.list.d"
    [ -f /etc/apt/sources.list ] && mv /etc/apt/sources.list "$WORK/sources-backup/"
    find /etc/apt/sources.list.d -maxdepth 1 -type f ! -name bitacora-check.list \
      -exec mv -t "$WORK/sources-backup/sources.list.d/" {} +
  fi
  echo "deb [trusted=yes] file:$REPO ./" >"$LIST"
  publish
  dpkg --purge bitacora-check-conffile bitacora-check-fail bitacora-check-slow >/dev/null 2>&1 || true
  rm -rf /etc/bitacora-check
  dpkg -i "$WORK/debs/bitacora-check-conffile_1_all.deb" >/dev/null
  # The operator's local change that an unattended upgrade must keep.
  echo "setting=local" >/etc/bitacora-check/bitacora-check-conffile.conf
}

# --- the agent's side ------------------------------------------------------

stage() { # id operation — exactly what packageexecutor.Enqueue writes
  local id=$1 operation=$2
  local expires_at_ms=$(( $(date +%s) * 1000 + 120000 ))
  runuser -u bitacora -- sh -c "umask 027; printf '%s' '{\"id\":\"$id\",\"operation\":\"$operation\",\"host_id\":\"$HOST_ID\",\"expires_at_ms\":$expires_at_ms}' >'$ACTIONS/requests/.tmp-check-$id' && mv '$ACTIONS/requests/.tmp-check-$id' '$ACTIONS/requests/$id.json'"
}

acknowledge() { # id — exactly what packageexecutor.Acknowledge writes
  local id=$1
  runuser -u bitacora -- sh -c "umask 027; : >'$ACTIONS/requests/.tmp-check-ack-$id' && mv '$ACTIONS/requests/.tmp-check-ack-$id' '$ACTIONS/requests/$id.ack'"
}

wait_result() { # id timeout-seconds — prints the result as the agent reads it
  local id=$1 limit=$2 waited=0 file=$ACTIONS/results/$1.json
  until [ -f "$file" ] && [ "$(systemctl is-active "$UNIT" || true)" != activating ]; do
    sleep 2; waited=$((waited + 2))
    [ "$waited" -lt "$limit" ] || { systemctl status "$UNIT" --no-pager || true; fail "no result for $id after ${limit}s"; }
  done
  runuser -u bitacora -- cat "$file" || fail "result $id is not readable by the agent user"
}

field() { # json-file-content field
  printf '%s' "$1" | python3 -I -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]])' "$2"
}

expect_contains() { # haystack needle what
  case "$1" in *"$2"*) ;; *) echo "$1" >&2; fail "$3: missing \"$2\"" ;; esac
}

expect_removed_after_ack() { # id
  local id=$1 waited=0
  acknowledge "$id"
  while [ -e "$ACTIONS/results/$id.json" ] || [ -e "$ACTIONS/requests/$id.ack" ]; do
    sleep 1; waited=$((waited + 1))
    [ "$waited" -lt 30 ] || fail "acknowledged result $id was not removed by the helper"
  done
  echo "acknowledged result $id removed by the helper"
}

run_operation() { # id operation timeout -> result JSON on stdout
  stage "$1" "$2"
  wait_result "$1" "$3"
}

check_metadata() { # result id operation status
  [ "$(field "$1" id)" = "$2" ] || fail "result id"
  [ "$(field "$1" operation)" = "$3" ] || fail "result operation"
  [ "$(field "$1" status)" = "$4" ] || { echo "$1" >&2; fail "status is $(field "$1" status), want $4"; }
  ls -l "$ACTIONS/results/$2.json"
  [ "$(stat -c %G "$ACTIONS/results/$2.json")" = bitacora ] || fail "result group is not bitacora"
}

refresh() { # id
  local result
  result=$(run_operation "$1" refresh-package-cache 600)
  check_metadata "$result" "$1" refresh-package-cache success
  expect_removed_after_ack "$1"
}

scenario_success() {
  step "success: refresh, then apply with a locally modified conffile"
  publish bitacora-check-conffile_2_all.deb
  # Underscore and dash: the hub issues base64url request IDs.
  refresh "check_refresh-1"
  local result
  result=$(run_operation "check_apply-1" apply-pending-package-updates 1500)
  check_metadata "$result" "check_apply-1" apply-pending-package-updates success
  [ "$(dpkg-query -W -f='${Version}' bitacora-check-conffile)" = 2 ] || fail "conffile package not upgraded"
  [ "$(cat /etc/bitacora-check/bitacora-check-conffile.conf)" = "setting=local" ] || fail "local conffile was overwritten"
  [ -f /etc/bitacora-check/bitacora-check-conffile.conf.dpkg-dist ] || fail "new conffile version not left as .dpkg-dist"
  dpkg --audit | grep . && fail "dpkg --audit reports problems after a successful upgrade"
  echo "conffile kept: $(cat /etc/bitacora-check/bitacora-check-conffile.conf); new version in .dpkg-dist"
  expect_removed_after_ack "check_apply-1"
}

scenario_failure() {
  step "failure: apply an upgrade whose postinst fails"
  dpkg -i "$WORK/debs/bitacora-check-fail_1_all.deb" >/dev/null
  publish bitacora-check-conffile_2_all.deb bitacora-check-fail_2_all.deb
  refresh "check_refresh-2"
  local result output
  result=$(run_operation "check_apply-2" apply-pending-package-updates 1500)
  check_metadata "$result" "check_apply-2" apply-pending-package-updates failed
  output=$(field "$result" output)
  echo "$output" | tail -25
  expect_contains "$output" "simulated configure failure" "failed apply output"
  expect_contains "$output" "no repair was attempted" "failed apply output"
  expect_contains "$output" '$ /usr/bin/dpkg --audit' "failed apply package state"
  expect_contains "$output" "bitacora-check-fail" "failed apply package state"
  expect_contains "$output" '$ /usr/bin/apt-get check' "failed apply package state"
  expect_removed_after_ack "check_apply-2"
  echo "operator repair (not the helper): dpkg --purge bitacora-check-fail"
  dpkg --purge bitacora-check-fail >/dev/null
  publish bitacora-check-conffile_2_all.deb
}

scenario_timeout() {
  step "timeout: apply an upgrade whose postinst hangs, with -operation-timeout=20s"
  mkdir -p "$DROPIN_DIR"
  printf '[Service]\nExecStart=\nExecStart=/usr/libexec/bitacora/bitacora-package-executor -operation-timeout=20s\n' >"$DROPIN"
  systemctl daemon-reload
  dpkg -i "$WORK/debs/bitacora-check-slow_1_all.deb" >/dev/null
  publish bitacora-check-conffile_2_all.deb bitacora-check-slow_2_all.deb
  refresh "check_refresh-3"
  local result output started finished
  result=$(run_operation "check_apply-3" apply-pending-package-updates 300)
  check_metadata "$result" "check_apply-3" apply-pending-package-updates failed
  output=$(field "$result" output)
  echo "$output" | tail -25
  started=$(date -d "$(field "$result" started_at)" +%s)
  finished=$(date -d "$(field "$result" finished_at)" +%s)
  echo "reported after $((finished - started))s"
  [ $((finished - started)) -lt 120 ] || fail "timeout was not enforced"
  expect_contains "$output" "timed out after 20s and was terminated" "timed-out apply output"
  expect_contains "$output" "no repair was attempted" "timed-out apply output"
  expect_contains "$output" "bitacora-check-slow" "timed-out apply package state"
  case "$output" in *"Could not get lock"*) fail "the state was read while the timed-out dpkg still held its lock" ;; esac
  if pgrep -f "sleep 600" >/dev/null; then fail "the hung maintainer script survived the timeout"; fi
  expect_removed_after_ack "check_apply-3"
  rm -f "$DROPIN"
  systemctl daemon-reload
  echo "operator repair (not the helper): dpkg --purge bitacora-check-slow"
  dpkg --purge bitacora-check-slow >/dev/null
  publish bitacora-check-conffile_2_all.deb
}

scenario_jit() {
  step "upgrade ca-certificates-java with a real JRE under the service sandbox"
  local version result output cert
  version=$(dpkg-deb -f "$jit_deb" Version)
  [ "$(dpkg-deb -f "$jit_deb" Package)" = ca-certificates-java ] || fail "not ca-certificates-java"
  command -v java >/dev/null || fail "a JRE must be installed before the JIT scenario"
  # Repack the same real package with an older version so apt upgrade exercises
  # its unmodified maintainer script without depending on an archived release.
  dpkg-deb -R "$jit_deb" "$WORK/java-old"
  sed -i "s/^Version: .*/Version: ${version}~bitacora1/" "$WORK/java-old/DEBIAN/control"
  dpkg-deb --root-owner-group --build "$WORK/java-old" "$WORK/debs/java-old.deb" >/dev/null
  dpkg --force-downgrade -i "$WORK/debs/java-old.deb" >/dev/null
  cp "$jit_deb" "$WORK/debs/ca-certificates-java.deb"
  # Ensure the real postinst has certificate work to perform and thus starts
  # the JRE, even if the runner's certificate triggers are already up to date.
  cert=$(find /etc/ssl/certs -maxdepth 1 -name '*.pem' -print -quit)
  [ -n "$cert" ] || fail "no certificate available for the Java postinst"
  mkdir -p /var/lib/ca-certificates-java
  printf '+%s\n' "$cert" >/var/lib/ca-certificates-java/pending
  mkdir -p "$DROPIN_DIR"
  printf '[Service]\nEnvironment="JAVA_TOOL_OPTIONS=-XX:+PrintCompilation"\n' >"$DROPIN"
  systemctl daemon-reload
  publish bitacora-check-conffile_2_all.deb ca-certificates-java.deb
  refresh "check_refresh-jit"
  result=$(run_operation "check_apply-jit" apply-pending-package-updates 1500)
  output=$(field "$result" output)
  echo "$output"
  check_metadata "$result" "check_apply-jit" apply-pending-package-updates success
  [ "$(dpkg-query -W -f='${Version}' ca-certificates-java)" = "$version" ] || fail "Java package was not upgraded"
  expect_contains "$output" "Picked up JAVA_TOOL_OPTIONS" "Java postinst execution"
  # PrintCompilation emits timestamp, compilation ID, flags and method name.
  # A bare java.lang substring could instead be an exception or a class name.
  printf '%s\n' "$output" | grep -E '^[[:space:]]*[0-9]+[[:space:]]+[0-9]+.*java[./]lang[./]' >/dev/null || \
    fail "Java postinst did not report a compiled method"
  expect_removed_after_ack "check_apply-jit"
  rm -f "$DROPIN"
  systemctl daemon-reload
}

if [ -n "${install_root:-}" ]; then
  install_executor "$install_root" "$install_binary"
fi
systemctl is-active --quiet bitacora-package-executor.path || fail "bitacora-package-executor.path is not active"
[ "$(systemctl show --property=TimeoutStartUSec --value bitacora-package-executor.service)" = "30min" ] || fail "executor unit must enforce the 30-minute start timeout"
prepare
if [ "${scenarios[*]}" = prepare ]; then
  publish bitacora-check-conffile_2_all.deb
  trap - EXIT
  step "prepared $REPO (listed in $LIST); debs in $WORK/debs"
  exit 0
fi
for scenario in "${scenarios[@]}"; do
  "scenario_$scenario"
done
if [ -n "${jit_deb:-}" ]; then
  scenario_jit
fi
step "all package executor checks passed: ${scenarios[*]}"
