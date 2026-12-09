# Package executor sandbox compatibility

## Java maintainer script

In [CI run 48291977236](https://github.com/bitacora-dev/bitacora/actions/runs/48291977236),
the `ca-certificates-java` upgrade ran under the real executor unit with
`MemoryDenyWriteExecute=yes`. Its maintainer script reported `Failed to mark
memory page as executable` and `Unable to execute Java`. After removing the
setting, [CI run 48292457111](https://github.com/bitacora-dev/bitacora/actions/runs/48292457111)
successfully upgraded `ca-certificates-java` version `20240118ubuntu0.24.04.2`
with OpenJDK 17 through the executor unit. `-XX:+PrintCompilation` output in
the job log includes compiled `java.lang` methods, confirming JIT compilation.

## Namespace-using maintainer scripts: untested

`RestrictNamespaces=yes` has not been tested with a maintainer script that
creates namespaces inside the executor unit. Inspection of Ubuntu 24.04 package
control scripts did not identify a suitable package:

- `bubblewrap` version `0.9.0-1ubuntu0.3`: `postinst` applies a sysctl setting;
  it does not run bubblewrap.
- `systemd-container` version `255.4-1ubuntu8.19`: `postinst` runs
  `systemd-tmpfiles`; it does not run `systemd-nspawn`.
- `snapd` version `2.78+ubuntu24.04`: `postinst` invokes systemd and sometimes
  `snap debug`, but inspection did not establish namespace creation inside the
  executor unit. Services started by systemd would not prove it either.

The package control scripts were inspected from downloaded `.deb` files with
`dpkg-deb -e`; these packages were not installed on the worker host. No
namespace compatibility conclusion follows from this inspection.
