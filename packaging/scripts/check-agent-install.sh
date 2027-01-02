#!/usr/bin/env bash
# End-to-end check of ADR-0032: a hub started from the real image serves the
# agent kit and the installer, and the installer, run the way the panel's
# one-line command runs it, leaves a working, unprivileged agent behind.
#
# It starts the hub image under Docker, completes the ADR-0025 first-run setup
# through the HTTP API, signs in the way an operator does (local login with
# password and TOTP; the session cookie is kept in a jar and every
# state-changing request carries the hub's own Origin), mints enrollment codes
# with that session, pairs a device to read GET /v1/hosts with its token, and
# then drives the installer on this machine. Codes reach the installer the way
# the panel's command sends them (on the pipe, ahead of the installer, with
# --require-code), and every other supported way is exercised at least once:
# --code (deprecated), BITACORA_ENROLL_CODE and --code-file.
#
#   0. --require-code with no code stops before anything is installed;
#   1. a kit with one byte flipped, a kit with a modified member under a
#      correct outer checksum, and kits with a '..' or an absolute member
#      name are refused before anything is installed;
#   2. a fresh run with a rejected code exits non-zero, and the retry with a
#      valid code over what it left behind is a full fresh install: the agent
#      is enabled, runs as bitacora and reports to the hub, token and
#      directories carry the ADR-0020 modes, smart is enabled, vpn, dnf and
#      the package executor are not, and actions.json does not exist;
#   3. an update run with --with-vpn keeps identity, token, a drop-in and the
#      enablement state it finds (smart disabled by hand), and enables vpn;
#   4. a run with a fresh code and no --replace exits non-zero and changes
#      nothing;
#   5. the installer refuses to run while a (simulated) package executor
#      service is active;
#   6. --replace with a rejected code puts back the previous host_id, token,
#      agent.env and outbound queue, with their owners and modes, and the
#      agent stays active;
#   7. --replace with a valid code enrolls a new host_id and backs up the old
#      one, and the generated restore.sh brings the old enrollment back;
#   8. a fresh run over the leftovers of an enrollment backs them up and
#      enables the agent and smart as on a clean machine;
#   9. with the kit files removed, the three routes answer 404.
#
# No log of any installer run may contain an enrollment code or the token:
# stdout and stderr are both captured and searched. Every assertion prints a
# PASS line; the first one that does not hold stops the script with exit 1.
#
# It installs the agent, its helpers and units, creates the bitacora user and
# writes /etc/bitacora and /var/lib/bitacora. Run it only on a disposable host
# with Docker and a running systemd: a VM or a CI runner.
#
# Usage (as root):
#   check-agent-install.sh <hub-image> <commit>
set -euo pipefail

IMAGE=${1:?usage: $0 <hub-image> <commit>}
COMMIT=${2:?usage: $0 <hub-image> <commit>}
HUB=http://127.0.0.1:18081
CONTAINER=bitacora-agent-install-check-hub
KIT_DIR=/usr/share/bitacora/agent-kit
TEST_HTTP=--allow-insecure-http-on-loopback-for-testing

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "PASS: $*"; }
step() { echo; echo "=== $* ==="; }
assert_eq() { # description got want
  [ "$2" = "$3" ] || fail "$1: got '$2', want '$3'"
  pass "$1 ($2)"
}

[ "$(id -u)" -eq 0 ] || fail "must run as root"
[ -d /run/systemd/system ] || fail "systemd is not PID 1 here"
for tool in docker curl python3 stat sha256sum systemctl tar gzip; do
  command -v "$tool" >/dev/null || fail "$tool is required"
done
# A disposable host, really: an existing installation would be clobbered.
if [ -e /etc/bitacora ] || [ -e /var/lib/bitacora ] || id bitacora >/dev/null 2>&1; then
  fail "this host already has Bitácora state; run this check on a clean, disposable host"
fi

work=$(mktemp -d)
cleanup() {
  docker logs "$CONTAINER" >"$work/hub.log" 2>&1 || true
  echo "--- hub log (last 40 lines) ---"
  tail -n 40 "$work/hub.log" | grep -v 'install token' || true
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

json() { # python expression over `d`, reading JSON on stdin
  python3 -c "import json, sys; d = json.load(sys.stdin); print($1)"
}

step "start the hub from $IMAGE"
docker run -d --name "$CONTAINER" -p 127.0.0.1:18081:8081 "$IMAGE" >/dev/null
for _ in $(seq 1 60); do
  curl -fsS "$HUB/v1/auth/session" >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS "$HUB/v1/auth/session" >/dev/null || fail "the hub did not come up"
pass "hub is listening on $HUB"

step "the image carries the kit, and the hub serves it"
for f in install.sh linux-amd64.tar.gz linux-amd64.tar.gz.sha256; do
  docker exec "$CONTAINER" test -f "$KIT_DIR/$f" || fail "the image has no $KIT_DIR/$f"
  pass "image contains $KIT_DIR/$f"
done
for route in install.sh linux-amd64.tar.gz linux-amd64.tar.gz.sha256; do
  headers=$(curl -fsS -o /dev/null -D - "$HUB/v1/agent/$route") || fail "GET /v1/agent/$route failed"
  grep -qi '^content-length: [0-9]' <<<"$headers" || fail "GET /v1/agent/$route has no Content-Length"
  pass "GET /v1/agent/$route answers 200 with Content-Length, without credentials"
done
served=$(curl -fsS "$HUB/v1/agent/linux-amd64.tar.gz" | sha256sum | awk '{print $1}')
assert_eq "served archive matches the served checksum" "$served" "$(curl -fsS "$HUB/v1/agent/linux-amd64.tar.gz.sha256" | awk '{print $1}')"
assert_eq "kit COMMIT is the commit under test" \
  "$(curl -fsS "$HUB/v1/agent/linux-amd64.tar.gz" | tar -xzOf - COMMIT)" "$COMMIT"

step "complete first-run setup, sign in and pair a device through the API"
install_token=$(docker logs "$CONTAINER" 2>&1 | grep -A1 'one-time install token' | tail -n 1 | awk '{print $2}')
[ -n "$install_token" ] || fail "no install token in the hub log"
password=$(head -c 24 /dev/urandom | base64 | tr -dc 'A-Za-z0-9')
begin=$(curl -fsS -H 'Content-Type: application/json' \
  -d "{\"token\":\"$install_token\",\"username\":\"ci\",\"password\":\"$password\"}" "$HUB/auth/setup/begin")
enrollment_id=$(json 'd["enrollment_id"]' <<<"$begin")
totp_secret=$(json 'd["totp_secret"]' <<<"$begin")
totp() { # the current TOTP code for $totp_secret (RFC 6238, SHA-1, 30 s, 6 digits)
  python3 -c '
import base64, hashlib, hmac, struct, sys, time
secret = sys.argv[1]
key = base64.b32decode(secret + "=" * (-len(secret) % 8), casefold=True)
digest = hmac.new(key, struct.pack(">Q", int(sys.argv[2])), hashlib.sha1).digest()
offset = digest[-1] & 15
print("%06d" % ((struct.unpack(">I", digest[offset:offset + 4])[0] & 0x7FFFFFFF) % 1000000))' "$totp_secret" "$1"
}
setup_step=$(( $(date +%s) / 30 ))
curl -fsS -o /dev/null -H 'Content-Type: application/json' \
  -d "{\"token\":\"$install_token\",\"enrollment_id\":\"$enrollment_id\",\"totp\":\"$(totp "$setup_step")\"}" "$HUB/auth/setup/complete" ||
  fail "setup could not be completed"
pass "first-run setup completed"

# Since the hardening of ADR-0014/0027, minting pairing and enrollment codes
# takes a signed-in person: neither an anonymous caller nor a device token
# can do it.
assert_eq "anonymous POST /v1/devices/pair is refused" \
  "$(curl -s -o /dev/null -w '%{http_code}' -X POST "$HUB/v1/devices/pair")" 401

# Sign in as an operator does: local login with password and TOTP. The session
# is a cookie, kept in a jar for every request below.
JAR=$work/session.jar
step "wait for a later TOTP step before signing in"
for ((waited=0; waited<40; waited++)); do
  login_step=$(( $(date +%s) / 30 ))
  (( login_step > setup_step )) && break
  sleep 1
done
(( login_step > setup_step )) || fail "TOTP step did not advance within 40 seconds"
pass "TOTP step advanced after ${waited}s"
curl -fsS -o /dev/null -c "$JAR" -H 'Content-Type: application/json' \
  -d "{\"username\":\"ci\",\"password\":\"$password\",\"totp\":\"$(totp "$login_step")\"}" "$HUB/auth/local/login" ||
  fail "local login with password and TOTP failed"
assert_eq "GET /v1/auth/session reports the signed-in session" \
  "$(curl -fsS -b "$JAR" "$HUB/v1/auth/session" | json 'd["authenticated"]')" True

# session_post is a state-changing request with the session. A browser sends
# the page's Origin; the hub refuses a cookie-authenticated write without one.
session_post() { # curl arguments...
  curl -fsS -b "$JAR" -H "Origin: $HUB" -H 'Content-Type: application/json' "$@"
}
assert_eq "a session POST without Origin is refused" \
  "$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR" -X POST "$HUB/v1/devices/pair")" 403

pair_code=$(session_post -X POST "$HUB/v1/devices/pair" | json 'd["code"]')
device_token=$(session_post -d "{\"code\":\"$pair_code\"}" "$HUB/v1/devices/claim" | json 'd["token"]')
[ -n "$device_token" ] || fail "no device token"
pass "hub configured, operator signed in and a device paired"
status=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $device_token" -H 'Content-Type: application/json' \
  -d '{"name":"ci-install-check"}' "$HUB/v1/enrollments")
case $status in
  401 | 403) pass "a device token cannot mint an enrollment code ($status)" ;;
  *) fail "POST /v1/enrollments with a device token answered $status, want 401 or 403" ;;
esac

# new_code mints a one-time enrollment code with the operator's session, as the
# panel's "Add server" does, and checks it is in the format the hub issues
# (transport.NewEnrollmentCode): a 16-character lookup id and a 32-character
# secret, both lowercase base32, joined by '-'.
new_code() {
  local response code
  response=$(session_post -d '{"name":"ci-install-check"}' "$HUB/v1/enrollments") || fail "POST /v1/enrollments failed"
  [ "$(json 'd["agent_kit_available"]' <<<"$response")" = True ] ||
    fail "POST /v1/enrollments reports agent_kit_available=false on a hub that serves the kit"
  code=$(json 'd["code"]' <<<"$response")
  [[ "$code" =~ ^[a-z2-7]{16}-[a-z2-7]{32}$ ]] || fail "POST /v1/enrollments returned a code that is not <16 base32>-<32 base32>"
  printf '%s\n' "$code"
}

# run_installer runs the installer with no code at all, as an update does.
# The hub here speaks plain HTTP on 127.0.0.1, hence the loopback test
# override on every run.
run_installer() { # extra installer arguments...
  curl -fsSL "$HUB/v1/agent/install.sh" | bash -s -- --hub "$HUB" "$TEST_HTTP" "$@"
}

# run_panel_command runs the command the panel renders (web/src/agentInstall.ts,
# installCommand), minus sudo: this script already runs as root. The code
# travels on the pipe as the first line of the script bash reads, never in an
# argument; --require-code makes a lost code an error; the second printf is
# the panel's guard, which evaluates the response only if it is the whole
# installer. PANEL_SOURCE overrides the URL curl downloads, to point the
# command at a 200 that is not the installer.
run_panel_command() { # code extra installer arguments...
  local code=$1 source=${PANEL_SOURCE:-$HUB/v1/agent/install.sh}
  shift
  # shellcheck disable=SC2016 # the text is for the bash that reads the pipe
  { printf 'export BITACORA_ENROLL_CODE=%s\n' "$code"; printf 'IFS= read -rd "" i; case $i in "#!/usr/bin/env bash\n# bitacora-installer:begin\n"*"\n# bitacora-installer:end\n") eval "$i";; *) echo "bitacora: could not download the installer; nothing was installed" >&2; exit 1;; esac; exit\n'; curl -fsSL "$source" || echo x; } |
    bash -s -- --hub "$HUB" "$TEST_HTTP" --require-code "$@"
}

# The other documented ways of passing the code (install.sh --help).
run_installer_with_env() { # code extra installer arguments...
  local code=$1
  shift
  curl -fsSL "$HUB/v1/agent/install.sh" | BITACORA_ENROLL_CODE=$code bash -s -- --hub "$HUB" "$TEST_HTTP" "$@"
}
run_installer_with_code_file() { # code extra installer arguments...
  local code=$1 file
  shift
  file=$(mktemp "$work/code.XXXXXX")
  chmod 600 "$file"
  printf '%s\n' "$code" >"$file"
  run_installer --code-file "$file" "$@"
  local status=$?
  rm -f "$file"
  return "$status"
}

# assert_no_secrets fails if the log holds any of the given codes or the
# token currently on disk.
assert_no_secrets() { # log code...
  local log=$1 secret
  shift
  for secret in "$@"; do
    ! grep -qF -- "$secret" "$log" || fail "$log contains an enrollment code"
  done
  if [ -s /etc/bitacora/token ]; then
    ! grep -qF -- "$(tr -d '[:space:]' </etc/bitacora/token)" "$log" || fail "$log contains the token"
  fi
  pass "$(basename "$log") contains neither the enrollment code nor the token"
}

assert_nothing_installed() { # what
  for path in /usr/bin/bitacora-agent /usr/bin/bitacora-run /usr/libexec/bitacora /etc/bitacora \
    /var/lib/bitacora /etc/systemd/system/bitacora-agent.service; do
    [ ! -e "$path" ] || fail "$1: $path exists"
  done
  ! id bitacora >/dev/null 2>&1 || fail "$1: the bitacora user was created"
  pass "$1: nothing was installed (no binaries, units, user, /etc/bitacora or /var/lib/bitacora)"
}

docker exec "$CONTAINER" cp "$KIT_DIR/linux-amd64.tar.gz" /tmp/original.tar.gz
docker exec "$CONTAINER" cp "$KIT_DIR/linux-amd64.tar.gz.sha256" /tmp/original.tar.gz.sha256
restore_kit() {
  docker exec "$CONTAINER" cp /tmp/original.tar.gz "$KIT_DIR/linux-amd64.tar.gz"
  docker exec "$CONTAINER" cp /tmp/original.tar.gz.sha256 "$KIT_DIR/linux-amd64.tar.gz.sha256"
}

step "the panel's --require-code stops before anything is installed when no code arrives"
if run_installer --require-code >"$work/nocode.log" 2>&1; then
  cat "$work/nocode.log"
  fail "the installer ran with --require-code and no code"
fi
grep -q 'no enrollment code arrived' "$work/nocode.log" || { cat "$work/nocode.log"; fail "the refusal is not the missing code"; }
pass "--require-code without a code refused"
assert_nothing_installed "after --require-code without a code"

step "a 200 response that is not the installer is never run by the panel's command"
# The hub answers 200 with its panel page on / and with a checksum line on the
# .sha256 path: neither is the installer, and not one line of either may reach
# the root shell. The guard refuses them before bash reads them as script.
code=$(new_code)
for source in "$HUB/" "$HUB/v1/agent/linux-amd64.tar.gz.sha256"; do
  curl -fsS -o /dev/null "$source" || fail "$source does not answer 200; the step would test nothing"
  status=0
  PANEL_SOURCE=$source run_panel_command "$code" >"$work/foreign.log" 2>&1 || status=$?
  [ "$status" -eq 1 ] || { cat "$work/foreign.log"; fail "$source: the command exited $status, want 1"; }
  [ "$(cat "$work/foreign.log")" = "bitacora: could not download the installer; nothing was installed" ] ||
    { cat "$work/foreign.log"; fail "$source: the output is not exactly the download message (was the body interpreted?)"; }
  pass "$source: refused with the message alone, exit 1"
  assert_nothing_installed "after $source"
done
assert_no_secrets "$work/foreign.log" "$code"

step "a kit with one byte flipped is refused before anything is installed"
curl -fsS -o "$work/kit.tar.gz" "$HUB/v1/agent/linux-amd64.tar.gz"
python3 - "$work/kit.tar.gz" "$work/flipped.tar.gz" <<'PY'
import sys
data = bytearray(open(sys.argv[1], "rb").read())
data[len(data) // 2] ^= 0x01
open(sys.argv[2], "wb").write(data)
PY
docker cp "$work/flipped.tar.gz" "$CONTAINER:$KIT_DIR/linux-amd64.tar.gz"
code=$(new_code)
if run_panel_command "$code" >"$work/flipped.log" 2>&1; then
  cat "$work/flipped.log"
  fail "the installer accepted an archive with a flipped byte"
fi
grep -q 'does not match its checksum' "$work/flipped.log" || { cat "$work/flipped.log"; fail "the refusal is not the checksum check"; }
pass "flipped archive refused by the archive checksum"
assert_nothing_installed "after the flipped archive"

step "a kit with a modified member under a correct checksum is refused"
mkdir "$work/member"
tar -xzf "$work/kit.tar.gz" -C "$work/member"
printf 'x' >>"$work/member/bin/bitacora-run"
(cd "$work/member" && tar --owner=0 --group=0 -czf "$work/member.tar.gz" COMMIT SHA256SUMS bin scripts systemd)
(cd "$work" && sha256sum member.tar.gz | sed 's/member.tar.gz/linux-amd64.tar.gz/' >member.tar.gz.sha256)
docker cp "$work/member.tar.gz" "$CONTAINER:$KIT_DIR/linux-amd64.tar.gz"
docker cp "$work/member.tar.gz.sha256" "$CONTAINER:$KIT_DIR/linux-amd64.tar.gz.sha256"
if run_panel_command "$code" >"$work/member.log" 2>&1; then
  cat "$work/member.log"
  fail "the installer accepted a kit whose member does not match SHA256SUMS"
fi
grep -q 'does not match SHA256SUMS' "$work/member.log" || { cat "$work/member.log"; fail "the refusal is not the member check"; }
pass "modified member refused by SHA256SUMS"
assert_nothing_installed "after the modified member"
restore_kit

step "unsafe archive member names are rejected by the installer"
for unsafe in 'bin/..' '/absolute'; do
  python3 - "$work/unsafe.tar.gz" "$unsafe" <<'PYTAR'
import io, sys, tarfile
with tarfile.open(sys.argv[1], "w:gz") as archive:
    info = tarfile.TarInfo(sys.argv[2])
    info.size = 1
    archive.addfile(info, io.BytesIO(b"x"))
PYTAR
  (cd "$work" && sha256sum unsafe.tar.gz | sed 's/unsafe.tar.gz/linux-amd64.tar.gz/' >unsafe.tar.gz.sha256)
  docker cp "$work/unsafe.tar.gz" "$CONTAINER:$KIT_DIR/linux-amd64.tar.gz"
  docker cp "$work/unsafe.tar.gz.sha256" "$CONTAINER:$KIT_DIR/linux-amd64.tar.gz.sha256"
  if run_panel_command "$code" >"$work/unsafe.log" 2>&1; then
    fail "installer accepted unsafe member $unsafe"
  fi
  grep -q 'unsafe archive member' "$work/unsafe.log" || fail "installer did not reject $unsafe in its member check"
  assert_nothing_installed "after unsafe member $unsafe"
done
restore_kit

step "a fresh run with a rejected code fails at enrollment"
# The units, binaries and agent.env are installed before the code is
# redeemed, so this leaves them behind with nothing enabled: the retry below
# must still end as a complete fresh install.
# --code, deprecated but still supported: it also has to say so.
if run_installer --code invalidcode1234567890 >"$work/fresh-rejected.log" 2>&1; then
  cat "$work/fresh-rejected.log"
  fail "the installer accepted an invalid enrollment code"
fi
pass "installer exited non-zero"
grep -q 'did not accept the enrollment code' "$work/fresh-rejected.log" ||
  { cat "$work/fresh-rejected.log"; fail "the refusal is not the enrollment"; }
if [ -e /var/lib/bitacora/host_id ] || [ -e /etc/bitacora/token ]; then
  fail "a rejected code left a host_id or a token"
fi
pass "a rejected code left no host_id and no token"
grep -q -- '--code is deprecated' "$work/fresh-rejected.log" ||
  { cat "$work/fresh-rejected.log"; fail "--code ran without its deprecation warning"; }
pass "--code warns that it is deprecated"
assert_no_secrets "$work/fresh-rejected.log" invalidcode1234567890

step "fresh install with a one-time code, retried over the rejected run"
code=$(new_code)
run_panel_command "$code" 2>&1 | tee "$work/fresh.log"
pass "installer exited 0"

assert_eq "bitacora-agent.service is enabled" "$(systemctl is-enabled bitacora-agent.service 2>&1 || true)" enabled
assert_eq "bitacora-agent.service is active" "$(systemctl is-active bitacora-agent.service)" active
pid=$(systemctl show -p MainPID --value bitacora-agent.service)
assert_eq "bitacora-agent runs as user" "$(ps -o user= -p "$pid" | tr -d ' ')" bitacora
host_id=$(tr -d '[:space:]' </var/lib/bitacora/host_id)
[ -n "$host_id" ] || fail "no host_id"
host_id_mode=$(stat -c '%U:%G %a' /var/lib/bitacora/host_id)
assert_no_secrets "$work/fresh.log" "$code"

# Reported means the hub recorded both a request authenticated by this host's
# token and the host as seen by ingest; the enrollment alone sets neither.
reported=""
for _ in $(seq 1 90); do
  reported=$(curl -fsS -H "Authorization: Bearer $device_token" "$HUB/v1/hosts" | python3 -c '
import json, sys
for h in json.load(sys.stdin):
    seen = str(h.get("last_seen_at") or "")
    if h.get("id") == sys.argv[1] and seen and not seen.startswith("0001-") and h.get("token_last_seen_at"):
        print(seen)
' "$host_id")
  [ -n "$reported" ] && break
  sleep 2
done
[ -n "$reported" ] || fail "host $host_id never reported to the hub (GET /v1/hosts)"
pass "host $host_id appears in GET /v1/hosts and has reported (last_seen_at $reported)"

# ADR-0004: the agent posts its capability manifest at start, retrying until
# the hub accepts it, and the hub records the hostname and agent version from
# it. Both stay empty when the hub does not mount /v1/manifest: the agent then
# logs "hub does not accept manifests (404 ...)" and keeps collecting.
# The journal is read into a variable before grep sees it: piping it into an
# early-exiting "grep -q" under pipefail can fail through SIGPIPE and turn a
# delivery error into a pass.
agent_journal() {
  journalctl --no-pager -o cat _SYSTEMD_INVOCATION_ID="$(systemctl show -p InvocationID --value bitacora-agent.service)"
}
manifest=""
for _ in $(seq 1 30); do
  manifest=$(curl -fsS -H "Authorization: Bearer $device_token" "$HUB/v1/hosts" | python3 -c '
import json, sys
for h in json.load(sys.stdin):
    if h.get("id") == sys.argv[1] and h.get("hostname") and h.get("agent_version"):
        print(h["hostname"] + " " + h["agent_version"])
' "$host_id")
  [ -n "$manifest" ] && break
  sleep 2
done
journal=$(agent_journal)
manifest_log=$(printf '%s\n' "$journal" | grep -i manifest || true)
[ -n "$manifest" ] || { printf '%s\n' "$manifest_log"; fail "the hub recorded no manifest (hostname, agent_version) for $host_id"; }
pass "the hub recorded the agent's manifest ($manifest)"
# A transient failure before the hub was ready is allowed; the last manifest
# line the agent logged must be the delivery.
last_manifest_line=$(printf '%s\n' "$manifest_log" | tail -n 1)
case "$last_manifest_line" in
  *"manifest delivered to hub"*) ;;
  *) printf '%s\n' "$manifest_log"; fail "the agent did not log its manifest delivery" ;;
esac
pass "the agent delivered its manifest without an error"
assert_eq "installed bitacora-agent is the kit's build" \
  "$(sha256sum /usr/bin/bitacora-agent | awk '{print $1}')" \
  "$(tar -xzOf "$work/kit.tar.gz" SHA256SUMS | awk '$2 == "bin/bitacora-agent" {print $1}')"

assert_eq "token ownership and mode" "$(stat -c '%U:%G %a' /etc/bitacora/token)" "root:bitacora 640"
assert_eq "/etc/bitacora ownership and mode" "$(stat -c '%U:%G %a' /etc/bitacora)" "root:bitacora 750"
# The tree provision-user.sh creates.
assert_eq "/var/lib/bitacora" "$(stat -c '%U:%G %a' /var/lib/bitacora)" "bitacora:bitacora 750"
assert_eq "spool" "$(stat -c '%U:%G %a' /var/lib/bitacora/spool)" "root:bitacora 750"
assert_eq "outbound WAL" "$(stat -c '%U:%G %a' /var/lib/bitacora/spool/outbound)" "bitacora:bitacora 750"
assert_eq "job spool" "$(stat -c '%U:%G %a' /var/lib/bitacora/spool/jobs)" "root:bitacora 2770"
assert_eq "package-actions" "$(stat -c '%U:%G %a' /var/lib/bitacora/package-actions)" "root:bitacora 750"
assert_eq "package-actions/requests" "$(stat -c '%U:%G %a' /var/lib/bitacora/package-actions/requests)" "root:bitacora 770"
assert_eq "package-actions/results" "$(stat -c '%U:%G %a' /var/lib/bitacora/package-actions/results)" "root:bitacora 2750"

assert_eq "bitacora-smart.timer" "$(systemctl is-enabled bitacora-smart.timer 2>&1 || true)" enabled
assert_eq "bitacora-vpn.timer (no --with-vpn)" "$(systemctl is-enabled bitacora-vpn.timer 2>&1 || true)" disabled
assert_eq "bitacora-dnf.timer (no dnf on this host)" "$(systemctl is-enabled bitacora-dnf.timer 2>&1 || true)" disabled
assert_eq "bitacora-package-executor.path is never enabled" "$(systemctl is-enabled bitacora-package-executor.path 2>&1 || true)" disabled
assert_eq "bitacora-package-executor.path is not running" "$(systemctl is-active bitacora-package-executor.path 2>&1 || true)" inactive
[ ! -e /etc/bitacora/actions.json ] || fail "/etc/bitacora/actions.json exists"
pass "/etc/bitacora/actions.json does not exist"

fingerprint() {
  sha256sum /var/lib/bitacora/host_id /etc/bitacora/token /etc/bitacora/agent.env /usr/bin/bitacora-agent | awk '{print $1}' | tr '\n' ' '
}
before=$(fingerprint)
token_sum=$(sha256sum /etc/bitacora/token | awk '{print $1}')

step "second run without a code updates in place"
mkdir -p /etc/systemd/system/bitacora-agent.service.d
printf '[Service]\nEnvironment=INSTALL_CHECK=1\n' >/etc/systemd/system/bitacora-agent.service.d/check.conf
dropin_sum=$(sha256sum /etc/systemd/system/bitacora-agent.service.d/check.conf | awk '{print $1}')
systemctl disable --now bitacora-smart.timer
run_installer --with-vpn 2>&1 | tee "$work/update.log"
assert_no_secrets "$work/update.log" "$code"
assert_eq "smart timer remains disabled" "$(systemctl is-enabled bitacora-smart.timer)" disabled
assert_eq "vpn timer enabled" "$(systemctl is-enabled bitacora-vpn.timer)" enabled
assert_eq "drop-in unchanged" "$(sha256sum /etc/systemd/system/bitacora-agent.service.d/check.conf | awk '{print $1}')" "$dropin_sum"
assert_eq "host_id after the second run" "$(tr -d '[:space:]' </var/lib/bitacora/host_id)" "$host_id"
assert_eq "token checksum after the second run" "$(sha256sum /etc/bitacora/token | awk '{print $1}')" "$token_sum"
assert_eq "bitacora-agent.service after the second run" "$(systemctl is-active bitacora-agent.service)" active
assert_eq "bitacora-package-executor.path after the second run" "$(systemctl is-enabled bitacora-package-executor.path 2>&1 || true)" disabled
[ ! -e /etc/bitacora/actions.json ] || fail "/etc/bitacora/actions.json exists after the second run"
pass "/etc/bitacora/actions.json still does not exist"
backups=$(find /var/backups/bitacora -mindepth 1 -maxdepth 1 | wc -l)
[ "$backups" -ge 1 ] || fail "the update left no backup"
latest=$(find /var/backups/bitacora -mindepth 1 -maxdepth 1 | sort | tail -n 1)
[ -x "$latest/restore.sh" ] || fail "the update left no restore script"
pass "the update backed up what it replaced and wrote $latest/restore.sh"

step "a fresh code without --replace changes nothing"
code=$(new_code)
if run_panel_command "$code" >"$work/noreplace.log" 2>&1; then
  cat "$work/noreplace.log"
  fail "the installer accepted a code on an installed machine without --replace"
fi
pass "installer exited non-zero"
grep -q -- '--replace' "$work/noreplace.log" || fail "the refusal does not explain --replace"
pass "the refusal explains --replace"
assert_no_secrets "$work/noreplace.log" "$code"
assert_eq "host_id, token, agent.env and agent binary are unchanged" "$(fingerprint)" "$before"
assert_eq "no new backup was made" "$(find /var/backups/bitacora -mindepth 1 -maxdepth 1 | wc -l)" "$backups"
assert_eq "bitacora-agent.service is still active" "$(systemctl is-active bitacora-agent.service)" active

step "active package executor blocks the installer"
mkdir -p /etc/systemd/system/bitacora-package-executor.service.d
cat >/etc/systemd/system/bitacora-package-executor.service.d/install-check.conf <<'UNIT'
[Service]
Type=simple
ExecStart=
ExecStart=/bin/sleep 120
UNIT
systemctl daemon-reload
systemctl start bitacora-package-executor.service
assert_eq "simulated executor active" "$(systemctl is-active bitacora-package-executor.service)" active
if run_installer >"$work/executor.log" 2>&1; then
  fail "installer accepted an active executor"
fi
grep -q 'running a package operation' "$work/executor.log" || fail "incorrect executor refusal"
systemctl stop bitacora-package-executor.service
rm /etc/systemd/system/bitacora-package-executor.service.d/install-check.conf
rmdir /etc/systemd/system/bitacora-package-executor.service.d
systemctl daemon-reload

step "invalid replacement automatically restores the previous enrollment"
env_sum=$(sha256sum /etc/bitacora/agent.env | awk '{print $1}')
mkdir -p /var/lib/bitacora/spool/outbound
# The buffer processes only .wal and .wal.zst files; this marker is ignored
# by the running agent while still proving that the directory is restored.
printf 'old-queue' >/var/lib/bitacora/spool/outbound/install-check
# The code from the environment (BITACORA_ENROLL_CODE).
if run_installer_with_env invalidcode1234567890 --replace >"$work/rejected.log" 2>&1; then
  fail "invalid replacement succeeded"
fi
grep -q 'previous enrollment is still in place' "$work/rejected.log" || fail "rollback was not reported"
assert_no_secrets "$work/rejected.log" invalidcode1234567890
assert_eq "host ID after rejected replacement" "$(tr -d '[:space:]' </var/lib/bitacora/host_id)" "$host_id"
assert_eq "host ID ownership and mode after rejected replacement" "$(stat -c '%U:%G %a' /var/lib/bitacora/host_id)" "$host_id_mode"
assert_eq "token after rejected replacement" "$(sha256sum /etc/bitacora/token | awk '{print $1}')" "$token_sum"
assert_eq "token ownership and mode after rejected replacement" "$(stat -c '%U:%G %a' /etc/bitacora/token)" "root:bitacora 640"
assert_eq "environment after rejected replacement" "$(sha256sum /etc/bitacora/agent.env | awk '{print $1}')" "$env_sum"
assert_eq "agent after rejected replacement" "$(systemctl is-active bitacora-agent.service)" active
assert_eq "outbound marker restored" "$(cat /var/lib/bitacora/spool/outbound/install-check)" old-queue
rm /var/lib/bitacora/spool/outbound/install-check

step "valid replacement and restore"
code=$(new_code)
run_panel_command "$code" --replace >"$work/replace.log" 2>&1
assert_no_secrets "$work/replace.log" "$code"
new_id=$(tr -d '[:space:]' </var/lib/bitacora/host_id)
[ "$new_id" != "$host_id" ] || fail "replacement kept the old host ID"
assert_eq "agent after replacement" "$(systemctl is-active bitacora-agent.service)" active
latest=$(find /var/backups/bitacora -mindepth 1 -maxdepth 1 -type d | sort | tail -n 1)
assert_eq "backup host ID" "$(tr -d '[:space:]' <"$latest/files/var/lib/bitacora/host_id")" "$host_id"
assert_eq "backup token" "$(sha256sum "$latest/files/etc/bitacora/token" | awk '{print $1}')" "$token_sum"
assert_eq "backup environment" "$(sha256sum "$latest/files/etc/bitacora/agent.env" | awk '{print $1}')" "$env_sum"
"$latest/restore.sh"
assert_eq "restored host ID" "$(tr -d '[:space:]' </var/lib/bitacora/host_id)" "$host_id"
assert_eq "restored host ID ownership and mode" "$(stat -c '%U:%G %a' /var/lib/bitacora/host_id)" "$host_id_mode"
assert_eq "restored token" "$(sha256sum /etc/bitacora/token | awk '{print $1}')" "$token_sum"
assert_eq "restored token ownership and mode" "$(stat -c '%U:%G %a' /etc/bitacora/token)" "root:bitacora 640"
assert_eq "agent after restore" "$(systemctl is-active bitacora-agent.service)" active

step "fresh enrollment over leftovers backs them up and enables as on a clean machine"
# smart was disabled by hand before the update above, and replace and
# restore.sh kept that. Without host_id and token there is no working
# enrollment whose choices would matter, so a fresh run enables it again.
assert_eq "smart timer before the fresh run" "$(systemctl is-enabled bitacora-smart.timer 2>&1 || true)" disabled
systemctl disable bitacora-agent.service
rm /var/lib/bitacora/host_id /etc/bitacora/token
code=$(new_code)
# The code from a file (--code-file).
run_installer_with_code_file "$code" >"$work/leftovers.log" 2>&1
assert_no_secrets "$work/leftovers.log" "$code"
assert_eq "agent enabled after the fresh run over leftovers" "$(systemctl is-enabled bitacora-agent.service 2>&1 || true)" enabled
assert_eq "agent active after the fresh run over leftovers" "$(systemctl is-active bitacora-agent.service)" active
assert_eq "smart timer enabled after the fresh run over leftovers" "$(systemctl is-enabled bitacora-smart.timer 2>&1 || true)" enabled
latest=$(find /var/backups/bitacora -mindepth 1 -maxdepth 1 -type d | sort | tail -n 1)
assert_eq "leftover environment backed up" "$(sha256sum "$latest/files/etc/bitacora/agent.env" | awk '{print $1}')" "$env_sum"
[ -x "$latest/restore.sh" ] || fail "leftover backup has no restore script"

step "without the kit files the three routes answer 404"
docker exec "$CONTAINER" rm -f "$KIT_DIR/install.sh" "$KIT_DIR/linux-amd64.tar.gz" "$KIT_DIR/linux-amd64.tar.gz.sha256"
for route in install.sh linux-amd64.tar.gz linux-amd64.tar.gz.sha256; do
  assert_eq "GET /v1/agent/$route without the kit" "$(curl -s -o /dev/null -w '%{http_code}' "$HUB/v1/agent/$route")" 404
done
response=$(session_post -d '{}' "$HUB/v1/enrollments")
assert_eq "POST /v1/enrollments agent_kit_available without the kit" "$(json 'd["agent_kit_available"]' <<<"$response")" False

echo
echo "agent install check passed"
