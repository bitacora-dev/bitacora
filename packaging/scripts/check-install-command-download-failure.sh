#!/usr/bin/env bash
# Checks what the install command the panel renders does when what arrives is
# not the whole installer: an HTTP error, or a 200 whose body is an HTML page,
# empty, JSON, another script, the installer cut short, the installer followed
# by something else, or the start of the installer only. In every case NOT ONE
# byte of the body may be interpreted by a shell: the command must print one
# clear message on stderr ("could not download the installer; nothing was
# installed"), exit non-zero and touch nothing.
#
#   BITACORA_TEST_COMMAND=... BITACORA_TEST_CODE=... check-install-command-download-failure.sh
#
# BITACORA_TEST_COMMAND is the exact text the panel shows (it holds the code).
# BITACORA_TEST_SHELLS (default "bash dash zsh") lists the shells the pasted
# command is run in; a shell that is not installed is skipped and said so.
# BITACORA_TEST_INSTALLER (default: install.sh next to this script) is the
# real installer used by the sweep; the tests point it at mutated copies.
#
# Parts, each run by a child process in parallel with its own temporary files:
# one per shell (the scenarios below, with a stand-in installer), and one for
# the real installer (the sweep). Narrowing, for tests and for a human:
# BITACORA_TEST_ONLY (scenario names, substrings, separated by @),
# BITACORA_TEST_SWEEP=0, BITACORA_TEST_JOBS (sweep workers, at most 8),
# BITACORA_TEST_FULL=1 (every line boundary of the installer in the sweep, not
# the default sample).
#
# Nothing passes by not running: every child ends with "done [label]: ran/planned"
# and the coordinator requires ran == planned > 0 (0/0 only for a shell that is
# not installed), the child's exit status, and one such line per expected
# label. BITACORA_TEST_ONLY naming no scenario fails. BITACORA_TEST_SELFTEST
# (kill, noplan) is for the tests: it makes sweep worker 0 die, or the plan
# empty.
#
# How "nothing ran" is proven, not inferred from the exit status:
#   - every foreign body carries a line that, if a shell interpreted it,
#     creates a side-effect file (or, for JSON, calls a command named after its
#     first key, which is a recording stub on PATH);
#   - stderr must be exactly the expected message: a shell that interpreted
#     HTML or JSON would add its own errors;
#   - in the sweep, PATH holds only stubs that record a call and fail, so even
#     a mistake cannot touch the machine, and any call fails the cut.
#
# Needs no root and no systemd. `curl` and `sudo` are stubs on PATH; the sudo
# stub resets the environment (env -i), like a default sudoers with env_reset.
# The exit status of the pasted line is the one of its last pipeline element,
# `sudo bash`, in every POSIX shell (none of them has pipefail on by default).

set -Eeuo pipefail

command_text=${BITACORA_TEST_COMMAND:-}
code=${BITACORA_TEST_CODE:-}
[ -n "$command_text" ] && [ -n "$code" ] || { echo "set BITACORA_TEST_COMMAND and BITACORA_TEST_CODE" >&2; exit 2; }

# The coordinator runs the parts as independent children in parallel, each with
# its own temporary directory, stubs and records.
if [ -z "${BITACORA_TEST_CHILD:-}" ]; then
  coord=$(mktemp -d)
  trap 'rm -rf "$coord"' EXIT
  n=0
  for sh in ${BITACORA_TEST_SHELLS-bash dash zsh}; do
    BITACORA_TEST_CHILD=1 BITACORA_TEST_SHELLS=$sh BITACORA_TEST_SWEEP=0 \
      BITACORA_TEST_COMMAND=$command_text BITACORA_TEST_CODE=$code \
      bash "${BASH_SOURCE[0]}" >"$coord/$n.out" 2>"$coord/$n.err" </dev/null &
    pids[n]=$!
    labels[n]=$sh
    n=$((n + 1))
  done
  if [ "${BITACORA_TEST_SWEEP:-1}" = 1 ]; then
    BITACORA_TEST_CHILD=1 BITACORA_TEST_SHELLS='' \
      BITACORA_TEST_COMMAND=$command_text BITACORA_TEST_CODE=$code \
      bash "${BASH_SOURCE[0]}" >"$coord/$n.out" 2>"$coord/$n.err" </dev/null &
    pids[n]=$!
    labels[n]="sweep"
    n=$((n + 1))
  fi
  [ "$n" -gt 0 ] || { echo "FAIL: nothing was run (no shell and no sweep selected)" >&2; exit 1; }
  coord_fail=0
  # A child that died, or ran nothing, must not look like success: besides its
  # exit status, each child reports "done [label]: ran/planned ...", and ran
  # must equal planned, and be more than 0 unless the shell is not installed.
  require_done() { # file label
    local line count
    count=$(grep -c -F "done [$2]: " "$1" || true)
    line=$(grep -F "done [$2]: " "$1" | head -n 1 || true)
    local pattern=': ([0-9]+)/([0-9]+) (.*)$'
    if [ "$count" -ne 1 ] || ! [[ "$line" =~ $pattern ]]; then
      echo "FAIL [$2]: the child did not report what it ran ('done [$2]' lines: $count)" >&2
      return 1
    fi
    local ran=${BASH_REMATCH[1]} planned=${BASH_REMATCH[2]} rest=${BASH_REMATCH[3]}
    if [ "$ran" -ne "$planned" ]; then
      echo "FAIL [$2]: ran $ran of $planned planned" >&2
      return 1
    fi
    if [ "$planned" -eq 0 ] && [[ "$rest" != skipped* ]]; then
      echo "FAIL [$2]: nothing was planned, so nothing was checked" >&2
      return 1
    fi
  }
  for ((j = 0; j < n; j++)); do
    wait "${pids[j]}" || { coord_fail=1; echo "FAIL [${labels[j]}]: the child ended with a non-zero status" >&2; }
    cat "$coord/$j.out"
    cat "$coord/$j.err" >&2
    require_done "$coord/$j.out" "${labels[j]}" || coord_fail=1
  done
  exit "$coord_fail"
fi
unset BITACORA_TEST_COMMAND BITACORA_TEST_CODE
only=${BITACORA_TEST_ONLY-}   # scenario names (substrings) separated by @; empty: all
shells=${BITACORA_TEST_SHELLS-"bash dash zsh"}
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
real_installer=${BITACORA_TEST_INSTALLER:-$here/install.sh}
real_bash=$(command -v bash)
real_cat=$(command -v cat)
real_env=$(command -v env)
download_msg='bitacora: could not download the installer; nothing was installed'

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/out"

# $work is double-quoted into the stubs, so they know where to write.
cat >"$work/bin/curl" <<STUB
#!/usr/bin/env bash
"$real_cat" "$work/payload"
exit "\$("$real_cat" "$work/curl-status")"
STUB
cat >"$work/bin/sudo" <<STUB
#!/usr/bin/env bash
# env_reset: nothing from the caller's environment survives except PATH.
exec "$real_env" -i PATH="$PATH" "\$@"
STUB
# A JSON body interpreted by a shell runs its first key as a command: this
# stub is that command, and records that it ran.
cat >"$work/bin/error:" <<STUB
#!/bin/sh
: >"$work/out/side"
STUB
chmod +x "$work/bin/curl" "$work/bin/sudo" "$work/bin/error:"

# The stand-in follows install.sh: the shebang, the start marker on the second
# line, one function called on its own line, the end marker as the last line.
# Like install.sh, it sets -Eeuo pipefail, and its own failures are exit calls
# with their own message.
cat >"$work/installer.sh" <<STUB
#!/usr/bin/env bash
# bitacora-installer:begin
fake_installer() {
  set -Eeuo pipefail
  [ "\$#" -gt 0 ] || { echo "error: --hub is required" >&2; exit 1; }
  printf 'ran\n' >"$work/out/ran"
  [ ! -e "$work/ret" ] || { set +e; return 4; }
  [ ! -e "$work/fail" ] || { echo "error: the installer failed on its own" >&2; exit 3; }
  printf '%s' "\${BITACORA_ENROLL_CODE:-}" >"$work/out/received"
  unset BITACORA_ENROLL_CODE
}
fake_installer "\$@"
# bitacora-installer:end
STUB

installer=$(<"$work/installer.sh")$'\n'
total=${#installer}
side_line=": >\"$work/out/side\""
# Offsets in the stand-in, in bytes (it is ASCII).
upto() { local head=${installer%%"$1"*}; echo $((${#head} + ${#1})); } # end of the first occurrence of $1
after_begin=$(upto $'# bitacora-installer:begin\n')
mid_function=$(upto 'set -Eeuo pipefail')
call_line='fake_installer "$@"'
after_call=$(upto "$call_line"$'\n')
call_line_start=$((after_call - ${#call_line} - 1))
mid_end_marker=$((after_call + 14))

# name|curl status|payload|what the payload is
#   payload: "html", "json", "script", "begin-only", "end-only" (another
#   script ending with the end marker line), "garbage" (the whole
#   stand-in followed by a line with a side effect), or a byte count of the
#   stand-in ("all" for all of it)
# Every scenario but the controls expects: status 1, stderr exactly the
# download message, nothing on stdout, no side effect, the installer not run.
scenarios=(
  "curl fails, no output|22|0"
  "curl fails after the whole installer|56|all"
  "HTTP 200 with an empty body|0|0"
  "HTTP 200 with an HTML page from a proxy|0|html"
  "HTTP 200 with JSON|0|json"
  "HTTP 200 with a different shell script|0|script"
  "HTTP 200 with the start marker only|0|begin-only"
  "HTTP 200 with the end marker only|0|end-only"
  "cut right after the start marker|18|$after_begin"
  "cut inside the function|18|$mid_function"
  "cut right before the call line|18|$call_line_start"
  "cut right after the call line, curl exit 0|0|$after_call"
  "cut inside the end marker|18|$mid_end_marker"
  "cut before the final newline|0|$((total - 1))"
  "the installer followed by trailing garbage|0|garbage"
)
# name|marker file|expected status|expected stderr substring (empty: none)
#   The controls: the whole stand-in runs; its own failures keep their status
#   and message, with no download message on top.
controls=(
  "whole download, installer succeeds||0|"
  "whole download, installer fails by itself|fail|3|failed on its own"
  "whole download, installer returns non-zero without exit|ret|4|"
)

make_payload() { # $1 payload spec
  case "$1" in
    html) printf '%s\n' '<!DOCTYPE html>' '<html><head><title>Sign in to the network</title></head>' '<body>' "$side_line" '</body></html>' ;;
    json) printf '%s\n' '{' '  "error": "unauthorized"' '}' ;;
    script) printf '%s\n' '#!/bin/sh' "$side_line" ;;
    begin-only) printf '%s\n' '#!/usr/bin/env bash' '# bitacora-installer:begin' "$side_line" ;;
    end-only) printf '%s\n' '#!/bin/sh' "$side_line" '# bitacora-installer:end' ;;
    garbage) printf '%s' "$installer"; printf '%s\n' "$side_line" ;;
    all) printf '%s' "$installer" ;;
    *) printf '%s' "${installer:0:$1}" ;;
  esac >"$work/payload"
}

fail=0
run_command() { # $1 shell
  printf '%s\n' "$command_text" >"$work/cmd.sh"
  status=0
  PATH="$work/bin:$PATH" "$1" "$work/cmd.sh" >"$work/stdout" 2>"$work/stderr" || status=$?
}

selected() { # $1 scenario name: 0 when BITACORA_TEST_ONLY is empty or names it
  [ -n "$only" ] || return 0
  local w
  IFS='@' read -r -a wants <<<"$only"
  for w in "${wants[@]}"; do [[ "$1" == *"$w"* ]] && return 0; done
  return 1
}

for sh in $shells; do
  if ! command -v "$sh" >/dev/null 2>&1; then
    echo "skip [$sh]: not installed on this machine"
    echo "done [$sh]: 0/0 skipped (not installed)"
    continue
  fi
  # A requested name that matches no scenario would run nothing and pass.
  if [ -n "$only" ]; then
    IFS='@' read -r -a wants <<<"$only"
    for w in "${wants[@]}"; do
      found=0
      for scenario in "${scenarios[@]}" "${controls[@]}"; do
        IFS='|' read -r name _ <<<"$scenario"
        [[ "$name" == *"$w"* ]] && found=1
      done
      if [ "$found" -eq 0 ]; then
        echo "FAIL [$sh]: BITACORA_TEST_ONLY names '$w', which matches no scenario" >&2
        fail=1
      fi
    done
  fi
  planned=0
  ran=0
  for scenario in "${scenarios[@]}" "${controls[@]}"; do
    IFS='|' read -r name _ <<<"$scenario"
    ! selected "$name" || planned=$((planned + 1))
  done

  for scenario in "${scenarios[@]}"; do
    IFS='|' read -r name curl_status payload <<<"$scenario"
    selected "$name" || continue
    rm -f "$work/out"/* "$work/fail" "$work/ret"
    make_payload "$payload"
    printf '%s' "$curl_status" >"$work/curl-status"
    run_command "$sh"
    err=$(<"$work/stderr")
    problems=""
    [ "$status" -eq 1 ] || problems="$problems status $status, want 1;"
    [ "$err" = "$download_msg" ] || problems="$problems stderr is not exactly the download message: '${err//"$code"/<CODE>}';"
    [ ! -e "$work/out/side" ] || problems="$problems a line of the body was executed (side effect);"
    [ ! -e "$work/out/ran" ] || problems="$problems the installer ran;"
    [ ! -s "$work/stdout" ] || problems="$problems output on stdout;"
    if [ -n "$problems" ]; then
      echo "FAIL [$sh: $name]:$problems" >&2
      fail=1
    else
      echo "ok   [$sh: $name]: exit 1, the message alone, nothing executed"
    fi
    ran=$((ran + 1))
  done

  for control in "${controls[@]}"; do
    IFS='|' read -r name marker want_status want_err <<<"$control"
    selected "$name" || continue
    rm -f "$work/out"/* "$work/fail" "$work/ret"
    [ -z "$marker" ] || : >"$work/$marker"
    make_payload all
    printf 0 >"$work/curl-status"
    run_command "$sh"
    err=$(<"$work/stderr")
    problems=""
    [ "$status" -eq "$want_status" ] || problems="$problems status $status, want $want_status;"
    [ -e "$work/out/ran" ] || problems="$problems the installer did not run;"
    [[ "$err" != *"$download_msg"* ]] || problems="$problems download message on top;"
    if [ -n "$want_err" ]; then
      [[ "$err" == *"$want_err"* ]] || problems="$problems no installer message;"
    else
      [ -z "$err" ] || problems="$problems unexpected stderr: '${err//"$code"/<CODE>}';"
    fi
    if [ -z "$marker" ] && [ "$(cat "$work/out/received" 2>/dev/null)" != "$code" ]; then
      problems="$problems the installer did not receive the code;"
    fi
    [ ! -s "$work/stdout" ] || problems="$problems output on stdout;"
    [[ "$err" != *"$code"* ]] || problems="$problems the code is on stderr;"
    if [ -n "$problems" ]; then
      echo "FAIL [$sh: $name]:$problems" >&2
      fail=1
    else
      echo "ok   [$sh: $name]: exit $status"
    fi
    ran=$((ran + 1))
  done
  echo "done [$sh]: $ran/$planned checks"
done

# ---- The real installer: the whole file runs, no prefix and no extension does --
[ "${BITACORA_TEST_SWEEP:-1}" = 1 ] || exit "$fail"

# Each cut runs the command as pasted, in bash, with a PATH that holds only:
# the curl stub (serves the cut), the sudo stub, bash itself, and stubs for
# every tool the installer uses that record the call and fail. Anything the
# installer reaches shows as a recorded call.
make_safe() { # $1 dir
  local d=$1 t
  mkdir -p "$d/safe" "$d/called"
  for t in systemctl useradd groupadd usermod install id uname mkdir rm cp mv chmod chown touch tar sha256sum sed awk grep getent ldd mktemp date cat head tail tr sort wc seq sleep journalctl ln dirname basename stat readlink find; do
    printf '#!/bin/sh\n: >>"%s/called/%s"\nexit 99\n' "$d" "$t" >"$d/safe/$t"
    chmod +x "$d/safe/$t"
  done
  cat >"$d/safe/curl" <<STUB
#!$real_bash
"$real_cat" "$d/payload"
STUB
  cat >"$d/safe/sudo" <<STUB
#!$real_bash
exec "$real_env" -i PATH="$d/safe" HOME="$d" "\$@"
STUB
  ln -s "$real_bash" "$d/safe/bash"
  chmod +x "$d/safe/curl" "$d/safe/sudo"
  printf '%s\n' "$command_text" >"$d/cmd.sh"
}

# run_cut runs the command over the first $2 bytes of the real installer (or
# "all", or "garbage": all of it plus a line with a side effect) and sets
# out/st. It records nothing outside $1.
run_cut() { # dir cut
  local d=$1
  rm -f "$d/called"/* "$d/side"
  case "$2" in
    all) "$real_cat" "$real_installer" ;;
    garbage) "$real_cat" "$real_installer"; printf ': >"%s/side"\n' "$d" ;;
    0) : ;; # BSD head rejects a zero byte count.
    *) head -c "$2" "$real_installer" ;;
  esac >"$d/payload"
  st=0
  out=$(cd "$d" && PATH="$d/safe" HOME="$d" "$real_bash" "$d/cmd.sh" 2>&1) || st=$?
}

called_list() { # dir
  local f list=""
  for f in "$1/called"/*; do [ -e "$f" ] && list="$list ${f##*/}"; done
  [ ! -e "$1/side" ] || list="$list (side effect)"
  echo "$list"
}

size=$(wc -c <"$real_installer" | tr -d ' ')
sweep_fail=0

# Controls on the real file: the whole installer passes the check and starts
# (with stubs that fail, it stops by itself with its own message), and
# the installer with trailing garbage is refused like any other body.
ctl="$work/ctl"
make_safe "$ctl"
run_cut "$ctl" all
# It stops either at its first tool (a stub) or at its own validation of the
# arguments and the code ("error: ..."), never with the download message.
if [ "$st" -eq 0 ] || [[ "$out" == *"$download_msg"* ]] || { [ -z "$(called_list "$ctl")" ] && [[ "$out" != *"error: "* ]]; }; then
  echo "FAIL [sweep: the whole real installer]: it was refused or did not start (status $st, called:$(called_list "$ctl")): ${out##*$'\n'}" >&2
  sweep_fail=1
else
  echo "ok   [sweep: the whole real installer]: accepted and started (it stopped by itself, status $st)"
fi
run_cut "$ctl" garbage
if [ "$st" -ne 1 ] || [ "$out" != "$download_msg" ] || [ -n "$(called_list "$ctl")" ]; then
  echo "FAIL [sweep: the real installer followed by trailing garbage]: status $st, called:$(called_list "$ctl"), output: ${out//"$code"/<CODE>}" >&2
  sweep_fail=1
else
  echo "ok   [sweep: the real installer followed by trailing garbage]: refused, nothing executed"
fi

# The cuts. By default: every byte of the first and of the last 120 bytes
# (the shebang and start marker, the call and the end marker), and every 8th
# line boundary in between; BITACORA_TEST_FULL=1 takes every line boundary.
# Each must be refused: status 1, the message alone, no tool called.
plan=""
plan=$(LC_ALL=C awk -v full="${BITACORA_TEST_FULL:-0}" -v size="$size" '
  { o += length($0) + 1; if (full || NR % 8 == 0) print o }
  END {
    for (i = 0; i <= 120 && i < size; i++) print i
    for (i = size - 120; i < size; i++) if (i > 0) print i
  }' "$real_installer" | awk -v size="$size" '$1 < size && !seen[$1]++' | sort -rn)
[ "${BITACORA_TEST_SELFTEST:-}" != noplan ] || plan=""
cuts_planned=$(echo "$plan" | awk 'NF { n++ } END { print n + 0 }')

nproc=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)
workers=${BITACORA_TEST_JOBS:-$nproc}
[ "$workers" -le 8 ] || workers=8
[ "$workers" -ge 1 ] || workers=1
sweep_worker() { # $1 index; the rest: byte offsets
  local w=$1 dir="$work/w$1" o why count=0
  shift
  make_safe "$dir"
  for o in "$@"; do
    [ ! -e "$work/stop" ] || break
    run_cut "$dir" "$o"
    count=$((count + 1))
    why=""
    [ "$st" -eq 1 ] || why="$why status $st;"
    [ "$out" = "$download_msg" ] || why="$why output is not exactly the download message: '${out//"$code"/<CODE>}';"
    [ -z "$(called_list "$dir")" ] || why="$why called:$(called_list "$dir");"
    if [ -n "$why" ]; then
      echo "FAIL [sweep: cut at byte $o of $size]:$why" >>"$dir/failures"
      : >"$work/stop"
    fi
    if [ "$w" -eq 0 ] && [ "$count" -eq 1 ] && [ "${BITACORA_TEST_SELFTEST:-}" = kill ]; then
      kill -9 "$(sh -c 'echo $PPID')"
    fi
  done
  echo "$count" >"$dir/count"
}
executed=0
if [ "$cuts_planned" -eq 0 ]; then
  echo "FAIL [sweep plan]: no cuts planned" >&2
  sweep_fail=1
else
  declare -a lists counts_planned
  for ((i = 0; i < workers; i++)); do counts_planned[i]=0; done
  i=0
  for o in $plan; do
    lists[i % workers]="${lists[i % workers]:-} $o"
    counts_planned[i % workers]=$((counts_planned[i % workers] + 1))
    i=$((i + 1))
  done
  for ((i = 0; i < workers; i++)); do
    # shellcheck disable=SC2086 # the offsets are numbers separated by spaces
    sweep_worker "$i" ${lists[i]:-} &
    wpids[i]=$!
  done
  for ((i = 0; i < workers; i++)); do
    wstatus=0
    wait "${wpids[i]}" || wstatus=$?
    count=""
    [ ! -s "$work/w$i/count" ] || count=$(<"$work/w$i/count")
    if [ -s "$work/w$i/failures" ]; then
      cat "$work/w$i/failures" >&2
      sweep_fail=1
    fi
    [ "${counts_planned[i]}" -gt 0 ] || continue
    if [ -z "$count" ] || [ "$wstatus" -ne 0 ]; then
      echo "FAIL [sweep]: worker $i did not finish its ${counts_planned[i]} cuts (status $wstatus)" >&2
      sweep_fail=1
    fi
    executed=$((executed + ${count:-0}))
  done
  if [ ! -e "$work/stop" ] && [ "$executed" -ne "$cuts_planned" ]; then
    echo "FAIL [sweep]: executed $executed of $cuts_planned planned cuts" >&2
    sweep_fail=1
  fi
  if [ "$sweep_fail" -eq 0 ]; then
    echo "ok   [sweep]: $executed prefixes of the real installer ($workers workers): every one refused with the message alone, no tool called"
  fi
fi
[ "$sweep_fail" -eq 0 ] || fail=1
# The two controls count as planned and run.
echo "done [sweep]: $((executed + 2))/$((cuts_planned + 2)) cuts"
exit "$fail"
