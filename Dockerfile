# check=skip=FromPlatformFlagConstDisallowed
# bitacora-hub container image (ADR-0002). The web UI is embedded into the
# binary via go:embed (internal/webui/dist/, already built and committed),
# so this is a plain Go build — no separate frontend build stage needed.
#
# The image also carries the Linux amd64 agent kit the hub serves on
# /v1/agent/* (ADR-0032), built in the agentkit stage from the same commit.

# Only the Go distribution is taken from this image: the official toolchain is
# statically linked and runs on the older glibc base of the agentkit stage.
# Base images are pinned by digest; the tag is kept for readability and
# Dependabot rewrites both together.
# This stage and agentkit are pinned to linux/amd64: the kit is amd64-only and
# its agent is built with cgo by the stage's native gcc, which cannot target
# amd64 from another architecture. On a non-amd64 builder these two stages run
# under amd64 emulation (binfmt/QEMU, see packaging/README.md); the hub binary
# and final stages stay native. The constant platform is intentional, hence
# the FromPlatformFlagConstDisallowed skip on the first line.
FROM --platform=linux/amd64 golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS gotoolchain

# ADR-0020/0032: bitacora-agent needs cgo and libsystemd for journald, so it
# cannot be built in the Alpine stage. It is built on AlmaLinux 8 because the
# agent then requires glibc 2.28, the oldest glibc of the distributions the
# installer targets that are still supported upstream (RHEL/AlmaLinux/Rocky 8,
# maintained until 2029; Ubuntu 20.04 ships 2.31, Debian 11 2.31, Ubuntu
# 22.04 2.35). libsystemd is loaded at run time, so the systemd version of
# this stage does not limit the target. build-agent-kit.sh fails if the agent
# ends up needing a newer glibc than install.sh checks for.
FROM --platform=linux/amd64 almalinux:8.10@sha256:768bedc30fe0a536adb0a65d2eddb7caad364e514fbddd0ae9e026975f590342 AS agentkit
RUN dnf -y install gcc systemd-devel binutils tar gzip findutils diffutils \
    && dnf clean all
COPY --from=gotoolchain /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# The commit the kit records in COMMIT and in the agent's version. CI passes
# the real one; a local build without it records "unknown".
ARG SOURCE_COMMIT=unknown
RUN packaging/scripts/build-agent-kit.sh /src /out/agent-kit "$SOURCE_COMMIT"

FROM golang:1.27.5-alpine3.25@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

# CGO_ENABLED=0: the project deliberately uses modernc.org/sqlite (pure
# Go, no CGO) — see CONTRIBUTING.md's "no dependency that requires CGO by
# default in the agent", which applies equally here.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/bitacora-hub ./cmd/bitacora-hub

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
# su-exec (Alpine main, ~10 KB, no PAM) is the only addition: the entrypoint
# uses it to drop root before exec'ing the hub.
RUN apk add --no-cache ca-certificates su-exec \
    # Fixed numeric identity: bind mounts and chown instructions refer to it, so
    # it must stay the same between releases. The account is named bitacora so
    # that `bitacora-hub auth local ...` run as root through `docker exec` hands
    # the credential files to it (cmd/bitacora-hub/auth_local.go).
    && addgroup -g 10001 -S bitacora \
    && adduser -S -u 10001 -G bitacora -h /var/lib/bitacora -s /sbin/nologin -H bitacora \
    # Image-owned mount points: a NEW named volume copies their owner and mode,
    # so fresh installations (and --user 10001:10001) work without any chown.
    && install -d -o bitacora -g bitacora -m 0750 /var/lib/bitacora \
    && install -d -o bitacora -g bitacora -m 0750 /etc/bitacora
COPY --from=build /out/bitacora-hub /usr/local/bin/bitacora-hub
COPY packaging/docker/hub-entrypoint.sh /usr/local/bin/bitacora-hub-entrypoint
# ADR-0032: plain files the hub reads and serves, never executes. The path is
# the hub's default -agent-kit-dir.
COPY --from=agentkit /out/agent-kit/install.sh /out/agent-kit/linux-amd64.tar.gz /out/agent-kit/linux-amd64.tar.gz.sha256 /usr/share/bitacora/agent-kit/
# Readable by the unprivileged hub whatever the build context's modes were.
RUN chmod 0755 /usr/local/bin/bitacora-hub-entrypoint \
    && chmod -R a+rX /usr/share/bitacora/agent-kit

# ADR-0003: all hub data (SQLite relational store + metrics tsdb) lives
# under one base directory — mount this as a volume for real persistence.
VOLUME /var/lib/bitacora
# ADR-0025: the local credential, the key that encrypts its TOTP secret and
# the setup token state live under /etc/bitacora by default. They must be on a
# persistent named volume or bind mount: an anonymous volume is lost when the
# container is recreated, which sends the hub back to first-run setup.
VOLUME /etc/bitacora
EXPOSE 8081

# No USER instruction on purpose: the container starts as root so the
# entrypoint can migrate the ownership of volumes created by older images (they
# are root-owned), then it drops to uid/gid 10001 before running the hub. The
# hub process never runs as root. Starting with --user/runAsUser skips the
# migration and runs the hub directly as that user.
ENTRYPOINT ["/usr/local/bin/bitacora-hub-entrypoint", "/usr/local/bin/bitacora-hub", "-addr=0.0.0.0:8081", "-data-dir=/var/lib/bitacora"]
