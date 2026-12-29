#!/usr/bin/env bash
# bitacora-installer:begin
# Bitácora agent installer (ADR-0032).
#
# Served by the hub on GET /v1/agent/install.sh. It downloads the agent kit
# from the same hub, verifies it, installs the agent and its helpers with
# their systemd units, enrolls the machine with a one-time code (ADR-0027)
# and starts the agent as the unprivileged bitacora user (ADR-0005).
#
#   { printf 'export BITACORA_ENROLL_CODE=%s\n' CODE; printf 'IFS= read -rd "" i; case $i in "#!/usr/bin/env bash\n# bitacora-installer:begin\n"*"\n# bitacora-installer:end\n") eval "$i";; *) echo "bitacora: could not download the installer; nothing was installed" >&2; exit 1;; esac; exit\n'; curl -fsSL https://HUB/v1/agent/install.sh || echo x; } | sudo bash -s -- --hub https://HUB --require-code
#
# That is the command the panel shows, on one line. The code
# is the first line of the script bash reads from the pipe (printf is a
# builtin), so it is in no process's argument list and does not depend on what
# sudo keeps of the environment. The installer reads it once and removes it
# from the environment.
#
# The guard, the second printf, is the next line bash reads, and nothing of
# what curl delivers is ever read by bash as script: the guard reads the whole
# response into a variable with the read builtin and evaluates it only if it
# starts with the two lines above this paragraph (the shebang, then
# "# bitacora-installer:begin") and ends with the line "# bitacora-installer:end"
# and its newline, which is the last line of this file. Anything else (curl
# failed, the body was empty, a portal's or a proxy's page, JSON, another
# script, this file cut short or followed by something else) gets "could not
# download the installer; nothing was installed" on stderr and exit 1 before
# a byte of it is interpreted; otherwise the line exits with the installer's
# own status, and a failed install keeps its own message. Keep the first two
# lines and the last line of this file exactly as they are: the command
# matches them byte for byte (web/src/agentInstall.ts, INSTALLER_GUARD).
#
# Run it again without --code to update binaries and units on a working
# installation: identity, token, agent.env, drop-ins and actions.json are left
# alone. It never enables the package executor (ADR-0022).
#
# The whole body is still one function called on the line before the end
# marker, so a truncated download defines at most part of a function and runs
# nothing even when this file is piped straight into bash, as the commands
# before the guard did (curl ... | bash, or with the BITACORA_INSTALL_STARTED
# tail below). Keep it that way, keep the first statement of the function the
# assignment of BITACORA_INSTALL_STARTED, and keep the call the line right
# before the end marker.

bitacora_install_main() {
  # Plain, not exported: the command the panel rendered before the guard
  # (ADR-0032, amended 2026-12-29) checks it after the call to tell an
  # installer that never started from one that failed. Kept so that a command
  # copied from an older panel or page still reports truthfully.
  # shellcheck disable=SC2034 # read by the tail of that command, outside this file
  BITACORA_INSTALL_STARTED=1
  set -Eeuo pipefail
  umask 022

  # Oldest glibc bitacora-agent runs on: the kit builds it on AlmaLinux 8.
  # Keep in sync with MIN_GLIBC in build-agent-kit.sh.
  local -r MIN_GLIBC=2.28
  local -r SOURCE_REPO=https://github.com/bitacora-dev/bitacora

  local -r CONF_DIR=/etc/bitacora
  local -r TOKEN_FILE=/etc/bitacora/token
  local -r ENV_FILE=/etc/bitacora/agent.env
  local -r HOST_ID_FILE=/var/lib/bitacora/host_id
  local -r OUTBOUND_DIR=/var/lib/bitacora/spool/outbound
  local -r REQUESTS_DIR=/var/lib/bitacora/package-actions/requests
  local -r UNIT_DIR=/etc/systemd/system
  local -r RUN_DST=/usr/bin/bitacora-run
  local -r BACKUP_ROOT=/var/backups/bitacora
  local -r AGENT_UNIT=bitacora-agent.service
  local -r EXECUTOR_PATH_UNIT=bitacora-package-executor.path
  local -r EXECUTOR_SERVICE_UNIT=bitacora-package-executor.service

  # Binaries whose destination is read from the ExecStart= of their unit, so
  # the installer and the unit files can never disagree about a path.
  local -r UNIT_BINARIES="bitacora-agent bitacora-smart bitacora-vpn bitacora-dnf bitacora-package-executor"
  # Units the installer may enable, in order. The package executor's units
  # are installed but deliberately absent from this list.
  local -r ENABLE_CANDIDATES="bitacora-agent.service bitacora-smart.timer bitacora-dnf.timer bitacora-vpn.timer"

  local hub="" code="" enroll_file="" arg_given=0 require_code=0 replace=0 with_vpn=0 allow_loopback_http=0 u
  # Set once a backup exists, so that any failure from then on says how to
  # undo what was already done.
  local backup=""

  info() { printf '==> %s\n' "$*"; }
  note() { printf '    %s\n' "$*"; }
  warn() { printf 'warning: %s\n' "$*" >&2; }
  die() {
    printf '\nerror: %s\n' "$1" >&2
    shift
    local line
    for line in "$@"; do printf '       %s\n' "$line" >&2; done
    exit 1
  }

  usage() {
    cat <<'USAGE'
Usage: install.sh --hub https://HUB [--require-code] [--code-file PATH] [--code CODE] [--replace] [--with-vpn]

  --hub URL     the hub this installer was downloaded from (https:// only)
  --code CODE   one-time enrollment code from the panel ("Add server");
                required on a machine without an installation. Deprecated:
                an argument shows in the process list. Prefer one of:
  --code-file PATH
                read the code from a file that contains only the code
  BITACORA_ENROLL_CODE=CODE
                the same, from the environment (read once, then removed)
  --require-code
                stop, before changing anything, if no code arrived by any of
                the ways above. The command from the panel passes it: a code
                lost on the way is reported instead of the installer running
                as an update, which would not enroll the machine
  --replace     with --code: replace an existing installation (for example,
                to move this machine to another hub). The current host_id,
                token and agent.env are backed up, and the outbound queue is
                set aside because the new hub would reject it
  --with-vpn    enable bitacora-vpn.timer (WireGuard status; it runs with
                CAP_NET_ADMIN, so it is off unless asked for)
  --help        show this help

Without --code on a working installation, the installer updates binaries and
unit files only, and keeps identity, token, agent.env and the enablement state
it finds.

Testing only:
  --allow-insecure-http-on-loopback-for-testing
                accept an http:// hub URL on 127.0.0.1, ::1 or localhost.
                Never use it on a real machine.
USAGE
  }

  # ---- Helpers ------------------------------------------------------------------

  install_atomically() { # mode src dst
    local mode=$1 src=$2 dst=$3
    install -d -o root -g root -m 0755 "$(dirname "$dst")"
    install -o root -g root -m "$mode" "$src" "$dst.new.$$"
    mv -f "$dst.new.$$" "$dst"
    printf '    installed %s\n' "$dst"
  }

  # wait_for_agent requires the agent active, then still active after the
  # unit's RestartSec, so a crash loop is not reported as a success.
  wait_for_agent() {
    local _
    for _ in $(seq 1 30); do
      if systemctl is-active --quiet bitacora-agent.service; then
        sleep 7
        systemctl is-active --quiet bitacora-agent.service
        return
      fi
      sleep 1
    done
    return 1
  }

  # redact hides anything shaped like a credential in log text on stdin.
  redact() {
    sed -E \
      -e 's/([Bb]earer|[Bb]asic)[[:space:]]+[^[:space:]]+/\1 [REDACTED]/g' \
      -e 's/((token|secret|password|code|authorization)[A-Za-z0-9_.-]*[[:space:]]*[=:][[:space:]]*)[^[:space:]]+/\1[REDACTED]/Ig' \
      -e 's/[A-Za-z0-9_+=-]{24,}/[REDACTED]/g'
  }

  # write_restore_script writes <backup>/restore.sh, which puts back every file
  # listed as present in manifest.txt, removes the ones listed as absent, and
  # puts back the outbound queue of a replaced enrollment. Staged package
  # requests are deliberately not put back: they would run.
  write_restore_script() { # backup-dir
    cat >"$1/restore.sh" <<'RESTORE'
#!/usr/bin/env bash
# Restores what the Bitácora installer replaced, from the files next to this
# script. Files that did not exist before the install are removed, after
# disabling the units they define.
set -euo pipefail
[ "$(id -u)" -eq 0 ] || { echo "run as root" >&2; exit 1; }
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

systemctl stop bitacora-agent.service 2>/dev/null || true
while read -r state path; do
  case "$state" in
    present)
      install -d "$(dirname "$path")"
      cp -a "$HERE/files$path" "$path"
      echo "restored $path"
      ;;
    absent)
      case "$path" in
        /etc/systemd/system/*) systemctl disable --now "$(basename "$path")" 2>/dev/null || true ;;
      esac
      if [ -e "$path" ]; then
        rm -f "$path"
        echo "removed $path (it did not exist before)"
      fi
      ;;
  esac
done <"$HERE/manifest.txt"

if [ -d "$HERE/outbound-queue" ]; then
  install -d -o bitacora -g bitacora -m 0750 /var/lib/bitacora/spool/outbound
  find /var/lib/bitacora/spool/outbound -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
  find "$HERE/outbound-queue" -mindepth 1 -maxdepth 1 -exec mv -- {} /var/lib/bitacora/spool/outbound/ \;
  echo "restored the outbound queue"
fi

systemctl daemon-reload
if [ "${1:-}" != --leave-agent-stopped ] && [ -e /etc/systemd/system/bitacora-agent.service ]; then
  systemctl restart bitacora-agent.service
  sleep 3
  systemctl is-active bitacora-agent.service
fi
if [ -d "$HERE/pending-requests" ]; then
  echo "Staged package requests set aside by the installer remain in $HERE/pending-requests."
  echo "They are not put back on purpose: request the operation again from the panel."
fi
RESTORE
    chmod 0700 "$1/restore.sh"
  }

  on_error() { # line
    printf '\nerror: the installer stopped at line %s because a command failed (see above).\n' "$1" >&2
    if [ -n "$backup" ]; then
      printf '       Restore the previous state with: sudo bash %s/restore.sh\n' "$backup" >&2
    fi
  }
  trap 'on_error $LINENO' ERR

  # ---- Arguments --------------------------------------------------------------
  while [ $# -gt 0 ]; do
    case "$1" in
      --hub)
        [ $# -ge 2 ] || die "--hub needs a URL"
        hub=$2
        shift 2
        ;;
      --hub=*) hub=${1#--hub=}; shift ;;
      --code)
        [ $# -ge 2 ] || die "--code needs a value"
        code=$2
        arg_given=1
        shift 2
        ;;
      --code=*) code=${1#--code=}; arg_given=1; shift ;;
      --code-file)
        [ $# -ge 2 ] || die "--code-file needs a path"
        enroll_file=$2
        shift 2
        ;;
      --code-file=*) enroll_file=${1#--code-file=}; shift ;;
      --require-code) require_code=1; shift ;;
      --replace) replace=1; shift ;;
      --with-vpn) with_vpn=1; shift ;;
      --allow-insecure-http-on-loopback-for-testing) allow_loopback_http=1; shift ;;
      -h | --help) usage; exit 0 ;;
      *) die "unknown argument: $1" "Run with --help to see the options." ;;
    esac
  done

  # The code can come from an argument (visible to every local user in the
  # process list while the installer runs), a file, or the environment.
  # BITACORA_ENROLL_CODE is read once and removed from the environment so no
  # child process inherits it.
  if [ -n "$enroll_file" ]; then
    { [ "$arg_given" -eq 0 ] && [ -z "${BITACORA_ENROLL_CODE:-}" ]; } || die "give the enrollment code in only one way" "Use one of --code-file, BITACORA_ENROLL_CODE or --code."
    [ -f "$enroll_file" ] && [ -r "$enroll_file" ] || die "--code-file: cannot read the file" "Pass the path of a file that contains only the code."
    # A secret file readable by others defeats the point of using one.
    # shellcheck disable=SC2012 # one operator-given path; only the mode string is read
    case $(ls -ld -- "$enroll_file" | cut -c5-10) in
      "------") ;;
      *) warn "$enroll_file is readable by group or others; it holds a credential (chmod 600)" ;;
    esac
    local raw=""
    IFS= read -r raw <"$enroll_file" || [ -n "$raw" ] || die "--code-file: the file is empty"
    raw=${raw%"${raw##*[![:space:]]}"} # trailing CR, spaces and tabs
    code=$raw
  elif [ -n "${BITACORA_ENROLL_CODE:-}" ]; then
    [ "$arg_given" -eq 0 ] || die "give the enrollment code in only one way" "Use one of --code-file, BITACORA_ENROLL_CODE or --code."
    code=$BITACORA_ENROLL_CODE
  fi
  unset BITACORA_ENROLL_CODE
  if [ "$arg_given" -eq 1 ]; then
    warn "--code is deprecated: an argument is visible to every local user in the process list while the installer runs." \
      "Prefer --code-file PATH (a file that contains only the code) or the BITACORA_ENROLL_CODE environment variable."
  fi

  [ -n "$hub" ] || die "--hub is required" "Copy the complete command from the panel: it includes the hub URL."
  hub=${hub%/}
  if [[ "$hub" =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?(/[A-Za-z0-9._~/-]*)?$ ]] ||
    [[ "$hub" =~ ^https://\[[0-9A-Fa-f:]+\](:[0-9]+)?(/[A-Za-z0-9._~/-]*)?$ ]]; then
    :
  elif [ "$allow_loopback_http" -eq 1 ] && [[ "$hub" =~ ^http://(127\.0\.0\.1|localhost|\[::1\])(:[0-9]+)?$ ]]; then
    warn "using plain HTTP to $hub (--allow-insecure-http-on-loopback-for-testing)"
  else
    die "the hub URL must start with https://" \
      "The installer downloads code that runs as root and an enrollment secret" \
      "travels with it, so it only talks to a hub over HTTPS."
  fi
  if [ -n "$code" ] && ! [[ "$code" =~ ^[A-Za-z0-9_-]{16,128}$ ]]; then
    # The value itself is never echoed: it is a credential until it is used.
    die "the enrollment code is malformed" "Generate a new one in the panel and copy the whole command again."
  fi
  if [ "$require_code" -eq 1 ] && [ -z "$code" ]; then
    die "no enrollment code arrived; nothing was changed" \
      "The command from the panel sends it ahead of the installer, through the same pipe." \
      "Copy the complete command again (it is on one line) and run it in a POSIX shell such as bash," \
      "or pass the code with --code-file PATH or BITACORA_ENROLL_CODE."
  fi
  if [ "$replace" -eq 1 ] && [ -z "$code" ]; then
    die "--replace needs --code" "Replacing an installation enrolls this machine again, which takes a new code from the panel."
  fi

  # ---- 1. Preflight: nothing is changed before this passes ----------------------
  info "Checking this machine"
  local problems=() tool
  [ "$(id -u)" -eq 0 ] || problems+=("must run as root (pipe it into 'sudo bash -s -- ...')")
  [ "$(uname -s)" = Linux ] || problems+=("Linux is required, found $(uname -s)")
  [ "$(uname -m)" = x86_64 ] || problems+=("x86_64 (amd64) is required, found $(uname -m); other architectures are not supported yet")
  if [ ! -d /run/systemd/system ] || ! command -v systemctl >/dev/null 2>&1; then
    problems+=("systemd must be the running init system")
  fi
  local glibc=""
  glibc=$(getconf GNU_LIBC_VERSION 2>/dev/null | awk '$1 == "glibc" {print $2}') || glibc=""
  if [ -z "$glibc" ] && command -v ldd >/dev/null 2>&1; then
    glibc=$(ldd --version 2>&1 | awk 'NR == 1 && /GLIBC|GNU libc/ {print $NF}') || glibc=""
  fi
  if [ -z "$glibc" ]; then
    problems+=("glibc $MIN_GLIBC or newer is required, and none was found (musl-based systems are not supported)")
  elif [ "$(printf '%s\n%s\n' "$glibc" "$MIN_GLIBC" | sort -V | head -n 1)" != "$MIN_GLIBC" ]; then
    problems+=("glibc $MIN_GLIBC or newer is required, found $glibc")
  fi
  for tool in curl sha256sum tar gzip install find grep sed awk sort head seq mktemp stat date getent useradd usermod; do
    command -v "$tool" >/dev/null 2>&1 || problems+=("required tool not found: $tool")
  done
  if [ ${#problems[@]} -gt 0 ]; then
    die "this machine cannot run the Bitácora agent installer; nothing was changed" "${problems[@]}"
  fi

  # ---- 2. Existing installation --------------------------------------------------
  local has_host_id=0 has_token=0 mode
  [ -e "$HOST_ID_FILE" ] && has_host_id=1
  [ -e "$TOKEN_FILE" ] && has_token=1
  if [ "$has_host_id" -eq 0 ] && [ "$has_token" -eq 0 ]; then
    [ -n "$code" ] || die "this machine has no Bitácora installation and no enrollment code was given" \
      "Copy the complete command from the panel (\"Add server\"): it carries a one-time code."
    mode=fresh
  elif [ -n "$code" ] && [ "$replace" -eq 0 ]; then
    die "this machine already has a Bitácora agent installation; nothing was changed" \
      "host_id: $([ "$has_host_id" -eq 1 ] && echo present || echo absent), token: $([ "$has_token" -eq 1 ] && echo present || echo absent)." \
      "- To update its binaries and units and keep its identity, run the installer" \
      "  again without --code." \
      "- To enroll it again (for example, to move it to another hub), add --replace." \
      "  Its host_id, token and agent.env are backed up first, and its outbound" \
      "  queue is set aside. The enrollment code was not used."
  elif [ -n "$code" ]; then
    mode=replace
  elif [ "$has_host_id" -eq 1 ] && [ "$has_token" -eq 1 ]; then
    mode=update
  else
    die "this installation is incomplete (host_id: $([ "$has_host_id" -eq 1 ] && echo present || echo absent), token: $([ "$has_token" -eq 1 ] && echo present || echo absent)); nothing was changed" \
      "Enroll it again with a new code from the panel: add --code CODE --replace."
  fi

  if systemctl is-active --quiet "$EXECUTOR_SERVICE_UNIT" 2>/dev/null; then
    die "$EXECUTOR_SERVICE_UNIT is running a package operation right now; nothing was changed" \
      "Wait until it finishes and run the installer again."
  fi

  if [ "$mode" = update ] && [ -r "$ENV_FILE" ]; then
    local configured_hub
    configured_hub=$(sed -n 's/^BITACORA_HUB_URL=//p' "$ENV_FILE" | tail -n 1)
    configured_hub=${configured_hub%/}
    if [ -n "$configured_hub" ] && [ "$configured_hub" != "$hub" ]; then
      warn "this agent reports to $configured_hub, and the kit comes from $hub."
      warn "agent.env is not changed; use --code and --replace to move the agent to another hub."
    fi
  fi

  # ---- 3. Download and verify -----------------------------------------------------
  local tmp
  tmp=$(mktemp -d "${TMPDIR:-/tmp}/bitacora-install.XXXXXXXX")
  # shellcheck disable=SC2064 # expand now: tmp is local to this function
  trap "rm -rf '$tmp'" EXIT

  local curl_opts=(-fsS --retry 3 --connect-timeout 15 --max-time 900)
  if [[ "$hub" == https://* ]]; then
    curl_opts+=(--proto "=https" --tlsv1.2)
  else
    curl_opts+=(--proto "=http")
  fi
  info "Downloading the agent kit from $hub"
  curl "${curl_opts[@]}" -o "$tmp/linux-amd64.tar.gz.sha256" "$hub/v1/agent/linux-amd64.tar.gz.sha256" ||
    die "could not download the kit checksum from $hub; nothing was changed" \
      "A 404 means this hub was deployed without the agent kit (ADR-0032)."
  curl "${curl_opts[@]}" -o "$tmp/linux-amd64.tar.gz" "$hub/v1/agent/linux-amd64.tar.gz" ||
    die "could not download the kit from $hub; nothing was changed"

  local expected actual
  expected=$(awk 'NR == 1 {print $1}' "$tmp/linux-amd64.tar.gz.sha256")
  [[ "$expected" =~ ^[0-9a-f]{64}$ ]] || die "the kit checksum served by $hub is malformed; nothing was changed"
  actual=$(sha256sum "$tmp/linux-amd64.tar.gz" | awk '{print $1}')
  [ "$actual" = "$expected" ] || die "the downloaded kit does not match its checksum; nothing was changed" \
    "expected $expected" "got      $actual" \
    "The download is corrupt or was modified. Try again; if it persists, check the hub."
  info "Kit checksum verified: $actual"

  # Only plain files and directories with the kit's own shape: no absolute
  # paths, no '..', no links or devices.
  local listing
  listing=$(tar -P -tvzf "$tmp/linux-amd64.tar.gz") || die "the kit archive cannot be read; nothing was changed"
  if grep -qv '^[-d]' <<<"$listing"; then
    die "the kit contains something other than plain files and directories; nothing was changed"
  fi
  local member
  while IFS= read -r member; do
    if [[ "$member" = /* || "/$member/" = *"/../"* ]]; then
      die "the kit contains an unsafe archive member; nothing was changed"
    fi
    [[ "$member" =~ ^((bin|systemd|scripts)/?|(bin|systemd|scripts)/[A-Za-z0-9._-]+|COMMIT|SHA256SUMS)$ ]] ||
      die "the kit contains an unexpected entry: $member; nothing was changed"
  done < <(tar -P -tzf "$tmp/linux-amd64.tar.gz")

  local kit="$tmp/kit"
  mkdir "$kit"
  tar -xzf "$tmp/linux-amd64.tar.gz" -C "$kit" --no-same-owner ||
    die "the kit archive cannot be extracted; nothing was changed"

  [ -f "$kit/SHA256SUMS" ] || die "the kit has no SHA256SUMS; nothing was changed"
  if grep -Evq '^[0-9a-f]{64}  [A-Za-z0-9._/-]+$' "$kit/SHA256SUMS"; then
    die "the kit's SHA256SUMS is malformed; nothing was changed"
  fi
  (cd "$kit" && sha256sum --check --strict --quiet SHA256SUMS) ||
    die "a file inside the kit does not match SHA256SUMS; nothing was changed"
  local listed present
  listed=$(awk '{print $2}' "$kit/SHA256SUMS" | LC_ALL=C sort)
  present=$(cd "$kit" && find . -type f ! -name SHA256SUMS -printf '%P\n' | LC_ALL=C sort)
  [ "$listed" = "$present" ] || die "the kit's files and SHA256SUMS disagree; nothing was changed"

  local f
  for f in COMMIT scripts/provision-user.sh bin/bitacora-run systemd/bitacora-agent.env.example; do
    [ -f "$kit/$f" ] || die "the kit is missing $f; nothing was changed"
  done
  local bin
  for bin in $UNIT_BINARIES; do
    [ -f "$kit/bin/$bin" ] || die "the kit is missing bin/$bin; nothing was changed"
    [ -f "$kit/systemd/$bin.service" ] || die "the kit is missing systemd/$bin.service; nothing was changed"
  done
  # ADR-0020: an agent built without cgo carries a journald stub that only
  # reports this error. It must never be installed.
  if grep -qaF 'requires cgo and libsystemd' "$kit/bin/bitacora-agent"; then
    die "the kit's bitacora-agent was built without journald (ADR-0020); nothing was changed"
  fi
  local kit_commit
  kit_commit=$(head -n 1 "$kit/COMMIT")
  [[ "$kit_commit" =~ ^([0-9a-f]{7,40}|unknown)$ ]] || die "the kit's COMMIT is malformed; nothing was changed"

  # Every destination comes from the ExecStart= of the kit's own unit.
  local -A dest=()
  local exec_start
  for bin in $UNIT_BINARIES; do
    exec_start=$(sed -n 's/^ExecStart=//p' "$kit/systemd/$bin.service" | head -n 1 | awk '{print $1}')
    [[ "$exec_start" =~ ^/usr/(bin|libexec/bitacora)/$bin$ ]] ||
      die "systemd/$bin.service starts '$exec_start', not a path the installer accepts; nothing was changed"
    dest[$bin]=$exec_start
  done
  dest[bitacora-run]=$RUN_DST
  local units=()
  for f in "$kit"/systemd/*.service "$kit"/systemd/*.timer "$kit"/systemd/*.path; do
    [ -f "$f" ] && units+=("$(basename "$f")")
  done

  # ---- Plan -------------------------------------------------------------------------
  echo
  info "Installing the Bitácora agent kit, commit $kit_commit ($mode)"
  case "$mode" in
    fresh) note "New installation: enroll this machine with the one-time code." ;;
    replace) note "Replace the existing installation: back up host_id, token and agent.env," \
      && note "set the outbound queue aside and enroll this machine again." ;;
    update) note "Update binaries and unit files; identity, token and agent.env stay as they are." ;;
  esac
  echo

  # ---- Backup (including pre-existing files on a fresh install) -----------------------------------------------
  local was_active_agent=0 was_active_executor_path=0
  local -A existed=()
  for u in "${units[@]}"; do
    [ -e "$UNIT_DIR/$u" ] && existed[$u]=1
  done
  local needs_backup=0
  [ "$mode" != fresh ] && needs_backup=1
  [ -e "$ENV_FILE" ] && needs_backup=1
  for bin in "${!dest[@]}"; do [ ! -e "${dest[$bin]}" ] || needs_backup=1; done
  for u in "${units[@]}"; do [ ! -e "$UNIT_DIR/$u" ] || needs_backup=1; done
  if [ "$needs_backup" -eq 1 ]; then
    local ts
    ts=$(date -u +%Y%m%dT%H%M%SZ)
    backup="$BACKUP_ROOT/$ts"
    install -d -o root -g root -m 0700 "$BACKUP_ROOT"
    if ! mkdir -m 0700 "$backup" 2>/dev/null; then
      backup="$BACKUP_ROOT/$ts-$$"
      mkdir -m 0700 "$backup"
    fi
    mkdir -m 0700 "$backup/files"
    {
      echo "# Bitácora installer backup: $mode to kit commit $kit_commit"
      for bin in "${!dest[@]}"; do echo "file ${dest[$bin]}"; done
      for u in "${units[@]}"; do echo "file $UNIT_DIR/$u"; done
      if [ "$mode" != update ]; then
        echo "file $HOST_ID_FILE"
        echo "file $TOKEN_FILE"
        echo "file $ENV_FILE"
      fi
    } >"$backup/targets"
    local path
    : >"$backup/manifest.txt"
    while read -r _ path; do
      if [ -e "$path" ]; then
        cp -a --parents "$path" "$backup/files"
        echo "present $path" >>"$backup/manifest.txt"
      else
        echo "absent $path" >>"$backup/manifest.txt"
      fi
    done < <(grep '^file ' "$backup/targets")
    rm -f "$backup/targets"
    write_restore_script "$backup"
    info "Backed up everything this run replaces to $backup"
    note "To undo it: sudo bash $backup/restore.sh"

    systemctl is-active --quiet "$AGENT_UNIT" && was_active_agent=1
    systemctl is-active --quiet "$EXECUTOR_PATH_UNIT" && was_active_executor_path=1
    info "Stopping $AGENT_UNIT"
    systemctl stop "$AGENT_UNIT" 2>/dev/null || true
    # So that moving staged requests out below cannot start the executor.
    [ "$was_active_executor_path" -eq 0 ] || systemctl stop "$EXECUTOR_PATH_UNIT"

    if [ -d "$REQUESTS_DIR" ] && [ -n "$(find "$REQUESTS_DIR" -mindepth 1 -maxdepth 1 ! -type d -print -quit)" ]; then
      mkdir -m 0700 "$backup/pending-requests"
      find "$REQUESTS_DIR" -mindepth 1 -maxdepth 1 ! -type d -exec mv -- {} "$backup/pending-requests/" \;
      warn "staged package requests were set aside in $backup/pending-requests and NOT executed."
      warn "If you still want that operation, request it again from the panel."
    fi
    if [ "$mode" = replace ]; then
      if [ -d "$OUTBOUND_DIR" ] && [ -n "$(find "$OUTBOUND_DIR" -mindepth 1 -maxdepth 1 -print -quit)" ]; then
        mkdir -m 0700 "$backup/outbound-queue"
        find "$OUTBOUND_DIR" -mindepth 1 -maxdepth 1 -exec mv -- {} "$backup/outbound-queue/" \;
        note "Outbound queue of the previous enrollment set aside in $backup/outbound-queue"
      fi
      # Moved, not copied: enroll must start from no identity and no token.
      rm -f "$HOST_ID_FILE" "$TOKEN_FILE" "$ENV_FILE"
    fi
  fi

  local failed_hint="Nothing else was changed after this point."
  [ -z "$backup" ] || failed_hint="Restore the previous state with: sudo bash $backup/restore.sh"

  # ---- 4. User, directories, binaries and units ----------------------------------
  info "Provisioning the bitacora user and its directories"
  bash "$kit/scripts/provision-user.sh" || die "provision-user.sh failed" "$failed_hint"

  info "Installing binaries"
  for bin in "${!dest[@]}"; do
    install_atomically 0755 "$kit/bin/$bin" "${dest[$bin]}"
  done
  info "Installing unit files"
  for u in "${units[@]}"; do
    install_atomically 0644 "$kit/systemd/$u" "$UNIT_DIR/$u"
  done
  systemctl daemon-reload

  # ---- 5. agent.env and enrollment (fresh and replace) ---------------------------
  if [ "$mode" != update ]; then
    install -d -o root -g bitacora -m 0750 "$CONF_DIR"
    grep -q '^BITACORA_HUB_URL=' "$kit/systemd/bitacora-agent.env.example" ||
      die "the kit's bitacora-agent.env.example has no BITACORA_HUB_URL line" "$failed_hint"
    sed "s|^BITACORA_HUB_URL=.*|BITACORA_HUB_URL=$hub|" "$kit/systemd/bitacora-agent.env.example" >"$ENV_FILE.new"
    chown root:bitacora "$ENV_FILE.new"
    chmod 0640 "$ENV_FILE.new"
    mv -f "$ENV_FILE.new" "$ENV_FILE"
    info "Wrote $ENV_FILE"

    info "Enrolling this machine with $hub"
    # The code goes through a pipe, never an argument of the enroll command.
    local enroll_status=0
    printf '%s\n' "$code" | "${dest[bitacora-agent]}" enroll -hub "$hub" -code - -token-file "$TOKEN_FILE" -host-id-path "$HOST_ID_FILE" || enroll_status=$?
    if [ "$enroll_status" -ne 0 ]; then
      # Exit status of `bitacora-agent enroll`: 4 means the outcome is unknown
      # (timeout, network, unreadable answer or a local write that failed
      # after the hub answered), so the hub may already have committed the
      # enrollment and revoked the previous credential. Anything else means
      # the hub refused or nothing was sent. 5 means the hub stayed too busy
      # for the whole retry budget: it answered 429 or 503 before looking at
      # the code, so nothing was enrolled and the code is still valid.
      if [ "$mode" = replace ]; then
        local restore_option=()
        [ "$was_active_agent" -eq 1 ] || restore_option+=(--leave-agent-stopped)
        if ! bash "$backup/restore.sh" "${restore_option[@]}"; then
          die "enrollment failed and automatic restoration failed" "$failed_hint"
        fi
        if [ "$was_active_executor_path" -eq 1 ] && ! systemctl start "$EXECUTOR_PATH_UNIT"; then
          warn "$EXECUTOR_PATH_UNIT was active before and could not be started again; start it by hand."
        fi
        if [ "$enroll_status" -eq 4 ]; then
          die "the enrollment did not finish and its outcome is unknown; the previous files were put back" \
            "If the hub had already accepted a code issued for this server, it revoked the previous token, and the restored agent will be rejected." \
            "In that case issue a new enrollment code for this server from its page in the panel (Re-enroll this server) and run the installer again with --replace." \
            "If the agent reports normally, nothing else is needed."
        fi
        if [ "$enroll_status" -eq 5 ]; then
          die "the hub was too busy to enroll this machine; nothing was enrolled and the previous files were put back" \
            "The enrollment code was not used and stays valid until it expires (15 minutes after it was issued)." \
            "Run the same command again in a few seconds."
        fi
        die "the hub did not accept the enrollment code; the previous enrollment is still in place" \
          "Codes are single-use and expire after 15 minutes: generate a new command in the panel." \
          "To re-enroll a server that already exists, use a code issued for that server from its page in the panel."
      fi
      if [ "$enroll_status" -eq 4 ]; then
        die "the enrollment did not finish and its outcome is unknown; the hub may already have accepted the code" \
          "A proxy in front of the hub, a timeout or a lost answer can hide the result." \
          "If this server appears in the panel but the agent does not report, issue a new enrollment code for it and run the installer again. If it does not appear, run the same command again." \
          "$failed_hint"
      fi
      if [ "$enroll_status" -eq 5 ]; then
        die "the hub was too busy to enroll this machine; nothing was enrolled" \
          "The enrollment code was not used and stays valid until it expires (15 minutes after it was issued)." \
          "Run the same command again in a few seconds: it finishes the installation." \
          "$failed_hint"
      fi
      die "the hub did not accept the enrollment code" \
        "Codes are single-use and expire after 15 minutes: generate a new command in the panel." \
        "$failed_hint"
    fi
    # The hub revokes the previous credentials of a host when a code issued
    # for that host replaces it, so from here on the restore script may put
    # back a token the hub no longer accepts.
    [ "$mode" != replace ] || [ -z "$backup" ] ||
      failed_hint="$failed_hint If the hub already revoked the previous token (the code was issued for this server), the restored agent needs a new enrollment code."
    # ---- 6. Token and configuration permissions (ADR-0020) -----------------------
    chown root:bitacora "$TOKEN_FILE"
    chmod 0640 "$TOKEN_FILE"
    chown root:bitacora "$CONF_DIR"
    chmod 0750 "$CONF_DIR"
  else
    local token_mode conf_mode
    token_mode=$(stat -c '%U:%G %a' "$TOKEN_FILE")
    conf_mode=$(stat -c '%U:%G %a' "$CONF_DIR")
    [ "$token_mode" = "root:bitacora 640" ] || warn "$TOKEN_FILE is $token_mode, expected root:bitacora 640 (left unchanged)"
    [ "$conf_mode" = "root:bitacora 750" ] || warn "$CONF_DIR is $conf_mode, expected root:bitacora 750 (left unchanged)"
  fi

  # ---- 7. Enable and start ------------------------------------------------------------
  info "Enabling units"
  for u in $ENABLE_CANDIDATES; do
    [ -e "$UNIT_DIR/$u" ] || continue
    # Only an update keeps the enablement state it finds for every unit: a
    # working installation exists, so what the operator chose is meaningful
    # (never turn on a helper they turned off, never turn off one they turned
    # on). A replace keeps it for the helpers but always enables the agent it
    # just enrolled. A fresh run has no working enrollment, so unit files left
    # by an earlier failed run say nothing about any choice: the table below
    # applies as on a clean machine.
    if [ -n "${existed[$u]:-}" ] &&
      { [ "$mode" = update ] || { [ "$mode" = replace ] && [ "$u" != bitacora-agent.service ]; }; }; then
      if [ "$u" = bitacora-vpn.timer ] && [ "$with_vpn" -eq 1 ]; then
        systemctl enable --now "$u"
      fi
      continue
    fi
    case "$u" in
      bitacora-agent.service) systemctl enable "$u" ;;
      bitacora-smart.timer)
        systemctl enable --now "$u"
        command -v smartctl >/dev/null 2>&1 ||
          warn "smartctl is not installed: bitacora-smart will report that it cannot read disks (install smartmontools)"
        ;;
      bitacora-dnf.timer)
        if command -v dnf >/dev/null 2>&1; then systemctl enable --now "$u"; fi
        ;;
      bitacora-vpn.timer)
        if [ "$with_vpn" -eq 1 ]; then systemctl enable --now "$u"; fi
        ;;
    esac
  done
  # Older helpers wrote WireGuard private and preshared keys into this spool
  # entry. Drop it on every install and upgrade: a missing entry reads as "no
  # items" and the timer (when enabled) recreates a sanitized one.
  rm -f /var/lib/bitacora/spool/vpn.json
  [ "$was_active_executor_path" -eq 0 ] || systemctl start "$EXECUTOR_PATH_UNIT"

  if [ "$mode" != update ] || [ "$was_active_agent" -eq 1 ] || [ "$(systemctl is-enabled "$AGENT_UNIT" 2>/dev/null || true)" = enabled ]; then
    info "Starting $AGENT_UNIT"
    systemctl restart "$AGENT_UNIT"
    if ! wait_for_agent; then
      echo >&2
      echo "Last agent log lines:" >&2
      journalctl -u "$AGENT_UNIT" -n 20 --no-pager -o cat 2>&1 | redact >&2 || true
      die "$AGENT_UNIT did not stay active" "Inspect it with: journalctl -u $AGENT_UNIT" "$failed_hint"
    fi
  else
    warn "$AGENT_UNIT was neither running nor enabled before the update; it was left stopped"
  fi

  # ---- Summary ---------------------------------------------------------------------------
  echo
  info "Done. Unit state:"
  for u in bitacora-agent.service bitacora-smart.timer bitacora-dnf.timer bitacora-vpn.timer "$EXECUTOR_PATH_UNIT"; do
    [ -e "$UNIT_DIR/$u" ] || continue
    printf '    %-36s %-10s %s\n' "$u" "$(systemctl is-enabled "$u" 2>/dev/null || true)" "$(systemctl is-active "$u" 2>/dev/null || true)"
  done
  echo
  note "The package executor is installed but not enabled (ADR-0022). Enabling it"
  note "is a manual, per-host decision: see packaging/README.md in the source."
  [ "$with_vpn" -eq 1 ] || note "bitacora-vpn.timer stays off unless you run the installer with --with-vpn."
  command -v dnf >/dev/null 2>&1 || note "bitacora-dnf.timer is not enabled: this machine has no dnf."
  [ -z "$backup" ] || note "Backup and restore script: $backup"
  note "Agent and helpers built from: $SOURCE_REPO/tree/$kit_commit"
}

bitacora_install_main "$@"
# bitacora-installer:end
