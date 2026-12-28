#!/usr/bin/env bash
# End-to-end check that the hub image runs the hub as an unprivileged user and
# that upgrading from an image that ran it as root needs no manual step.
#
# Volumes are populated the way the PREVIOUS image left them (everything owned
# by root, directories 0700, files 0600, including a local-auth credential),
# then the image under test is started on them:
#
#   1. default start (as root): the hub process has uid/gid 10001, every file
#      in both volumes now belongs to 10001, the hub listens, and it did NOT
#      fall back to first-run setup (no install token);
#   2. a symlink planted in the volume is re-owned itself and its target
#      outside the volume is untouched;
#   3. a second start migrates nothing (no ownership message);
#   4. rollback: the old way of running (root, no entrypoint) starts on the
#      migrated volumes and still reads the credential;
#   5. --user 10001:10001 on a fresh named volume works with no chown;
#   6. --user 10001:10001 on a root-owned volume stops with the actionable
#      message (path, uid, chown) and does not start first-run setup;
#   7. a read-only, root-owned /etc/bitacora does not crash-loop silently: the
#      entrypoint warns and the hub names the unreadable credential.
#
# Needs only a Docker daemon. It creates and removes volumes and containers
# prefixed bitacora-nonroot-check.
#
# Usage: check-hub-non-root.sh <hub-image>
set -euo pipefail

IMAGE=${1:?usage: $0 <hub-image>}
P=bitacora-nonroot-check
UIDGID=10001

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "PASS: $*"; }
step() { echo; echo "=== $* ==="; }

cleanup() {
  local id
  for id in $(docker ps -aq --filter "name=$P"); do docker rm -f "$id" >/dev/null 2>&1 || true; done
  for id in $(docker volume ls -q --filter "name=$P"); do docker volume rm -f "$id" >/dev/null 2>&1 || true; done
}
trap cleanup EXIT
cleanup

command -v docker >/dev/null || fail "docker is required"

# populate_old_layout <data-volume> <etc-volume>: what the previous image left.
populate_old_layout() {
  docker run --rm --user 0 --entrypoint sh -v "$1:/var/lib/bitacora" -v "$2:/etc/bitacora" "$IMAGE" -c '
    set -e
    mkdir -p /var/lib/bitacora/db /var/lib/bitacora/metrics/raw/2026 /var/lib/bitacora/logs
    echo data >/var/lib/bitacora/metrics/raw/2026/segment.dat
    chmod 0700 /var/lib/bitacora /var/lib/bitacora/db /var/lib/bitacora/metrics /var/lib/bitacora/logs
    chmod 0600 /var/lib/bitacora/metrics/raw/2026/segment.dat
    ln -s /etc/passwd /var/lib/bitacora/planted
    cat >/etc/bitacora/local-auth.json <<JSON
{"version":1,"password":{"salt":"c2FsdA","hash":"aGFzaA"},"totp":{"nonce":"bm9uY2U","ciphertext":"Y2lwaGVy"},"recovery_codes":[],"session_generation":1}
JSON
    head -c 32 /dev/urandom >/etc/bitacora/local-auth.key
    chmod 0600 /etc/bitacora/local-auth.json /etc/bitacora/local-auth.key
    chmod 0700 /etc/bitacora
    chown -R 0:0 /var/lib/bitacora /etc/bitacora
    chown -h 0:0 /var/lib/bitacora/planted
  '
}

wait_listening() { # container
  for _ in $(seq 1 40); do
    docker logs "$1" 2>&1 | grep -q 'listening on' && return 0
    [ "$(docker inspect -f '{{.State.Running}}' "$1")" = true ] || return 1
    sleep 1
  done
  return 1
}

process_ids() { docker exec "$1" sh -c "grep -E '^(Uid|Gid):' /proc/1/status | tr '\t' ' '"; }

not_owned() { # volume path: entries not owned by 10001:10001
  docker run --rm --user 0 --entrypoint sh -v "$1:/v" "$IMAGE" -c "find /v -xdev \\( ! -user $UIDGID -o ! -group $UIDGID \\) | head"
}

step "migration of volumes written by the previous (root) image"
populate_old_layout "$P-data" "$P-etc"
docker run -d --name "$P-a" -v "$P-data:/var/lib/bitacora" -v "$P-etc:/etc/bitacora" "$IMAGE" >/dev/null
wait_listening "$P-a" || { docker logs "$P-a" >&2; fail "the hub did not start on migrated volumes"; }
pass "hub started on root-owned volumes with no manual step"
ids=$(process_ids "$P-a")
grep -q "^Uid: $UIDGID $UIDGID $UIDGID $UIDGID" <<<"$ids" || fail "hub uid is not $UIDGID: $ids"
grep -q "^Gid: $UIDGID $UIDGID $UIDGID $UIDGID" <<<"$ids" || fail "hub gid is not $UIDGID: $ids"
pass "hub process runs as $UIDGID:$UIDGID (real, effective, saved, fs)"
[ "$(docker exec "$P-a" sh -c "grep -c '^CapEff:[[:space:]]*0000000000000000' /proc/1/status")" = 1 ] || fail "hub keeps effective capabilities"
pass "hub has no effective capabilities"
for v in "$P-data" "$P-etc"; do
  left=$(not_owned "$v")
  [ -z "$left" ] || fail "entries of $v not owned by $UIDGID: $left"
done
pass "every entry of both volumes is owned by $UIDGID:$UIDGID"
if docker logs "$P-a" 2>&1 | grep -qi 'install token'; then
  fail "the hub entered first-run setup although the credential exists"
fi
pass "no first-run setup: the existing credential was read"

step "a planted symlink is not followed"
[ "$(docker exec "$P-a" stat -c %u /etc/passwd)" = 0 ] || fail "/etc/passwd changed owner through the planted link"
[ "$(docker exec "$P-a" stat -c %u /var/lib/bitacora/planted)" = "$UIDGID" ] || fail "the link itself was not re-owned"
pass "/etc/passwd is still owned by root; the link itself belongs to $UIDGID"

step "second start migrates nothing"
docker rm -f "$P-a" >/dev/null
docker run -d --name "$P-b" -v "$P-data:/var/lib/bitacora" -v "$P-etc:/etc/bitacora" "$IMAGE" >/dev/null
wait_listening "$P-b" || { docker logs "$P-b" >&2; fail "second start failed"; }
if docker logs "$P-b" 2>&1 | grep -q 'giving /'; then fail "a correctly owned volume was migrated again"; fi
pass "no ownership change on an already migrated volume"
docker rm -f "$P-b" >/dev/null

step "rollback: the previous way of running (root, no entrypoint)"
docker run -d --name "$P-c" --user 0 --entrypoint /usr/local/bin/bitacora-hub \
  -v "$P-data:/var/lib/bitacora" -v "$P-etc:/etc/bitacora" "$IMAGE" -addr=0.0.0.0:8081 -data-dir=/var/lib/bitacora >/dev/null
wait_listening "$P-c" || { docker logs "$P-c" >&2; fail "root could not run the hub on volumes owned by $UIDGID"; }
if docker logs "$P-c" 2>&1 | grep -qi 'install token'; then fail "rollback fell back to first-run setup"; fi
pass "root reads files owned by $UIDGID and keeps the credential"
docker rm -f "$P-c" >/dev/null

step "--user $UIDGID:$UIDGID on a fresh named volume"
docker run -d --name "$P-d" --user "$UIDGID:$UIDGID" -v "$P-fresh-data:/var/lib/bitacora" -v "$P-fresh-etc:/etc/bitacora" "$IMAGE" >/dev/null
wait_listening "$P-d" || { docker logs "$P-d" >&2; fail "--user start on a fresh volume failed"; }
pass "fresh volumes inherit the image's ownership: no chown needed"
docker rm -f "$P-d" >/dev/null

step "--user $UIDGID:$UIDGID on a root-owned volume"
populate_old_layout "$P-old-data" "$P-old-etc"
set +e
out=$(docker run --name "$P-e" --user "$UIDGID:$UIDGID" -v "$P-old-data:/var/lib/bitacora" -v "$P-old-etc:/etc/bitacora" "$IMAGE" 2>&1)
code=$?
set -e
[ "$code" -ne 0 ] || fail "the hub started on a volume it cannot read"
for want in "uid $UIDGID" "chown" "/etc/bitacora" "owned by uid 0"; do
  grep -q -- "$want" <<<"$out" || fail "the error does not mention '$want': $out"
done
grep -qi 'install token' <<<"$out" && fail "first-run setup was offered"
pass "explicit, actionable error (exit $code), no first-run setup"
docker rm -f "$P-e" >/dev/null

step "read-only, root-owned /etc/bitacora"
populate_old_layout "$P-ro-data" "$P-ro-etc"
set +e
out=$(docker run --name "$P-f" -v "$P-ro-data:/var/lib/bitacora" -v "$P-ro-etc:/etc/bitacora:ro" "$IMAGE" 2>&1)
code=$?
set -e
[ "$code" -ne 0 ] || fail "the hub started although it cannot read the credential"
grep -q 'WARNING' <<<"$out" || fail "the entrypoint did not warn about the read-only volume: $out"
grep -q 'local-auth' <<<"$out" || fail "the hub did not name the credential file: $out"
grep -qi 'install token' <<<"$out" && fail "first-run setup was offered"
pass "clear messages from the entrypoint and the hub, no first-run setup"

echo; echo "ALL PASS"
