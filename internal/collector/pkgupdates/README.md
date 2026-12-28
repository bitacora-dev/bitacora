# internal/collector/pkgupdates

Pending-updates collector (ADR-0017): what packages, UnRaid plugins and
Docker images a host has installed that have a newer version available.
Emits a single Inventory of kind `package_update`, one item per outdated
thing found — a system that's fully up to date reports an empty (not
missing) snapshot, not hundreds of "unchanged" entries.

Four independent sources, each degrading on its own:

- **apt** (`apt.go`): pure read of `/var/lib/dpkg/status` (installed
  versions) and apt's own local metadata cache
  (`/var/lib/apt/lists/*_Packages`, the same cache `apt update`
  maintains) — no `exec`. Versions are compared with Debian's own
  ordering rules (`internal/debversion`), not plain string comparison,
  so "1.9" is correctly older than "1.10". Reports `cache_age_seconds`
  alongside each result — a stale `apt update` means a stale answer, and
  that's surfaced, not hidden. The age comes from signals that only move
  when an update succeeded or replaced an index
  (`periodic/update-success-stamp`, `periodic/update-stamp`, the lists
  directory), never from the `*_Packages` mtimes: apt preserves each
  index's remote `Last-Modified`, so a suite that never republishes keeps
  its publication date forever. `lists/partial/`, `*_InRelease` mtimes and
  `pkgcache.bin` are deliberately not used — apt moves them on failed runs
  too, or they add nothing (see `aptCacheRefreshedAt`). Each item also
  reports `candidate_suite` and `candidate_automatic`: the pending update
  is the highest candidate apt would install on its own, and a newer one
  from a `NotAutomatic` suite (Ubuntu's backports, which `apt upgrade`
  never installs) is only reported, as `candidate_automatic=false`, when
  nothing automatic is newer than the installed version.
- **dnf** (`dnf.go`): reads the spool entry the new `bitacora-dnf`
  helper writes after running `dnf check-update` (ADR-0005) — parsing
  DNF's repository metadata format directly isn't reasonable without a
  real dependency, so a privileged helper runs the one closed query
  ADR-0012 allows instead.
- **UnRaid plugins** (`unraid.go`): reads each installed plugin's local
  `.plg` file and fetches the same file from its own declared
  `pluginURL` to compare versions — UnRaid keeps no local "what's
  available" cache, so each plugin is its own network round-trip.
  Real `.plg` files often declare their attributes as DOCTYPE `<!ENTITY>`
  macros rather than literal values; `parsePLG` resolves those itself
  rather than pulling in a full XML+DTD parser for three fields.
- **Docker images** (`docker.go`, `registry.go`): reads locally present
  images via `docker-socket-proxy` (never the Docker socket directly,
  ADR-0005) and checks each one's digest against its registry using the
  standard OCI/Docker Registry v2 distribution API — the same
  auth-challenge flow (`HEAD` manifest → 401 with `WWW-Authenticate` →
  fetch a bearer token → retry) Docker Hub, GHCR and most self-hosted
  registries all implement, so this isn't Docker-Hub-specific.

All four write into the SAME Inventory kind rather than four separate
ones: ADR-0017 names one `PackageUpdates` interface, and Inventory's
replace-per-`(host, kind)` semantics means separate kinds would each
silently need their own query — see `internal/schema.InventoryShareUsage`
for the same tradeoff made the other way, where the cadences genuinely
differ enough to justify a split.

`Requires()` returns nil: every source degrades independently (missing
dpkg status, no dnf spool entry, no UnRaid plugins directory, no
`docker_socket_proxy_url` configured), so no single capability gates the
whole collector.

## What's NOT here

- **Per-package publish dates.** ADR-0017 explicitly allows showing only
  the version jump when the date a candidate version was published isn't
  knowable from what's already being read — getting that would mean a
  second network request per outdated package (changelogs, release
  APIs), which this deliberately doesn't do.
- **Registries that require real credentials.** A private registry that
  demands more than anonymous or scope-limited token auth ends up
  "couldn't check", not authenticated against — ADR-0017 explicitly
  accepts this rather than forcing credential configuration.
- **apt's full pin resolution.** `candidate_suite` and
  `candidate_automatic` report the suite a candidate came from and that
  suite's `NotAutomatic` flag; they are not a reimplementation of
  `apt-cache policy`. Priorities from `/etc/apt/preferences.d`, and
  `ButAutomaticUpgrades` (which does upgrade packages whose installed
  version already came from that suite — unknowable from dpkg's
  database), are deliberately not modelled.
- **`Obsoleting Packages`** in dnf's output — packages that outright
  replace another installed package are a different concept from a
  version update, and `dnfhelper.parseCheckUpdate` stops before that
  section rather than trying to interpret its different format.

## Network policy (netguard.go)

Registry digests, token realms and Unraid plugin manifests go through one
guarded HTTP client per check. The first host (the registry named by the image,
or the plugin URL) is the trusted origin: any single address class is allowed
except cloud-metadata and link-local addresses, so local registries work. A
token realm or redirect must be https (unless the check was configured as
http), at most 3 redirects, and either public or in exactly the origin's class
(a loopback registry may use loopback only; a 10.x registry 10.x only). The
check runs at dial time, so DNS rebinding cannot bypass it. The bearer token
only ever goes to the origin host:port. `HTTP(S)_PROXY`/`NO_PROXY` are
honoured; the proxy is dialed unrestricted and the policy is applied to the
URL instead (literal IPs and `localhost` names), so with a proxy protection
against a name that resolves to an internal address is the proxy's
responsibility. A refused check leaves a rate-limited warning in the log.

### Names, numeric hosts and proxies

Every host (origin included) must be a well-formed DNS name (lowercase
letters, digits, hyphens; punycode for IDN; no empty labels or escapes) or a
canonical IP literal. A name whose last label is all digits or `0x` hex
(`2130706433`, `0x7f000001`, `0177.0.0.1`, `127.1`) is refused in every mode:
resolvers and proxies read those as IPv4.

Through a proxy, untrusted hops (token realm, redirects) are also checked by
name, because the proxy resolves from its own network position: metadata
names (`metadata.google.internal`, `metadata`, `instance-data`, ...),
single-label names, and special-use suffixes (`.internal .local .localhost
.lan .home.arpa .corp .home .test .invalid .example .onion .alt`) are refused
unless the origin itself is under the same suffix (a private registry keeps
its own auth service). The name is also resolved locally with a short timeout;
if any address is outside what the origin's class permits it is refused, and
if local DNS fails the name rules alone decide. Public realms on another host
(Docker Hub, ghcr.io, quay.io style) are unaffected.

Residual risk: a public-looking name that only the proxy resolves to an
internal address cannot be detected by the agent. Enforcing that is the
proxy's policy.
