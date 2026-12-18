# Deploying immutable development images with Dokploy

Each merge into `development` runs the `Publish development image` workflow (`.github/workflows/publish-development-image.yml`). GitHub does not deploy anything: the workflow verifies the commit, publishes `ghcr.io/bitacora-dev/bitacora-hub` under the full Git commit SHA and under `latest`, and keeps the checksum of the agent kit that image serves. Deploying to Dokploy is configured in Dokploy, not in this repository (the workflow's former Dokploy step never had its secrets and was removed in PR #123).

## What the workflow does

1. Verifies the commit with the same checks as CI: `go build ./...`, `go vet ./...`, `go test ./... -race -count=1` (with a PostgreSQL 16 service for the storage tests), `scripts/ci/check-no-exec.sh` and `scripts/ci/check-license-boundary.sh`.
2. Scans the tree for secrets: `gitleaks detect --source . --config .gitleaks.toml --no-git` (gitleaks v8.30.1).
3. Builds the image with `SOURCE_COMMIT` set to the commit and pushes two tags to GHCR with the workflow's `GITHUB_TOKEN`: the immutable `ghcr.io/bitacora-dev/bitacora-hub:<sha>` and the moving `ghcr.io/bitacora-dev/bitacora-hub:latest`.
4. Extracts `linux-amd64.tar.gz.sha256` of the agent kit from the published image and uploads it, with the commit, as the `agent-kit-linux-amd64-sha256` artifact of the run (ADR-0032), so the value a hub serves can be compared with one that does not come from a hub.

If any step fails, nothing after it runs: a commit that does not pass the checks is not published.

## Using an immutable tag in Dokploy

To run an exact, auditable revision, set the Dokploy application's source type to **Docker** with GHCR as its registry and the image `ghcr.io/bitacora-dev/bitacora-hub:<sha>`. Because the image reference changes with every revision, Docker Swarm replaces the task instead of retaining the digest it previously resolved for `:latest`. Make the GHCR package public, or give Dokploy a GHCR credential with pull access; for a multi-node Swarm, confirm the deployment shares registry authentication with the nodes.

## Verify a deployment

After the `Publish development image` workflow for a commit has finished and Dokploy has deployed that image, confirm on the deployment server both the service image and the served frontend asset:

```sh
docker service ls --format '{{.Name}}\t{{.Image}}' | grep bitacora
curl -sSk -H 'Host: <development-host>' https://127.0.0.1/ \
  | grep -oE 'index-[A-Za-z0-9_-]+\.js'
```

When the application uses an immutable tag, the service image must end in the commit SHA. Compare the asset fingerprint with `internal/webui/dist/index.html` at that same commit. This verifies the deployed binary serves the frontend built into the selected image without using Dokploy's `Stop` action.

## Roll back

Choose a previously published full commit SHA and update the Dokploy application's Docker image to `ghcr.io/bitacora-dev/bitacora-hub:<sha>`, then deploy. Because each SHA is immutable, the selected service revision is auditable and reproducible.

## The hub runs as an unprivileged user

The image starts as root only long enough for its entrypoint to give `/var/lib/bitacora` and `/etc/bitacora` to uid/gid `10001` (the `bitacora` user) and then drops privileges for good; the hub process is never root. Volumes written by earlier images are root-owned and are migrated automatically on the first start, so deploying this image over an existing Dokploy application needs no manual step. The local-auth credential in `/etc/bitacora` stays valid.

- Keep the application's volume mounts as they are (named volumes or bind mounts). Do not set a custom user on the service: with `--user`/`user:` the entrypoint changes nothing, and a root-owned volume is then refused with an explicit error (fix once with `chown -R 10001:10001 <host path>`).
- If the service drops capabilities (`cap_drop: ALL`), add back `CHOWN`, `SETUID` and `SETGID`: the root start needs them to migrate and to drop privileges. Without them the entrypoint stops with a message naming them and never runs the hub as root; the alternative is `--user 10001:10001` on volumes already owned by `10001`.
- Do not mount `/etc/bitacora` read-only unless it is already owned by `10001`; the hub names the file it cannot read instead of falling back to first-run setup.
- Rolling back to a previously published SHA that predates this change works on the same volumes: the old image runs as root and root can read files owned by `10001`. Files it creates are handed back to `10001` the next time the new image starts.

## Deliberately out of scope

This repository does not store Dokploy credentials, application IDs, or deployment hostnames, and its workflows do not call Dokploy. They belong in Dokploy.
