# ADR-0031: Descubrimiento automático de unidades systemd

- **Estado:** Propuesto
- **Fecha:** 2026-12-06
- **Enmienda parcialmente:** ADR-0030 (la declaración manual deja de ser la
  única fuente de la programación; pasa a ser la vía para lo que systemd no
  conoce).
- **Sustituye, cuando haya paridad:** el colector `operations` y su outbox
  específico de un host.

## Contexto

El objetivo del producto, en palabras de su propietario: abrir el panel y verlo
todo sin haber configurado nada. ADR-0030 va en la dirección contraria: para
que una copia aparezca hay que escribir su nombre y su cadencia en
`/etc/bitacora/scheduled-jobs.yaml` y, además, envolver el comando con
`bitacora-run`.

Al intentar aplicarlo en un host real (2026-12-04) aparecieron tres problemas:

- El operador no quiere un envoltorio en medio de copias que corren como root.
- `bitacora-run` solo informa al terminar, así que no puede decir «en curso
  desde las 06:20».
- Ya existía una segunda vía para esas mismas copias: el colector `operations`
  lee un outbox (`/var/log/icloudserver/operations/backup-events.jsonl`) que
  escribe un script propio del host desde un `ExecStopPost`, con una lista
  cerrada de unidades y un tercer fichero de horarios
  (`/etc/icloudserver/backup-observability.json`). Funciona, pero mete rutas
  de un host concreto en el núcleo y exige mantener a mano tres sitios.

Todo lo que esas tres vías intentan reconstruir ya lo sabe systemd. Verificado
el 2026-12-06 en un host Ubuntu 24.04, con un usuario sin privilegios y sin
ejecutar nada como root:

- El bus de sistema responde a `ListUnitsByPatterns` de
  `org.freedesktop.systemd1.Manager`.
- De un temporizador se leen `TimersCalendar` (la programación),
  `LastTriggerUSec`, `NextElapseUSecRealtime`, `Persistent` y la unidad que
  dispara.
- De un servicio se leen `ActiveState`, `SubState`, `Result`,
  `ExecMainStartTimestamp`, `ExecMainExitTimestamp`, `ExecMainStatus` y
  `ControlGroup`.
- Los procesos de una unidad se leen de `cgroup.procs` de su grupo de control
  y de `/proc/<pid>/comm`.

El mismo host tiene 37 temporizadores, casi todos del sistema (`apt`,
`logrotate`, `fstrim`…), y cinco ejecutores de GitHub Actions instalados como
servicios (`actions.runner.<propietario>-<repo>.<nombre>.service`) que hoy
Bitácora no ve.

No verificado todavía: que el agente, dentro del aislamiento de su unidad
(`ProtectSystem=strict`, `RestrictAddressFamilies` con `AF_UNIX`), alcance el
socket del bus. Nada en esa configuración lo impide sobre el papel; la primera
tarea de implementación debe comprobarlo en un host real antes de construir
encima.

## Decisión

El agente descubre por sí mismo las unidades systemd del host, en modo solo
lectura, y el hub deriva de ellas el estado de los trabajos programados y de
los servicios. El operador no declara nada.

### Fuente y límites

- Un colector nuevo, `systemd`, habla con systemd por el bus de sistema.
- Solo llama a métodos de lectura: `ListUnitsByPatterns` y la lectura de
  propiedades. La lista de métodos permitidos es cerrada y se prueba; ningún
  método que arranque, pare, recargue o modifique una unidad puede entrar en
  ella (ADR-0012).
- No se ejecuta `systemctl` ni ningún otro comando (ADR-0012) y no hace falta
  root ni un helper privilegiado (ADR-0005).
- Dependencia: el cliente D-Bus en Go puro. `go-systemd/v22` ya está en el
  módulo; su paquete `dbus` añade `godbus/dbus/v5`, que hoy no está. No se usa
  CGO para esto (ADR-0001).
- Sin bus de sistema o sin systemd, el colector se declara no disponible por
  capacidades y el resto del agente sigue igual.

### Qué unidades se muestran sin configurar nada

Mostrar las 37 sería ruido. La regla por defecto distingue lo que instaló el
operador de lo que trae la distribución, por la ruta del fichero de la unidad
(`FragmentPath`):

- **Visibles por defecto:** temporizadores y servicios cuyo fichero está en
  `/etc/systemd/system`.
- **Ocultos por defecto:** los que viven en `/usr/lib/systemd/system` o
  `/lib/systemd/system`.
- El agente publica todos, con su origen; el filtro se aplica en el hub. Así
  el operador puede mostrar u ocultar una unidad concreta desde el panel sin
  tocar el host. Esa preferencia vive en el hub.

### Trabajos programados

Un trabajo programado es un temporizador más el servicio que dispara.

- **Nombre:** el del servicio sin `.service`. Es el mismo que usa hoy el
  colector `operations`, de modo que el historial continúa.
- **Programación:** la del temporizador. No se declara ni se duplica.
- **Próxima ejecución:** `NextElapseUSecRealtime`.
- **En curso:** el servicio está en `activating` o `active`; se muestra desde
  cuándo, con `ExecMainStartTimestamp`. Esto cubre el registro de inicio que
  ADR-0030 dejó fuera.
- **Última ejecución y resultado:** `ExecMainExitTimestamp`, `Result` y
  `ExecMainStatus`. Cuando el agente observa que una ejecución termina, emite
  un `Job` (ADR-0010) con identificador derivado del `InvocationID` de systemd,
  para que el historial y las reglas existentes sigan funcionando.
- **Atrasado:** la próxima ejecución prevista ya pasó, más un margen fijo, y el
  servicio no se ha disparado ni está en curso. Como systemd dice cuándo
  empezó, el margen ya no tiene que cubrir la duración del trabajo.
- **Estados nuevos** que la declaración manual no podía ver: temporizador
  desactivado o inactivo, y servicio que no existe.

Los estados de ADR-0030 (`on_time`, `overdue`, `never_run`, `undeclared`) se
mantienen; se añaden `running` y `timer_inactive`.

### Servicios y ejecutores de GitHub Actions

- De cada servicio visible se muestra si está activo, desde cuándo, y su
  último resultado si falló.
- Un servicio puede tener un **reconocedor**: código pequeño que añade
  significado a una familia conocida de unidades. El primero es el de los
  ejecutores de GitHub Actions:
  - Se reconoce por el patrón `actions.runner.<propietario>-<repo>.<nombre>`.
  - Está **ocupado** si en su grupo de control hay un proceso `Runner.Worker`;
    si no, está **libre**.
  - Se muestra desde cuándo está ocupado.
- Qué flujo, rama o PR está ejecutando un ejecutor no lo sabe el host. Queda
  fuera de este ADR: exige un token de GitHub y otra decisión.

### Progreso de un trabajo en curso

systemd no conoce el porcentaje ni el tiempo restante. Solo la salida del
propio programa los da, y solo si los imprime.

- **Fase aparte, no bloquea lo anterior.** La fuente será la salida de la
  unidad en el journal, que el agente ya lee, pasada por extractores por
  herramienta (`rclone`, `rsync`, `snapraid`).
- En el host verificado, los scripts de copia redirigen su salida a ficheros
  en `/var/log` y el journal de esas unidades está vacío. En ese caso se
  muestra «en curso desde…» sin porcentaje, hasta que el script escriba en su
  salida estándar. Bitácora no modifica esos scripts.
- No se leen ficheros de log arbitrarios: no hay forma de saber su ruta sin
  configurar nada, que es justo lo que este ADR evita.
- El código de extracción vive hoy junto a `bitacora-run`, al otro lado de la
  frontera de licencia de ADR-0018. Reutilizarlo desde el agente necesita
  resolver antes ese ADR.

### Relación con lo que ya existe

- **ADR-0030:** `scheduled-jobs.yaml` deja de ser necesario para trabajos de
  systemd. Sigue siendo la vía para lo que systemd no conoce (cron, trabajos de
  `bitacora-run` lanzados a mano). Si una misma unidad está declarada y
  descubierta, gana lo descubierto.
- **`bitacora-run`:** sigue disponible para quien quiera estadísticas de una
  ejecución o no use systemd. Deja de ser un requisito.
- **Colector `operations`:** se retira cuando el colector `systemd` cubra los
  mismos trabajos. Durante la transición no deben correr los dos a la vez
  sobre la misma unidad, porque sus identificadores de `Job` son distintos y
  duplicarían cada ejecución.

### Coste

Un sondeo cada 30 segundos: una llamada de listado y una lectura de
propiedades por unidad visible. Debe caber en el presupuesto del agente
(ADR-0024) y medirse con la evidencia que ese ADR exige.

## Fuera de alcance

- Arrancar, parar o reiniciar unidades desde el panel.
- Unidades de usuario (`systemctl --user`), cron, y sistemas sin systemd.
- Avisar cuando un trabajo se atrasa o falla (ADR-0009 ya lo modela; es otra
  tarea).
- El detalle del trabajo de GitHub que ejecuta cada ejecutor.

## Alternativas consideradas

- **Seguir solo con la declaración de ADR-0030.** Descartado: obliga a
  configurar cada host y no ve el inicio de un trabajo.
- **Envolver cada unidad con `bitacora-run`.** Descartado como requisito:
  modifica las unidades del operador, corre como root donde ellas corren, y
  solo informa al terminar.
- **Ejecutar `systemctl show`.** Descartado: ADR-0012 prohíbe ejecutar
  comandos.
- **Leer los ficheros de unidad del disco.** Descartado: dan la programación
  pero no el estado ni la última ejecución.
- **Mantener el outbox de `operations` y generalizarlo.** Descartado: sigue
  necesitando un script por host, una lista cerrada de unidades y un fichero
  de horarios aparte.
- **`sd-bus` mediante CGO.** Descartado: amplía la excepción de CGO de
  ADR-0020 sin necesidad, habiendo cliente en Go puro.

## Consecuencias

- Un host con systemd muestra sus copias, sus servicios y sus ejecutores
  desde el primer arranque del agente, sin tocar ningún fichero.
- El agente gana una dependencia y una superficie nueva (el bus de sistema),
  limitada a lectura y con lista cerrada de métodos.
- Desaparecen del núcleo las rutas específicas de un host.
- El filtro por origen de la unidad es una heurística: habrá unidades del
  operador instaladas por un paquete que queden ocultas hasta que se marquen
  como visibles.
- El porcentaje de avance depende de que cada trabajo lo imprima donde el
  agente puede leerlo; no es universal.
