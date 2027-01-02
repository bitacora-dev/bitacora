# Fixtures: the Unraid "User Scripts" plugin layout

Hand-written, never copied from a real server. Every folder name, visible
name, description, path and PID below is invented.

`plugin/` reproduces the on-disk layout that ADR-0034 documents in
"Contexto → Cómo guarda las cosas el plugin" (plugin version 2025.06.21) and
reads in "Decisión → 1. Qué lee el agente, y solo eso":

| Fixture path | ADR-0034 reference |
|---|---|
| `boot/config/plugins/user.scripts/scripts/<folder>/script` | "Dónde viven los scripts" (pkg:Userscripts.page:22-28): only folders with a `script` file are scripts; `notas-sueltas/` has none and must not be listed |
| `.../scripts/<folder>/name`, `.../description` | visible name and description files (pkg:Userscripts.page:31-46) |
| `#name=`, `#description=`, `#foregroundOnly=`, `#noParity=`, `#arrayStarted=`, `#argumentDefault=` header lines | the header rules of `getRawVariables` (pkg:helpers.php:24-57). `argumentDefault` and every line after the header are canaries that must never leave the host |
| `boot/config/plugins/user.scripts/schedule.json` | "Todas las programaciones viven en un único fichero" (pkg:exec.php:140-157): keyed by the script path with `script`, `frequency`, `id`, `custom`; one entry per `frequency` value of the table "Vocabulario de la programación" |
| `tmp/user.scripts/running/<folder>` | the "running" marker holding the PID of `startBackground.php` (pkg:startBackground.php:23-27) |
| `tmp/user.scripts/tmpScripts/<folder>/log.txt` | the run log with the `Script Starting` / `Script Finished` markers in `M d, Y  H:i.s` (two spaces, a dot before the seconds) and `Execution was aborted by user` (pkg:startBackground.php:12-26, pkg:exec.php:118-132). The line format matches the one the owner observed on their Unraid host on 2026-12-31 |
| `tmp/user.scripts/schedule.json` | the plugin's copy of the schedule; the collector never reads it |
| `proc/4242/cmdline` | a live `startBackground.php` process for the running marker |

What each script folder stands for:

| Folder | Case |
|---|---|
| `copia-fotos-nocturna` | custom cron `0 2 * * *`, `name` and `description` files, two finished runs |
| `sincronizar-musica` | custom cron `0 15,21 * * *`, header name/description, running now (marker + live process) |
| `limpiar-papelera` | hourly preset, an aborted run |
| `informe-semanal` | weekly preset, `noParity` and `arrayStarted`, a value with a second `=` |
| `rotar-registros` | daily preset, a run with no close and no live process |
| `resumen-mensual` | monthly preset, no log |
| `montar-discos-extra`, `parar-contenedores`, `preparar-cache` | array start, array stop and first array start presets |
| `prueba-desactivada` | schedule disabled |
| `solo-primer-plano` | `foregroundOnly`: manual only whatever its schedule says |
| `sin-programar` | no schedule entry |
| `expresion-rara` | a custom expression the evaluator does not understand (`L`) |

The tests copy this tree into a temporary directory and add, at run time,
what git cannot carry: unreadable folders, symlinked path components,
directory modes, colliding folder names with control characters, and file
modification times.
