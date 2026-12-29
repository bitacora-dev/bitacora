#!/usr/bin/env bash
# Checks that the install command the panel renders never puts the one-time
# enrollment code in the command line of any process, and that the code still
# reaches the installer.
#
#   BITACORA_TEST_COMMAND=... BITACORA_TEST_CODE=... check-install-command-argv.sh
#
# BITACORA_TEST_COMMAND is the exact text the panel shows (it holds the code);
# the web test generates it and calls this script. Both values travel in the
# environment, not as arguments, so this script's own command line does not
# hold the code. It needs no root and no systemd and runs
# on Linux and macOS: `curl` and `sudo` are stubs on PATH, and the "installer"
# the curl stub serves is a stand-in that records what it received.
#
# What is observed, while every process of the pipeline is alive:
#   - the argv of the stubs (what sudo and curl were asked to run);
#   - a snapshot of every process's command line (`ps`), taken by the stubs
#     and by the stand-in installer;
#   - on Linux, /proc/*/cmdline of every process, which is what `ps` reads.
# Any occurrence of CODE in those fails the check. The sudo stub also resets
# the environment (env -i), like a default sudoers with env_reset, to show the
# code does not depend on what sudo preserves.
#
# printf, env and echo are also stubs that log their argv and then run the
# real tool. The command's printf must be the shell builtin: a builtin never
# reaches PATH, so these stubs are only called if the command (or a wrapper
# such as `command printf` or `env printf`) starts an external process. That
# is caught deterministically, without racing a `ps` snapshot.
#
# The checker itself starts no external process with the code in its arguments
# (it compares with shell patterns, not grep or sed).
#
# The command is run from a file, not with `bash -c`, as a pasted command is
# not an argument of the shell either.

set -Eeuo pipefail

command_text=${BITACORA_TEST_COMMAND:-}
code=${BITACORA_TEST_CODE:-}
[ -n "$command_text" ] && [ -n "$code" ] || { echo "set BITACORA_TEST_COMMAND and BITACORA_TEST_CODE" >&2; exit 2; }
unset BITACORA_TEST_COMMAND BITACORA_TEST_CODE

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/out"
real_env=$(command -v env)

# snapshot appends every visible command line to the file given as $1.
# shellcheck disable=SC2016 # the text is written into the stubs, where it expands
snapshot_def='
snapshot() {
  ps -ax -o args= >>"$1" 2>/dev/null || true
  if [ -d /proc/self ]; then
    for f in /proc/[0-9]*/cmdline; do tr "\0" " " <"$f" 2>/dev/null; echo; done >>"$1" 2>/dev/null || true
  fi
}
'

cat >"$work/bin/curl" <<STUB
#!/usr/bin/env bash
$snapshot_def
printf '%s\n' "\$*" >>"$work/out/argv"
snapshot "$work/out/procs"
cat "$work/installer.sh"
STUB

cat >"$work/bin/sudo" <<STUB
#!/usr/bin/env bash
printf '%s\n' "\$*" >>"$work/out/argv"
# env_reset: nothing from the caller's environment survives except PATH.
exec "$real_env" -i PATH="$PATH" "\$@"
STUB

# The stand-in for install.sh: records what the real one would act on. Like
# the real one, it starts with the shebang and the start marker and ends with
# the end marker (the command's guard runs nothing else), it is a function
# called on its own line, and it reads and unsets BITACORA_ENROLL_CODE.
cat >"$work/installer.sh" <<STUB
#!/usr/bin/env bash
# bitacora-installer:begin
fake_installer() {
  $snapshot_def
  printf '%s\n' "\$*" >"$work/out/installer-args"
  printf '%s' "\${BITACORA_ENROLL_CODE:-}" >"$work/out/received"
  unset BITACORA_ENROLL_CODE
  snapshot "$work/out/procs"
}
fake_installer "\$@"
# bitacora-installer:end
STUB
for tool in printf env echo; do
  real=$(command -v "$tool")
  [ -x "$real" ] || continue
  # Resolved before PATH changes. A real executable, not the builtin.
  cat >"$work/bin/$tool" <<STUB
#!/usr/bin/env bash
printf '%s\\n' "$tool \$*" >>"$work/out/argv"
exec "$real" "\$@"
STUB
  chmod +x "$work/bin/$tool"
done
chmod +x "$work/bin/curl" "$work/bin/sudo"

run() { # name command
  rm -f "$work/out"/*
  printf '%s\n' "$2" >"$work/cmd.sh"
  PATH="$work/bin:$PATH" bash "$work/cmd.sh"
  [ -f "$work/out/received" ] || { echo "FAIL [$1]: the installer never ran" >&2; return 1; }
  local leaked=0 f content line shown
  for f in argv procs installer-args; do
    [ -f "$work/out/$f" ] || continue
    content=$(<"$work/out/$f")
    if [[ "$content" == *"$code"* ]]; then
      echo "FAIL [$1]: the code appears in the command line recorded in '$f':" >&2
      shown=0
      while IFS= read -r line && [ "$shown" -lt 3 ]; do
        if [[ "$line" == *"$code"* ]]; then
          echo "${line//"$code"/<CODE>}" >&2
          shown=$((shown + 1))
        fi
      done <<<"$content"
      leaked=1
    fi
  done
  [ "$(cat "$work/out/received")" = "$code" ] || { echo "FAIL [$1]: the installer did not receive the code" >&2; return 1; }
  [ "$leaked" -eq 0 ] || return 1
  echo "ok   [$1]: code reached the installer; absent from every recorded command line ($(wc -l <"$work/out/procs" | tr -d ' ') process lines checked)"
}

# An absolute path cannot be intercepted by a PATH stub, and a wrapper
# (`command`, `env`, `exec`, `builtin`) changes what starts, so the text must
# keep the shape that makes the printf that carries the code the bare shell
# builtin: it starts with exactly `{ printf 'export BITACORA_ENROLL_CODE=%s\n' `
# followed by the code, and the code appears nowhere else in the text. (The
# rest of the command is not searched for wrapper names: the guard bash reads
# contains `/usr/bin/env bash` as text it compares with, and the stubs above
# catch any external printf, env or echo at run time.)
prefix="{ printf 'export BITACORA_ENROLL_CODE=%s\\n' "
case "$command_text" in
  "$prefix"*) ;;
  *) echo "FAIL: the command must start with \"$prefix\" (the bare printf builtin, then the code)" >&2; exit 1 ;;
esac
after_prefix=${command_text#"$prefix"}
case "$after_prefix" in
  "$code;"* | "'$code';"*) ;;
  *) echo "FAIL: the code must be the only argument of the first printf" >&2; exit 1 ;;
esac
after_code=${after_prefix#*"$code"}
case "$after_code" in
  *"$code"*) echo "FAIL: the code appears more than once in the command" >&2; exit 1 ;;
esac

status=0
run "as shown, through sudo" "$command_text" || status=1
# As root without sudo the operator drops "sudo " from the pipeline.
if [[ "$command_text" == *"| sudo bash"* ]]; then
  run "as root, without sudo" "${command_text/| sudo bash/| bash}" || status=1
fi
exit "$status"
