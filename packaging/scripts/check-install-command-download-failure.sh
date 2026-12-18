#!/usr/bin/env bash
# Checks what the install command the panel renders does when the installer
# does not arrive whole: it must print a clear message on stderr, exit
# non-zero and never run the installer. That covers curl failing, an empty or
# foreign HTTP 200 body, and a download cut half way.
#
#   BITACORA_TEST_COMMAND=... BITACORA_TEST_CODE=... check-install-command-download-failure.sh
#
# BITACORA_TEST_COMMAND is the exact text the panel shows (it holds the code).
# BITACORA_TEST_SHELLS (default "bash dash zsh") lists the shells the pasted
# command is run in; a shell that is not installed is skipped and said so.
# BITACORA_TEST_INSTALLER (default: install.sh next to this script) is the
# installer used by the sweep; the tests point it at mutated copies to show the
# sweep catches them.
#
# Parts, each run by a child process in parallel with its own temporary files:
# one per shell, and one for the marker check and the sweep. Narrowing, for
# tests and for a human: BITACORA_TEST_ONLY (scenario names, substrings,
# separated by @), BITACORA_TEST_MARKER=0, BITACORA_TEST_SWEEP=0,
# BITACORA_TEST_JOBS (sweep workers, at most 8), BITACORA_TEST_FULL=1 (every
# line boundary of the installer in the sweep, not the default sample).
#
# Nothing passes by not running: every child ends with "done [label]: ran/planned"
# and the coordinator requires ran == planned > 0 (0/0 only for a shell that is
# not installed), the child's exit status, and one such line per expected
# label; the sweep also needs a floor of cuts in each class (before the
# function, in its body, in the last 80 bytes). BITACORA_TEST_ONLY naming no
# scenario fails. BITACORA_TEST_SELFTEST (kill, error, silent, noplan) is for
# the tests: it makes sweep worker 0 die, or the plan empty.
#
# Needs no root and no systemd. Part 1 runs the command with `curl` and `sudo`
# stubs on PATH and a stand-in installer shaped like install.sh (one function,
# called on the last line, whose first statement sets
# BITACORA_INSTALL_STARTED). Part 2 pipes prefixes of the REAL installer into
# bash with a PATH that holds only stubs that record a call and fail, so even
# a mistake cannot touch the machine.
#
# The exit status of the pasted line is the one of its last pipeline element,
# `sudo bash`, in every POSIX shell (none of them has pipefail on by default).

set -Eeuo pipefail

command_text=${BITACORA_TEST_COMMAND:-}
code=${BITACORA_TEST_CODE:-}
[ -n "$command_text" ] && [ -n "$code" ] || { echo "set BITACORA_TEST_COMMAND and BITACORA_TEST_CODE" >&2; exit 2; }

# The coordinator runs the parts as independent children in parallel, each with
# its own temporary directory, stubs and records: one child per shell, and one
# for the marker check and the sweep of the real installer.
if [ -z "${BITACORA_TEST_CHILD:-}" ]; then
  coord=$(mktemp -d)
  trap 'rm -rf "$coord"' EXIT
  n=0
  for sh in ${BITACORA_TEST_SHELLS-"bash dash zsh"}; do
    BITACORA_TEST_CHILD=1 BITACORA_TEST_SHELLS=$sh BITACORA_TEST_SWEEP=0 BITACORA_TEST_MARKER=0 \
      BITACORA_TEST_COMMAND=$command_text BITACORA_TEST_CODE=$code \
      bash "${BASH_SOURCE[0]}" >"$coord/$n.out" 2>"$coord/$n.err" </dev/null &
    pids[n]=$!
    labels[n]=$sh
    n=$((n + 1))
  done
  if [ "${BITACORA_TEST_SWEEP:-1}" = 1 ] || [ "${BITACORA_TEST_MARKER:-1}" = 1 ]; then
    BITACORA_TEST_CHILD=1 BITACORA_TEST_SHELLS='' \
      BITACORA_TEST_COMMAND=$command_text BITACORA_TEST_CODE=$code \
      bash "${BASH_SOURCE[0]}" >"$coord/$n.out" 2>"$coord/$n.err" </dev/null &
    pids[n]=$!
    labels[n]="marker"
    [ "${BITACORA_TEST_SWEEP:-1}" != 1 ] || labels[n]="marker sweep"
    n=$((n + 1))
  fi
  [ "$n" -gt 0 ] || { echo "FAIL: nothing was run (no shell and neither the marker nor the sweep selected)" >&2; exit 1; }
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
    for label in ${labels[j]}; do
      require_done "$coord/$j.out" "$label" || coord_fail=1
    done
  done
  exit "$coord_fail"
fi
unset BITACORA_TEST_COMMAND BITACORA_TEST_CODE
only=${BITACORA_TEST_ONLY-}   # scenario names (substrings) separated by @; empty: all
shells=${BITACORA_TEST_SHELLS-"bash dash zsh"}
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
real_installer=${BITACORA_TEST_INSTALLER:-$here/install.sh}
real_bash=$(command -v bash)

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/out"

# $work is double-quoted into the stubs, so they know where to write.
cat >"$work/bin/curl" <<STUB
#!/usr/bin/env bash
cat "$work/payload"
exit "\$(cat "$work/curl-status")"
STUB
cat >"$work/bin/sudo" <<STUB
#!/usr/bin/env bash
# env_reset: nothing from the caller's environment survives except PATH.
exec "$(command -v env)" -i PATH="$PATH" "\$@"
STUB
chmod +x "$work/bin/curl" "$work/bin/sudo"

# The stand-in follows install.sh: first statement marks the start, then
# set -Eeuo pipefail (which stays on after the function returns), and its own
# failures are exit calls with their own message.
cat >"$work/installer.sh" <<STUB
fake_installer() {
  BITACORA_INSTALL_STARTED=1
  set -Eeuo pipefail
  [ "\$#" -gt 0 ] || { echo "error: --hub is required" >&2; exit 1; }
  [ ! -e "$work/ret" ] || { set +e; return 4; }
  [ ! -e "$work/fail" ] || { echo "error: the installer failed on its own" >&2; exit 3; }
  printf 'ran\n' >"$work/out/ran"
  printf '%s' "\${BITACORA_ENROLL_CODE:-}" >"$work/out/received"
  unset BITACORA_ENROLL_CODE
}
fake_installer "\$@"
STUB

installer=$(<"$work/installer.sh")
total=${#installer}
nl1=$(printf '%s' "${installer%%$'\n'*}" | wc -c | tr -d ' ')
rest=${installer#*$'\n'}
nl2=$((nl1 + 1 + $(printf '%s' "${rest%%$'\n'*}" | wc -c | tr -d ' ')))
last_line=${installer##*$'\n'}
before_call=$((total - ${#last_line}))
html='<!DOCTYPE html><html><body><h1>Sign in to the network</h1></body></html>'

# name|curl status|payload (byte count of the stand-in, or "html")|expectation
#   msg:    status 1, the download message on stderr
#   syntax: status non-zero from bash's own syntax error, something on stderr
#   hubreq: the installer started with no arguments and stopped by itself:
#           status 1, its own message, no download message
#   own:    a whole download whose installer fails by itself: its own status 3
#           and message, no download message on top
scenarios=(
  "curl fails, no output|22|0|msg"
  "HTTP 200 with an empty body|0|0|msg"
  "HTTP 200 with an HTML page from a proxy|0|html|syntax"
  "cut inside the function, after its first line|18|$((nl1 + 1))|syntax"
  "cut inside the function, mid line|18|$((nl2 - 10))|syntax"
  "cut right before the final call line|18|$before_call|msg"
  "cut right before the final call line, curl exit 0|0|$before_call|msg"
  "cut mid-name of the final call|18|$((before_call + 5))|msg"
  "cut right after the name of the final call|18|$((before_call + 14))|hubreq"
  "cut inside the quote of the final call|18|$((before_call + 17))|syntax"
  "complete download, installer fails by itself|0|$total|own"
  "complete download, installer returns non-zero without exit|0|$total|ret"
)

download_msg='could not download the installer; nothing was installed'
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
      for scenario in "${scenarios[@]}"; do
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
  for scenario in "${scenarios[@]}"; do
    IFS='|' read -r name _ <<<"$scenario"
    ! selected "$name" || planned=$((planned + 1))
  done
  [ -n "$only" ] || planned=$((planned + 2))
  for scenario in "${scenarios[@]}"; do
    IFS='|' read -r name curl_status bytes expect <<<"$scenario"
    selected "$name" || continue
    rm -f "$work/out"/* "$work/fail" "$work/ret"
    if [ "$bytes" = html ]; then printf '%s\n' "$html" >"$work/payload"; else printf '%s' "${installer:0:bytes}" >"$work/payload"; fi
    printf '%s' "$curl_status" >"$work/curl-status"
    [ "$expect" != own ] || : >"$work/fail"
    [ "$expect" != ret ] || : >"$work/ret"
    run_command "$sh"
    err=$(<"$work/stderr")
    problems=""
    case "$expect" in
      msg) [ "$status" -eq 1 ] || problems="$problems status $status, want 1;"
           [[ "$err" == *"$download_msg"* ]] || problems="$problems no download message on stderr;" ;;
      syntax) [ "$status" -ne 0 ] || problems="$problems exit status 0;"
              [ -n "$err" ] || problems="$problems nothing at all on stderr;" ;;
      hubreq) [ "$status" -eq 1 ] || problems="$problems status $status, want 1;"
              [[ "$err" == *"--hub is required"* ]] || problems="$problems no installer message;"
              [[ "$err" != *"$download_msg"* ]] || problems="$problems download message on top;" ;;
      own) [ "$status" -eq 3 ] || problems="$problems status $status, want 3;"
           [[ "$err" == *"failed on its own"* ]] || problems="$problems no installer message;"
           [[ "$err" != *"$download_msg"* ]] || problems="$problems download message on top;" ;;
      ret) [ "$status" -eq 4 ] || problems="$problems status $status, want 4;"
           [[ "$err" != *"$download_msg"* ]] || problems="$problems download message on top;" ;;
    esac
    if [ "$expect" != own ] && [ "$expect" != hubreq ] || [ "$expect" = hubreq ]; then
      [ ! -e "$work/out/ran" ] || problems="$problems the installer body ran;"
    fi
    [ ! -s "$work/stdout" ] || problems="$problems output on stdout;"
    [[ "$err" != *"$code"* ]] || problems="$problems the code is on stderr;"
    if [ -n "$problems" ]; then
      echo "FAIL [$sh: $name]: status $status,$problems" >&2
      fail=1
    else
      echo "ok   [$sh: $name]: exit $status"
    fi
    ran=$((ran + 1))
  done
  if [ -n "$only" ]; then
    echo "done [$sh]: $ran/$planned checks"
    continue
  fi
  # Controls: a whole download, with and without the final newline, is not
  # affected: the installer runs with the code and the line ends 0 silently.
  for variant in "no final newline" "final newline"; do
    rm -f "$work/out"/* "$work/fail" "$work/ret"
    if [ "$variant" = "final newline" ]; then printf '%s\n' "$installer" >"$work/payload"; else printf '%s' "$installer" >"$work/payload"; fi
    printf 0 >"$work/curl-status"
    run_command "$sh"
    if [ "$status" -eq 0 ] && [ -e "$work/out/ran" ] && [ "$(cat "$work/out/received" 2>/dev/null)" = "$code" ] && [ ! -s "$work/stderr" ]; then
      echo "ok   [$sh: download succeeds, $variant]: installer ran with the code, exit 0, nothing on stderr"
    else
      echo "FAIL [$sh: download succeeds, $variant]: status $status, ran=$([ -e "$work/out/ran" ] && echo yes || echo no)" >&2
      fail=1
    fi
    ran=$((ran + 1))
  done
  echo "done [$sh]: $ran/$planned checks"
done

# ---- Part 2: prefixes of the real installer, plus the real tail -------------
[ "${BITACORA_TEST_SWEEP:-1}" = 1 ] || [ "${BITACORA_TEST_MARKER:-1}" = 1 ] || exit "$fail"
# The tail is whatever the command appends after the installer: the text of
# its second printf, taken from the command itself.
sweep_tail_fmt=${command_text#*"printf '\\n"}
if [ "$sweep_tail_fmt" = "$command_text" ]; then
  echo "FAIL [sweep]: no tail printf found in the command" >&2
  exit 1
fi
sweep_tail_fmt="\\n${sweep_tail_fmt%%\'*}"
# shellcheck disable=SC2059 # the format is the command's own constant text
sweep_tail=$(printf "$sweep_tail_fmt"; echo x)
sweep_tail=${sweep_tail%x}

safe="$work/safe"
mkdir "$safe" "$work/called"
for t in sudo systemctl curl useradd groupadd usermod install id uname mkdir rm cp mv chmod chown touch tar sha256sum sed awk grep getent ldd mktemp date cat head tail tr sort wc; do
  printf '#!/bin/sh\n: >>"%s/called/%s"\nexit 99\n' "$work" "$t" >"$safe/$t"
  chmod +x "$safe/$t"
done

size=$(wc -c <"$real_installer" | tr -d ' ')
final_line=$(tail -n 1 "$real_installer")
case "$final_line" in
  'bitacora_install_main "$@"') ;;
  *) echo "FAIL [sweep]: the last line of the installer must be the call 'bitacora_install_main \"\$@\"'" >&2; exit 1 ;;
esac
last_start=$((size - ${#final_line} - 1))
# Up to and including the opening quote and `$` of "$@": no cut includes the
# whole call, so the installer body is reachable only by the cut right after
# the function's name, which has no arguments and stops at --hub.
max=$((last_start + ${#final_line} - 2))
do_sweep=${BITACORA_TEST_SWEEP:-1}
# The plan: lines "CLASS OFFSET", CLASS being P (line boundary before the
# function), B (the function body: sampled by default), A (after the function,
# before the final call) or T (the last 80 bytes of the file, up to the cut
# inside the final call). Each offset appears once.
plan=""
if [ "$do_sweep" = 1 ]; then
  plan=$(LC_ALL=C awk -v full="${BITACORA_TEST_FULL:-0}" -v size="$size" -v max="$max" '
    /^bitacora_install_main\(\) \{/ { start = NR }
    /^\}/ { end = NR }
    { o += length($0) + 1; off[NR] = o }
    END {
      tail0 = size - 80
      for (n = 1; n <= NR; n++) {
        if (off[n] > max || seen[off[n]]) continue
        if (off[n] >= tail0) c = "T"
        else if (!start || n < start) c = "P"
        else if (n < end) c = "B"
        else c = "A"
        if (c == "B" && !full && (n - start) % 16 != 0 && n - start > 3 && end - n > 3) continue
        seen[off[n]] = 1; print c, off[n]
      }
      for (o = tail0; o <= max; o++) if (o > 0 && !seen[o]) { seen[o] = 1; print "T", o }
    }' "$real_installer")
  [ "${BITACORA_TEST_SELFTEST:-}" != noplan ] || plan=""
fi
offsets=$(echo "$plan" | awk 'NF { print $2 }' | sort -rn)
cuts_planned=$(echo "$offsets" | awk 'NF { n++ } END { print n + 0 }')
LC_ALL=C IFS= read -r -d '' installer_bytes <"$real_installer" || true

# The name the tail reads is taken from the command, so the command and the
# installer cannot drift apart. Two checks on the real installer:
#  - static: the assignment is the first statement of bitacora_install_main
#    (before set -Eeuo pipefail and anything that can fail or exit);
#  - behavioural: the function head runs with no arguments (it stops at
#    --hub, through die, which exits) with an EXIT trap that prints the
#    variable, which must be 1 by then. Without it every successful install
#    would end with the download message.
# shellcheck disable=SC2016 # a literal text, not an expansion
marker_tail=${command_text#*'"${'}
marker=${marker_tail%%-\}*}
if [ "$marker_tail" = "$command_text" ] || [ -z "$marker" ]; then
  echo "FAIL [marker]: the command does not read an installer marker" >&2
  exit 1
fi
first_statement=$(awk '/^bitacora_install_main\(\) \{/ { f = 1; next } f && /^[[:space:]]*(#|$)/ { next } f { print; exit }' "$real_installer")
if [ "$first_statement" != "  $marker=1" ]; then
  echo "FAIL [marker, static]: the first statement of bitacora_install_main must be '$marker=1', it is '${first_statement# }'" >&2
  fail=1
fi
{
  probe_tail=$(cat <<PROBE
trap 'printf "STARTED=%s\n" "\${$marker-unset}"' EXIT
bitacora_install_main
PROBE
)
  rm -f "$work/called"/*
  out=$({ LC_ALL=C; printf '%s\n' "${installer_bytes:0:last_start}"; printf '%s\n' "$probe_tail"; } |
    PATH="$safe" HOME="$work" "$real_bash" -s -- --hub https://hub.example --require-code 2>&1) || true
  if [[ "$out" == *"STARTED=1"* ]]; then
    echo "ok   [marker]: $marker is 1 when bitacora_install_main stops at --hub"
  else
    echo "FAIL [marker, behaviour]: $marker is not set to 1 when bitacora_install_main starts (got: ${out##*$'\n'})" >&2
    fail=1
  fi
}

echo "done [marker]: 1/1 checks"

# Which cuts. By default: every line boundary outside the function body (the
# header and everything after the function), every byte of the last 80 bytes of
# the file (the final call, where the tail meets the call), and a sample inside
# the body: its first and last three lines and every 16th line. A cut strictly
# inside the body leaves `bitacora_install_main() {` unclosed (inside a
# heredoc, a quote or a case too, as all of them are inside the braces), so
# bash stops with a syntax error at the end of its input and the function is
# never defined or called; all those cuts are equivalent, and the sample
# checks that claim on real prefixes. BITACORA_TEST_FULL=1 takes every line
# boundary. Cuts outside the body are never sampled: that is where a mutation
# that adds a top-level side effect or calls the function early shows.
#
# The sweep passes only if it executed exactly the cuts it planned, and the
# plan has a floor in each class, so a bug in the plan or a worker that dies
# cannot turn into an empty "ok".
nproc=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)
workers=${BITACORA_TEST_JOBS:-$nproc}
[ "$workers" -le 8 ] || workers=8
[ "$workers" -ge 1 ] || workers=1
# Each worker has its own safe PATH, record of stub calls and HOME, so nothing
# is shared. The cuts go round-robin from the end of the file backwards: the
# region around the final call, where an early call or a missing guard shows
# first, is tried first, and a failure makes the workers stop.
# BITACORA_TEST_SELFTEST (kill, error, silent, noplan) makes worker 0 die or the
# plan empty, to show the aggregation notices; only the tests use it.
sweep_worker() { # $1 index; the rest: byte offsets
  local w=$1 dir="$work/w$1" o t out st why
  shift
  mkdir -p "$dir/safe" "$dir/called"
  for t in sudo systemctl curl useradd groupadd usermod install id uname mkdir rm cp mv chmod chown touch tar sha256sum sed awk grep getent ldd mktemp date cat head tail tr sort wc; do
    printf '#!/bin/sh\n: >>"%s/called/%s"\nexit 99\n' "$dir" "$t" >"$dir/safe/$t"
    chmod +x "$dir/safe/$t"
  done
  local count=0
  for o in "$@"; do
    [ ! -e "$work/stop" ] || break
    rm -f "$dir/called"/*
    st=0
    out=$({ printf 'export BITACORA_ENROLL_CODE=%s\n' "$code"; LC_ALL=C; printf '%s' "${installer_bytes:0:o}"; printf '%s' "$sweep_tail"; } |
      PATH="$dir/safe" HOME="$dir" "$real_bash" -s -- --hub https://hub.example --require-code 2>&1) || st=$?
    count=$((count + 1))
    why=""
    [ "$st" -ne 0 ] || why="$why exit 0;"
    [[ "$out" != *"==>"* ]] || why="$why installer progress output;"
    [[ "$out" != *"$code"* ]] || why="$why the code in the output;"
    set -- "$dir/called"/*
    if [ -e "$1" ]; then why="$why called: $(basename "$1");"; fi
    if [ -n "$why" ]; then
      echo "FAIL [sweep: cut at byte $o of $size]:$why" >>"$dir/failures"
      : >"$work/stop"
    fi
    if [ "$w" -eq 0 ] && [ "$count" -eq 1 ]; then
      case "${BITACORA_TEST_SELFTEST:-}" in
        kill) kill -9 "$(sh -c 'echo $PPID')" ;;
        error) exit 7 ;;
        silent) exit 0 ;;
      esac
    fi
  done
  echo "$count" >"$dir/count"
}
if [ "$do_sweep" = 1 ]; then
  count_class() { echo "$plan" | awk -v c="$1" '$1 == c { n++ } END { print n + 0 }'; }
  cls_p=$(count_class P); cls_b=$(count_class B); cls_a=$(count_class A); cls_t=$(count_class T)
  min_tail=$((max - (size - 80) + 1))
  floor_bad=""
  [ "$cuts_planned" -gt 0 ] || floor_bad="$floor_bad no cuts planned;"
  [ "$cls_p" -ge 1 ] || floor_bad="$floor_bad no cut outside the body before the function;"
  [ "$cls_b" -ge 4 ] || floor_bad="$floor_bad fewer than 4 cuts inside the body ($cls_b);"
  [ "$cls_t" -ge "$min_tail" ] || floor_bad="$floor_bad fewer than $min_tail cuts in the last 80 bytes ($cls_t);"
  if [ -n "$floor_bad" ]; then
    echo "FAIL [sweep plan]:$floor_bad (plan: $cls_p before, $cls_b in the body, $cls_a after, $cls_t in the last 80 bytes)" >&2
    fail=1
    executed=0
    cuts_planned=0
  else
    declare -a lists
    declare -a counts_planned
    for ((i = 0; i < workers; i++)); do counts_planned[i]=0; done
    i=0
    for o in $offsets; do
      lists[i % workers]="${lists[i % workers]:-} $o"
      counts_planned[i % workers]=$((counts_planned[i % workers] + 1))
      i=$((i + 1))
    done
    for ((i = 0; i < workers; i++)); do
      # shellcheck disable=SC2086 # the offsets are numbers separated by spaces
      sweep_worker "$i" ${lists[i]:-} &
      wpids[i]=$!
    done
    executed=0
    sweep_bad=0
    for ((i = 0; i < workers; i++)); do
      wstatus=0
      wait "${wpids[i]}" || wstatus=$?
      count=""
      [ ! -s "$work/w$i/count" ] || count=$(<"$work/w$i/count")
      if [ -s "$work/w$i/failures" ]; then
        cat "$work/w$i/failures" >&2
        fail=1
        sweep_bad=1
      fi
      [ "${counts_planned[i]}" -gt 0 ] || continue
      if [ "$wstatus" -ne 0 ] && [ ! -s "$work/w$i/failures" ]; then
        echo "FAIL [sweep]: worker $i ended with status $wstatus before finishing its ${counts_planned[i]} cuts" >&2
        fail=1
      elif [ -z "$count" ] && [ ! -s "$work/w$i/failures" ]; then
        echo "FAIL [sweep]: worker $i did not finish: no result for its ${counts_planned[i]} cuts" >&2
        fail=1
        sweep_bad=1
      fi
      executed=$((executed + ${count:-0}))
    done
    if [ ! -e "$work/stop" ] && [ "$executed" -ne "$cuts_planned" ]; then
      echo "FAIL [sweep]: executed $executed of $cuts_planned planned cuts" >&2
      fail=1
      sweep_bad=1
    fi
    if [ "$sweep_bad" -eq 0 ]; then
      echo "ok   [sweep]: $executed prefixes of the real installer plus the tail ($workers workers; $cls_p before the function, $cls_b in the body, $cls_a after it, $cls_t in the last 80 bytes): never exit 0, no progress output, no tool called"
    fi
  fi
  echo "done [sweep]: $executed/$cuts_planned cuts"
fi
exit "$fail"
