# bitacora-hub container image (ADR-0002). The web UI is embedded into the
# binary via go:embed (internal/webui/dist/, already built and committed),
# so this is a plain Go build — no separate frontend build stage needed.
#
# The image also carries the Linux amd64 agent kit the hub serves on
# /v1/agent/* (ADR-0032), built in the agentkit stage from the same commit.

# Only the Go distribution is taken from this image: the official toolchain is
# statically linked and runs on the older glibc base of the agentkit stage.
FROM golang:1.25-bookworm AS gotoolchain

# ADR-0020/0032: bitacora-agent needs cgo and libsystemd for journald, so it
# cannot be built in the Alpine stage. It is built on AlmaLinux 8 because the
# agent then requires glibc 2.28, the oldest glibc of the distributions the
# installer targets that are still supported upstream (RHEL/AlmaLinux/Rocky 8,
# maintained until 2029; Ubuntu 20.04 ships 2.31, Debian 11 2.31, Ubuntu
# 22.04 2.35). libsystemd is loaded at run time, so the systemd version of
# this stage does not limit the target. build-agent-kit.sh fails if the agent
# ends up needing a newer glibc than install.sh checks for.
FROM almalinux:8 AS agentkit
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

FROM golang:1.25-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

# CGO_ENABLED=0: the project deliberately uses modernc.org/sqlite (pure
# Go, no CGO) — see CONTRIBUTING.md's "no dependency that requires CGO by
# default in the agent", which applies equally here.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/bitacora-hub ./cmd/bitacora-hub

FROM alpine:3.20
RUN apk add --no-cache ca-certificates
COPY --from=build /out/bitacora-hub /usr/local/bin/bitacora-hub
# ADR-0032: plain files the hub reads and serves, never executes. The path is
# the hub's default -agent-kit-dir.
COPY --from=agentkit /out/agent-kit/install.sh /out/agent-kit/linux-amd64.tar.gz /out/agent-kit/linux-amd64.tar.gz.sha256 /usr/share/bitacora/agent-kit/

# ADR-0003: all hub data (SQLite relational store + metrics tsdb) lives
# under one base directory — mount this as a volume for real persistence.
VOLUME /var/lib/bitacora
# ADR-0025: the local credential, the key that encrypts its TOTP secret and
# the setup token state live under /etc/bitacora by default. They must be on a
# persistent named volume or bind mount: an anonymous volume is lost when the
# container is recreated, which sends the hub back to first-run setup.
VOLUME /etc/bitacora
EXPOSE 8081

ENTRYPOINT ["/usr/local/bin/bitacora-hub", "-addr=0.0.0.0:8081", "-data-dir=/var/lib/bitacora"]
