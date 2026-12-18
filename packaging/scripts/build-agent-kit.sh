#!/usr/bin/env bash
# Builds the Linux amd64 agent kit that the hub image serves (ADR-0032).
#
# Output, in <out-dir>:
#   linux-amd64.tar.gz         the kit (layout below)
#   linux-amd64.tar.gz.sha256  its checksum, in sha256sum format
#   install.sh                 packaging/scripts/install.sh, unmodified
#
# Kit layout:
#   bin/bitacora-agent               CGO_ENABLED=1, journald compiled in (ADR-0020)
#   bin/bitacora-run                 CGO_ENABLED=0
#   bin/bitacora-smart               CGO_ENABLED=0
#   bin/bitacora-vpn                 CGO_ENABLED=0
#   bin/bitacora-dnf                 CGO_ENABLED=0
#   bin/bitacora-package-executor    CGO_ENABLED=0
#   systemd/*                        packaging/systemd/, unmodified
#   scripts/provision-user.sh        unmodified
#   COMMIT                           the source commit
#   SHA256SUMS                       sha256 of every other file in the kit
#
# The only binary that links against glibc is bitacora-agent: the oldest glibc
# it accepts is the glibc of the machine this script runs on. The hub image
# runs it on AlmaLinux 8 (glibc 2.28) and this script refuses to produce an
# agent that needs a newer one than MIN_GLIBC, the minimum install.sh checks.
#
# The same commit yields the same member list, member order, ownership and
# timestamps: names are sorted, mtimes fixed to the epoch, owners numeric 0,
# and gzip stores no name or time.
#
# Usage: build-agent-kit.sh <repo-root> <out-dir> <commit>
set -euo pipefail

# Keep in sync with MIN_GLIBC in install.sh; packaging/scripts tests compare
# them.
MIN_GLIBC=2.28

fail() { echo "build-agent-kit: $*" >&2; exit 1; }

[ $# -eq 3 ] || fail "usage: $0 <repo-root> <out-dir> <commit>"
root=$(cd "$1" && pwd)
mkdir -p "$2"
out=$(cd "$2" && pwd)
commit=$3
case "$commit" in
  unknown) ;;
  *) [[ "$commit" =~ ^[0-9a-f]{7,40}$ ]] || fail "commit must be a hex git revision or 'unknown', got '$commit'" ;;
esac

# CGO must use an amd64 compiler even when this script runs on another host.
# It is checked right after the arguments and before the other tools, so a
# native run on a non-amd64 machine gets this message rather than a later tool
# or gcc error. CC may include flags (as Go allows), such as a Clang --target
# flag. Only the CC environment variable is inspected, split on whitespace,
# with gcc as the fallback. Go also honours a CC stored with "go env -w", falls back to the
# default compiled into its toolchain, and accepts quoted words in CC; none of
# that is seen here, so pass a cross compiler through CC itself.
read -r -a compiler <<< "${CC:-gcc}"
[ "${#compiler[@]}" -gt 0 ] || fail "CC is set but names no compiler"
command -v "${compiler[0]}" >/dev/null 2>&1 || fail "C compiler ${compiler[0]} is required"
target=$("${compiler[@]}" -dumpmachine) || fail "cannot determine C compiler target; use an amd64 compiler and matching libsystemd"
case "$target" in
  x86_64*-linux*|amd64*-linux*) ;;
  *) fail "compiler must target linux/amd64 (got $target); use the Docker agentkit stage or set CC to an amd64 cross compiler with matching libsystemd and glibc 2.28" ;;
esac

for tool in go objdump tar gzip sha256sum; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is required"
done

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
kit="$work/kit"
mkdir -p "$kit/bin" "$kit/systemd" "$kit/scripts"

version="$commit"
[ "$commit" = unknown ] || version="${commit:0:12}"

cd "$root"
export GOOS=linux GOARCH=amd64 GOFLAGS=-buildvcs=false

echo "building bitacora-agent (CGO_ENABLED=1, journald)"
CGO_ENABLED=1 go build -trimpath -ldflags="-s -w -X main.agentVersion=$version" \
  -o "$kit/bin/bitacora-agent" ./cmd/bitacora-agent

# ADR-0020: without cgo and libsystemd the journald collector compiles to a
# stub that only reports this error. Such an agent must never be shipped.
if grep -qaF 'requires cgo and libsystemd' "$kit/bin/bitacora-agent"; then
  fail "bitacora-agent was built without journald (ADR-0020): the fallback string is present"
fi

needed=$(objdump -T "$kit/bin/bitacora-agent" | grep -o 'GLIBC_[0-9][0-9.]*' | sed 's/^GLIBC_//' | sort -uV | tail -n 1)
[ -n "$needed" ] || fail "could not read the glibc symbol versions of bitacora-agent"
if [ "$(printf '%s\n%s\n' "$needed" "$MIN_GLIBC" | sort -V | tail -n 1)" != "$MIN_GLIBC" ]; then
  fail "bitacora-agent needs glibc $needed, newer than the declared minimum $MIN_GLIBC: build it on an older base"
fi
echo "bitacora-agent needs glibc >= $needed (declared minimum $MIN_GLIBC)"

for b in bitacora-run bitacora-smart bitacora-vpn bitacora-dnf bitacora-package-executor; do
  echo "building $b (CGO_ENABLED=0)"
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$kit/bin/$b" "./cmd/$b"
done

# Unit files and provisioning script travel exactly as they are in the
# repository: they are the files CI checks with check-helper-units.sh and
# check-package-executor.sh, and install.sh carries no rewritten copy.
for f in packaging/systemd/*; do
  [ -f "$f" ] || continue
  install -m 0644 "$f" "$kit/systemd/"
done
install -m 0755 packaging/scripts/provision-user.sh "$kit/scripts/provision-user.sh"
for f in packaging/systemd/* packaging/scripts/provision-user.sh; do
  [ -f "$f" ] || continue
  cmp -s "$f" "$kit/${f#packaging/}" || fail "$f changed while it was copied into the kit"
done

printf '%s\n' "$commit" >"$kit/COMMIT"
chmod 0755 "$kit/bin/"*

(
  cd "$kit"
  find . -type f -printf '%P\n' | LC_ALL=C sort | while IFS= read -r f; do
    sha256sum -- "$f"
  done >"$work/SHA256SUMS"
  mv "$work/SHA256SUMS" SHA256SUMS
)

members=$(cd "$kit" && find . -mindepth 1 -maxdepth 1 -printf '%P\n' | LC_ALL=C sort)
# shellcheck disable=SC2086 # members are fixed names without spaces
tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner \
  --format=gnu -C "$kit" -cf - $members | gzip -n -9 >"$out/linux-amd64.tar.gz"
(cd "$out" && sha256sum linux-amd64.tar.gz >linux-amd64.tar.gz.sha256)
install -m 0644 "$root/packaging/scripts/install.sh" "$out/install.sh"

echo "agent kit for commit $commit:"
tar -tzvf "$out/linux-amd64.tar.gz"
cat "$out/linux-amd64.tar.gz.sha256"
