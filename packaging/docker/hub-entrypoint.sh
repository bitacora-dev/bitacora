#!/bin/sh
# Entrypoint of the bitacora-hub container image.
#
# The hub runs as an unprivileged account (uid/gid 10001, "bitacora"). Volumes
# created by older images are owned by root, so when the container starts as
# root this script first hands the two data directories to that account and
# then drops privileges irreversibly with su-exec before exec'ing the hub.
# When the container already starts unprivileged (--user, Kubernetes
# runAsUser, rootless runtimes) nothing is changed: the hub's own start-up
# check reports a volume it cannot use.
#
# POSIX sh only: the image's shell is busybox ash.
set -eu

# Fixed numeric identity. It is baked into the image (Dockerfile) and into
# operators' bind mounts, so it must never change between releases.
DATA_UID=10001
DATA_GID=10001
# The two VOLUMEs of the image. Directories configured elsewhere through
# BITACORA_LOCAL_AUTH_PATH are deliberately not touched: chowning a path taken
# from the environment is not safe.
DATA_DIRS="/var/lib/bitacora /etc/bitacora"

log() {
	printf 'bitacora-entrypoint: %s\n' "$*" >&2
}

# needs_fix prints nothing and succeeds when some entry below $1 is not owned
# by DATA_UID:DATA_GID. It is a read-only walk (stat only, stops at the first
# mismatch) and never crosses into another filesystem, so a large metrics tree
# costs a scan, not a rewrite, on every start. Looking at every entry, not just
# the top level, is what makes an interrupted migration (or a rollback to the
# old image, which creates root-owned files in a tree that is already owned by
# the hub account) get finished on the next start.
needs_fix() {
	mismatch=$(find "$1" -xdev \( ! -user "$DATA_UID" -o ! -group "$DATA_GID" \) -print 2>/dev/null | head -n 1)
	[ -n "$mismatch" ]
}

# fix_dir never follows symlinks out of the volume: find does not descend
# into symlinked directories, and chown -h changes the link itself, not its
# target. -xdev keeps it on the volume's own filesystem.
fix_dir() {
	dir=$1
	if [ -L "$dir" ]; then
		log "skipping $dir: it is a symbolic link"
		return 0
	fi
	if [ ! -d "$dir" ]; then
		return 0
	fi
	if ! needs_fix "$dir"; then
		return 0
	fi
	log "giving $dir to uid $DATA_UID gid $DATA_GID (one-time migration of a volume created by an older image)"
	find "$dir" -xdev \( ! -user "$DATA_UID" -o ! -group "$DATA_GID" \) \
		-exec chown -h "$DATA_UID:$DATA_GID" {} + 2>/dev/null || true
	if needs_fix "$dir"; then
		reason=$(chown -h "$DATA_UID:$DATA_GID" "$dir" 2>&1 || true)
		log "WARNING: could not change the ownership of everything in $dir${reason:+ ($reason)}."
		log "WARNING: the volume is probably mounted read-only, on a filesystem that refuses chown, or the container lacks the CHOWN capability. Continuing: the hub checks access itself and stops with an explicit error if it cannot use the volume. To fix it, run once on the host: chown -R $DATA_UID:$DATA_GID <the volume's path>"
	else
		log "ownership of $dir migrated"
	fi
}

main() {
	if [ "$#" -eq 0 ]; then
		log "usage: $0 <command> [args...] (the image passes the hub command line)"
		exit 2
	fi
	if [ "$(id -u)" != "0" ]; then
		# Already unprivileged: not our business to change anything.
		exec "$@"
	fi

	if ! command -v su-exec >/dev/null 2>&1; then
		log "su-exec is missing from the image; refusing to run the hub as root"
		exit 1
	fi
	# Prove the drop works before touching anything: exec would replace this
	# shell and leave no chance to explain a failure. The probe fails when the
	# container lacks CAP_SETUID or CAP_SETGID (for example cap_drop: ALL).
	# Nothing here ever falls back to running the hub as root.
	if ! su-exec "$DATA_UID:$DATA_GID" true >/dev/null 2>&1; then
		log "ERROR: cannot drop privileges to $DATA_UID:$DATA_GID. A container that starts as root needs the capabilities CHOWN, SETUID and SETGID (do not use cap_drop: ALL without adding them back)."
		log "ERROR: alternatively start the container as the unprivileged user (--user $DATA_UID:$DATA_GID, Kubernetes runAsUser: $DATA_UID) on volumes already owned by it. The hub is never run as root."
		exit 1
	fi

	for dir in $DATA_DIRS; do
		fix_dir "$dir"
	done
	exec su-exec "$DATA_UID:$DATA_GID" "$@"
}

main "$@"
