# ADR-0034: Scripts de usuario de Unraid como trabajos programados, en solo lectura

- **Estado:** Aceptado
- **Fecha:** 2026-12-29
- **Aceptado por el propietario:** 2026-12-30
- **Enmienda parcialmente:** ADR-0030 (admite un evaluador de
  expresiones cron en el agente, solo para programaciones descubiertas),
  ADR-0031 (nuevo valor de `source` y un estado nuevo), ADR-0010 (estado
  `unknown` y código de salida opcional en `Job`) y ADR-0004 (capacidad
  nueva).

## Resumen para el propietario

Si aceptas este documento, estás diciendo que sí a esto:

- En los servidores Unraid que tengan instalado el plugin «User Scripts»,
  Bitácora **lee** la lista de scripts y la muestra junto a las demás tareas
  programadas, de todos los servidores en una sola pantalla.
- De cada script verás: el nombre, la descripción, cuándo está programado,
  cuándo empezó y terminó la última vez, cuánto duró y si está ejecutándose
  ahora mismo.
- El panel te avisa cuando un script que tenía que haberse ejecutado no lo
  hizo.
- Bitácora **no** ejecuta, para, crea, edita ni borra scripts. Desde la web no
  se puede tocar nada. Eso no cambia: la norma de que Bitácora solo observa y
  nunca actúa sobre el servidor (ADR-0012) se mantiene.
- El **contenido** de los scripts (donde suele haber contraseñas y tokens) no
  sale nunca del servidor. Tampoco salen sus registros (lo que el script
  escribe por pantalla). Solo salen los datos de la lista cerrada de este
  documento.
- Hay una limitación que no se puede esconder: **el plugin no guarda si el
  script terminó bien o mal**. Bitácora mostrará «terminó, resultado
  desconocido», nunca un «OK» inventado. Si quieres el resultado real de un
  script concreto, la vía es la que ya existe: lanzarlo a través de
  `bitacora-run`, el pequeño programa de Bitácora que ejecuta una tarea y
  anota cómo terminó.
- El aviso de «no se ejecutó cuando tocaba» es, en esta fase, un aviso **en el
  panel**. El envío de notificaciones (correo, Telegram…) para tareas atrasadas
  es una pieza pendiente común a todas las tareas, no algo de este documento.
- Un botón «ejecutar ahora» queda para otra decisión aparte, más adelante.

## Contexto

### Lo que pidió el propietario

El propietario usa en un servidor Unraid el plugin «User Scripts»: una página que lista cada script con su nombre, una descripción de una línea, su
programación (una expresión cron propia o un valor predefinido) y botones para ejecutarlo, ver su registro, editarlo y borrarlo. Pidió «algo parecido dentro
de Bitácora». Tras discutirlo aceptó este reparto:

- **Sí, ahora:** ver esos scripts en Bitácora, en solo lectura, de todos los
  servidores en una pantalla.
- **No:** crear o editar scripts desde la web. ADR-0012 se queda como está.
- **Más adelante, decisión aparte:** un botón «ejecutar ahora» para scripts que
  ya existen en el servidor.

### Cómo guarda las cosas el plugin

Fuente: repositorio `Squidly271/user.scripts` (<https://github.com/Squidly271/user.scripts>), rama `master` en el commit
`dd67cec2a2aacb6c681002a2f2b8b51712b36b66`. El repositorio no publica el código suelto: lo distribuye dentro de paquetes Slackware. Se leyó el manifiesto
`plugins/user.scripts.plg` (versión `2025.06.21`, línea 5; Unraid mínimo `6.3.3`, línea 13) y el paquete que ese manifiesto instala,
`archive/user.scripts-2025.06.21-x86_64-1.txz` (MD5 `652ad83e…307d`, que coincide con la línea 6 del manifiesto), añadido en el commit
`c87ac962e150f58b05f5486cf218a38c777815ff`. Salvo que se indique otra cosa, las rutas citadas como `pkg:<fichero>:<línea>` son relativas a
`usr/local/emhttp/plugins/user.scripts/` dentro de ese paquete, y `plg:<línea>` se refiere al manifiesto. No se ejecutó ningún fichero del paquete.

Cada afirmación lleva una marca: **[verificado]** si se lee en ese código; **[supuesto]** si depende de algo que el paquete no contiene (Unraid, cron,
emhttpd) o de una inferencia. No hay acceso a servidores reales y no se ha pedido. **[verificado por el propietario, 2026-12-31]** marca lo que el propietario
comprobó en su host Unraid y contestó el 2026-12-31 (sin identificadores del host); sustituye al supuesto que había en ese punto.

**Dónde viven los scripts.**

- [verificado] Cada script es un directorio
  `/boot/config/plugins/user.scripts/scripts/<carpeta>/`; la página solo lista
  los que contienen un fichero `script`, que es el cuerpo del script
  (pkg:Userscripts.page:22-28).
- [verificado] El nombre visible sale, por orden de preferencia, del fichero
  `name` de la carpeta, de una línea `#name=` en la cabecera del script o del
  propio nombre de la carpeta (pkg:Userscripts.page:31-36; helpers.php:24-57).
- [verificado] La descripción sale del fichero `description`, y si no existe,
  de una línea `#description=` de la cabecera; los saltos de línea se muestran
  como `<br>` (pkg:Userscripts.page:41-46).
- [verificado] La «cabecera» son las líneas `#clave=valor` del principio del
  script. `getRawVariables` (pkg:helpers.php:24-57) lee el fichero entero,
  quita los `\r` y lo recorre línea a línea: salta las que empiezan por `#!`,
  las vacías o solo con espacios y las que empiezan por `<?` (líneas 28-36);
  de una línea que empieza por `#` y no contiene `=` no extrae nada pero sigue
  (línea 38); de una que empieza por `#` y contiene `=` borra **todos** los
  `#`, recorta espacios y elimina **todos** los `(` y `)` (líneas 39-43); la
  primera línea que no es ninguna de esas termina la cabecera (líneas 45-46).
  Después parte cada línea por `=`: la clave es lo anterior al primer `=`,
  recortado, y el valor **solo** el texto entre el primer y el segundo `=`, sin
  recortar (líneas 50-55); si una clave se repite, gana la última. Además de
  `name` y `description`, el plugin reconoce `foregroundOnly`, `backgroundOnly`, `arrayStarted`, `clearLog`,
  `noParity` y `directPHP` como booleanos (pkg:helpers.php:61), y
  `argumentDescription` y `argumentDefault` (pkg:Userscripts.page:165-170 y 558-568).
  `argumentDefault` son los argumentos con los que se lanza el script
  (pkg:startBackground.php:22): **puede contener secretos**.
- [verificado] Todas las programaciones viven en un único fichero,
  `/boot/config/plugins/user.scripts/schedule.json`, con copia en
  `/tmp/user.scripts/schedule.json`. Es JSON indexado por la ruta del script,
  con las claves `script`, `frequency`, `id` y `custom`
  (pkg:exec.php:140-157).

**Vocabulario de la programación.** [verificado] Valores de `frequency` tal como se guardan (pkg:Userscripts.page:58-66):

| Valor | Texto en la página del plugin |
|---|---|
| `disabled` | Schedule Disabled |
| `hourly` | Scheduled Hourly |
| `daily` | Scheduled Daily |
| `weekly` | Scheduled Weekly |
| `monthly` | Scheduled Monthly |
| `start` | At Startup of Array |
| `stop` | At Stopping of Array |
| `boot` | At First Array Start Only |
| `custom` | Custom (la expresión va en `custom`) |

[verificado] Un script con `foregroundOnly` no tiene selector de programación (pkg:Userscripts.page:55-72) y nunca se lanza desde un disparador
(pkg:startSchedule.php:30-32).

**Cómo se convierte en cron.**

- [verificado] `custom`: al pulsar «Apply», el plugin escribe por cada script
  la línea `<expresión> /usr/local/emhttp/plugins/user.scripts/startCustom.php
  <ruta> > /dev/null 2>&1` en `/boot/config/plugins/user.scripts/customSchedule.cron`
  y llama a `/usr/local/sbin/update_cron` (pkg:exec.php:151-163).
- [supuesto] `update_cron` es de Unraid, no del plugin; se supone que fusiona
  los `*.cron` de los plugins en el crontab de root.
- [verificado por el propietario, 2026-12-31] `crond` corre como root y su comportamiento es coherente con
  dcron. Las expresiones `custom` en uso son todas de cinco campos estándar
  (por ejemplo `0 15,21 * * *`, `0 16,22 * * 1-5`, `0 2 * * *`, `30 6 * * *`);
  ninguna usa abreviaturas `@…` como `@daily`.
- [verificado] `hourly`, `daily`, `weekly` y `monthly`: la instalación copia
  `cron/user.script.start.<frecuencia>.sh` en `/etc/cron.<frecuencia>`
  (plg:268-271), y cada uno llama a `startSchedule.php <frecuencia>`
  (pkg:cron/user.script.start.daily.sh:2 y equivalentes).
- [supuesto] La hora exacta a la que corren esos directorios la fija el crontab
  de root de Unraid, que no está en el paquete. Este ADR **no** depende de esa
  hora (ver «Decisión»).
- [verificado] `start`, `boot` y `stop`: los ficheros de evento
  `event/disks_mounted` (lanza `start` siempre y `boot` solo si no existe
  `/tmp/user.scripts/booted`, que crea) y `event/stopping_svcs` (lanza `stop`).
  [supuesto] emhttpd ejecuta esos ficheros al montar los discos y al parar los
  servicios del array. [verificado por el propietario, 2026-12-31] emhttpd corre como root.
- [verificado] Antes de lanzar, se salta el script si `arrayStarted` está
  activo y el array no está en `STARTED`, o si `noParity` está activo y hay una
  comprobación o reconstrucción de paridad en curso (pkg:startSchedule.php:18-36;
  pkg:startCustom.php:23-34). Esa omisión solo deja una línea en el syslog para
  el caso de paridad.

**Registros, «en ejecución» y rastro de una ejecución terminada.**

- [verificado] Las ejecuciones programadas y las de «Run In Background» pasan
  por `startBackground.php`, que escribe en
  `/tmp/user.scripts/tmpScripts/<carpeta>/log.txt` (pkg:startBackground.php:12).
  La secuencia es: `Script Starting <fecha>` (línea 17), la salida del script
  añadida con `>> log.txt 2>&1` (línea 22), `Script Finished <fecha>`
  (línea 26). El formato de fecha es `M d, Y  H:i.s`, por ejemplo
  `Dec 29, 2026  04:40.03`, **sin zona horaria**. [verificado por el propietario, 2026-12-31] Las líneas
  reales tienen esa forma, con dos espacios antes de la hora y un punto antes
  de los segundos: `Script Starting Dec 31, 2026  15:00.01`, y lo mismo para
  `Script Finished`.
- [verificado] El registro se abre siempre en modo añadir y no se rota ni se
  limita; solo se vacía si el script declara `clearLog` (líneas 14-15) o si el
  usuario lo borra desde la página (pkg:exec.php:137).
- [verificado por el propietario, 2026-12-31] `/tmp` está en rootfs, no en un disco del array ni en `/boot`;
  de ahí se sigue que los registros y marcadores se pierden al reiniciar.
- [verificado] La desinstalación del plugin borra `/tmp/user.scripts`
  (`rm -rf /tmp/user.scripts`, plg:292), registros incluidos.
- [verificado] Los directorios `/tmp/user.scripts/{running,finished,tmpScripts}`
  se crean con `mkdir -p` sin modo explícito (pkg:startCustom.php:12-14;
  pkg:Userscripts.page:16). [verificado por el propietario, 2026-12-31] `/tmp/user.scripts` y
  `running`, `finished` y `tmpScripts` son de uid 0 y gid 0, con modo 0755: de
  root y no escribibles por otros usuarios.
- [verificado por el propietario, 2026-12-31] `/boot` es vfat, que no aplica permisos: la comprobación de
  dueño y modo solo tiene sentido bajo `/tmp`, y bajo `/boot` solo se exige no
  seguir enlaces simbólicos.
- [verificado] Mientras corre, existe `/tmp/user.scripts/running/<carpeta>`,
  que contiene el PID del proceso PHP `startBackground.php`, no el del script.
  Se crea justo antes de lanzar el script (línea 23) y se borra al volver
  (línea 27). Si ese proceso muere de otra forma, el marcador queda huérfano;
  nada lo limpia.
- [verificado] **El código de salida no se registra en ningún sitio.**
  `exec($command)` se llama sin recoger el valor de retorno
  (pkg:startBackground.php:25) y `Script Finished` se escribe siempre que el
  comando vuelve, haya ido bien o mal (línea 26).
- [verificado] Al abortar desde la página, el proceso PHP recibe `kill -9`, no
  se escribe `Script Finished` y se añade `Execution was aborted by user`
  (pkg:exec.php:118-132).
- [verificado] `/tmp/user.scripts/finished/<carpeta>` contiene `finished` o
  `aborted`, pero la página lo borra en cuanto lo ve (pkg:exec.php:90): no es un
  registro fiable.
- [verificado] No hay fichero de «última ejecución». El inicio y el fin solo
  existen como texto dentro de `log.txt`.
- [verificado] «Run Script» (primer plano, desde la página) muestra la salida
  solo en la ventana del navegador: no escribe `log.txt`, ni marcador, ni
  líneas de inicio y fin (pkg:Userscripts.page:186-191; pkg:startScript.sh:3-6).
  **Esas ejecuciones no dejan rastro.**
- [verificado] No hay ningún bloqueo que impida dos ejecuciones solapadas del
  mismo script.
- Los scripts corren como root: el plugin no cambia de usuario, y
  [verificado por el propietario, 2026-12-31] `crond` y emhttpd corren como root; el código de abortar quita
  `root` de la salida de `ps` (pkg:exec.php:124), lo que indica que el autor lo
  da por hecho.

**Lo que Bitácora puede y no puede mostrar con honestidad.**

| Dato | ¿Se puede? | De dónde |
|---|---|---|
| Nombre, descripción | Sí | `name`, `description` o cabecera |
| Programación | Sí | `schedule.json` |
| En ejecución ahora | Sí, con un caso dudoso | Marcador `running/` (puede ser huérfano) |
| Inicio de la última ejecución | Sí, si el registro existe | Línea `Script Starting` |
| Fin de la última ejecución | Sí, si el registro existe | Línea `Script Finished` |
| Abortada por el usuario | Sí | Línea `Execution was aborted by user` |
| Éxito o fallo | **No** | El plugin no lo guarda |
| Ejecuciones en primer plano | **No** | No dejan rastro |
| Historial anterior a un reinicio | Solo lo que el hub ya recibió | `/tmp` se borra |

### Lo que Bitácora ya tiene

- **ADR-0010 (`Job`).** Un modelo único para todo lo periódico, con estados
  `running|success|warning|failed|timeout|killed`
  (docs/adr/0010-modelo-job-y-bitacora-run.md:51). En el código, `StartedAt`
  es obligatorio y `ExitCode` es un entero sin forma de decir «desconocido»
  (internal/schema/job.go:86-135); la tabla sí admite nulos
  (internal/storage/jobs.go:18). ADR-0010 ya descartó «solo systemd» porque no
  funciona en Unraid ni cubre cron (líneas 120-122).
- **ADR-0030 (`scheduled_job`).** Programación declarada con `every` y `grace`;
  el agente publica el inventario y el hub evalúa el atraso al leer
  (docs/adr/0030-modelo-scheduled-job-y-deteccion-de-atrasos.md:38-75). Deja
  fuera, explícitamente, las expresiones de calendario (líneas 60-63) y
  descarta «tomar systemd, cron o Unraid como fuente» porque ninguno existe en
  todos los hosts, el cron de usuario exige un helper y una lectura fallida
  haría desaparecer la expectativa (líneas 137-139). También deja la
  notificación para otra tarea (líneas 120-126).
- **ADR-0031 (descubrimiento).** El agente descubre los temporizadores de
  systemd y el hub deriva su estado; `source` vale `systemd` o `declared`, y
  añade los estados `running` y `timer_inactive`
  (docs/adr/0031-descubrimiento-automatico-de-unidades-systemd.md:205-233).
  Fija el principio de que, si el resultado no puede demostrarse, el estado es
  desconocido y no se fabrica (líneas 362-367). Cron y los sistemas sin
  systemd quedaron fuera (línea 170).
- **ADR-0009 (alertas).** Define la regla deadman, pero `DeadmanTracker`
  (internal/alerting/deadman.go:10) no se usa fuera de su paquete: hoy ningún
  trabajo atrasado genera una notificación.

**El hueco real en Unraid.** El agente corre en Unraid como root, lanzado por `packaging/unraid/rc.bitacora-agent:18` sin cambio de usuario. El colector de
systemd exige `init.systemd_bus` (internal/collector/systemd/systemd.go:137-139) y se desactiva; el único origen posible de trabajos programados es la
declaración a mano de ADR-0030 (internal/collector/scheduledjobs/), que nadie mantiene en un Unraid. Resultado: el panel de trabajos programados
(web/src/components/ScheduledJobsPanel.tsx:44-45) queda oculto en esos hosts. No existe ningún evaluador de expresiones cron en el repositorio, ni ninguna
referencia al plugin. Además, el contador de la flota solo cuenta trabajos declarados (internal/hubapi/fleet.go:249-262).

### Privilegios y plataforma

ADR-0005 dice que el demonio no corre nunca como root (línea 21), pero reconoce que su modelo de helpers no se traslada a Unraid (líneas 150-151), y
el paquete de Unraid lo lanza como root. Con ese usuario, el agente puede leer `/boot/config/plugins/user.scripts/` y `/tmp/user.scripts/` sin helper. Ya hay
precedente de lectura de `/boot/config/plugins`: el colector `pkgupdates` (internal/collector/pkgupdates/unraid.go:67-76). La detección de Unraid existe
(`/proc/mdcmd`, internal/capabilities/detect.go:250-254). Este ADR no corrige la discrepancia con ADR-0005; la deja anotada.

### Presupuesto

ADR-0024 mide el agente por encima de su límite: 72,6 MiB estables y 84,1 MiB de pico frente a 60 MiB (docs/adr/0024-…:9-17); ADR-0033 lo vuelve a
documentar y fija para su colector un tope propio y la regla de no empeorar el agente (docs/adr/0033-…:323-374).

## Decisión

Los scripts del plugin «User Scripts» son **una fuente de descubrimiento más** para el modelo existente de trabajos programados (ADR-0030 y ADR-0031). No se
crea un modelo paralelo: el agente publica un inventario de scripts y un `Job` por cada ejecución observada, y el hub los evalúa con `source:
unraid_user_scripts` y los muestra en el mismo panel que los temporizadores de systemd y los trabajos declarados.

El inventario usa una clase propia, `unraid_user_script`, igual que systemd usa `systemd_timer` (internal/schema/inventory.go:72): cada inventario sustituye
entero al anterior del mismo host y la misma clase (internal/schema/inventory.go:86-91), así que compartir `scheduled_job` con los
trabajos declarados (internal/collector/scheduledjobs/scheduledjobs.go:99) haría que cada colector borrase lo del otro.

### 1. Qué lee el agente, y solo eso

Un colector nuevo, `unraiduserscripts`, que solo se registra si se cumple la capacidad del punto 4. Hace únicamente lecturas de ficheros, sin `os/exec`
(ADR-0012, `scripts/ci/check-no-exec.sh`):

| Fichero | Qué se extrae | Límite de lectura |
|---|---|---|
| Listado de `/boot/config/plugins/user.scripts/scripts/` | Nombres de carpeta con fichero `script` | 200 carpetas |
| `<carpeta>/name` | Nombre | 1 KiB |
| `<carpeta>/description` | Descripción | 4 KiB |
| Cabecera de `<carpeta>/script` | Solo las claves `name`, `description`, `foregroundOnly`, `arrayStarted`, `noParity` | Línea a línea hasta la primera que no sea de cabecera; tope de seguridad de 64 líneas y 8 KiB |
| `/boot/config/plugins/user.scripts/schedule.json` | `frequency` y `custom` de cada script | 256 KiB |
| Existencia, `mtime` y contenido de `/tmp/user.scripts/running/<carpeta>` | Si corre y desde cuándo; PID para comprobarlo | 32 bytes |
| `/proc/<pid>/cmdline` de ese PID | Solo si contiene `startBackground.php`, para descartar marcadores huérfanos | 4 KiB, se descarta tras comparar |
| Cola de `/tmp/user.scripts/tmpScripts/<carpeta>/log.txt` | Solo las líneas `Script Starting …`, `Script Finished …` y `Execution was aborted by user` | Últimos 64 KiB, y solo si `mtime` o tamaño cambiaron |

Reglas de lectura:

- **La cabecera se lee línea a línea y la lectura se detiene en la primera
  línea que no es de cabecera.** Para no traer a memoria bytes del cuerpo por
  adelantado, la lectura no usa un búfer que lea por delante: avanza hasta cada
  salto de línea y nada más. Esa primera línea que no es de cabecera sí se lee
  entera, porque hay que verla para saber que la cabecera terminó: es el único
  fragmento del cuerpo que llega a memoria, y se descarta sin retenerse. Los
  64 líneas y 8 KiB son solo un tope de seguridad; si se alcanzan antes de que
  termine la cabecera, la cabecera cuenta como «no se puede leer» para esa
  entrada.
- **La cabecera se interpreta exactamente como `getRawVariables`** (ver
  «Contexto»): mismas líneas saltadas (`#!`, vacías, `<?`), mismo borrado de
  `#`, `(` y `)`, valor igual al texto entre el primer y el segundo `=`, y la
  última aparición de una clave gana. Los booleanos se leen con las reglas de
  `FILTER_VALIDATE_BOOLEAN` de PHP (pkg:helpers.php:66). Así el agente ve el
  mismo nombre, descripción y opciones que muestra la página del plugin.
- De la cabecera solo se retienen las cinco claves de la tabla.
  `argumentDefault`, `argumentDescription` y cualquier otra clave se descartan
  al leerlas. La copia que el plugin deja en
  `/tmp/user.scripts/tmpScripts/<carpeta>/script` no se lee nunca.
- **Del registro solo se retienen las tres líneas marcadoras**, reconocidas por
  coincidencia exacta con su formato. El resto del texto se descarta del búfer
  en el mismo ciclo y no se guarda en el estado del colector ni se envía.
- Las lecturas se abren en solo lectura y sin seguir enlaces simbólicos;
  `/tmp` es escribible por cualquier usuario y el agente corre como root.
  `O_NOFOLLOW` solo protege el último componente de la ruta, así que bajo
  `/tmp` la ruta se recorre componente a componente desde `/tmp`, abriendo cada
  directorio relativo al anterior con `unix.Openat` y `O_NOFOLLOW|O_DIRECTORY`
  (`golang.org/x/sys`, go.mod:17), y se exige que
  `/tmp/user.scripts` y cada directorio por debajo sean de root y no
  escribibles por grupo ni por otros. Un enlace simbólico, un fichero que no
  sea regular o un directorio que no cumpla eso cuenta como «no se puede leer»
  para esa entrada.
- Riesgo residual: cualquier proceso que ya corra como root puede preparar
  esos ficheros, y en Unraid casi todo corre como root. Eso no se mitiga, pero
  quien ya es root controla el host de todas formas; lo que se evita es que un
  usuario sin privilegios haga leer al agente un fichero ajeno. Y aunque lo
  lograra, del registro solo se retienen líneas con el formato exacto de los
  tres marcadores.
- Las fechas de los marcadores no llevan zona horaria; se interpretan en la
  zona del host. [verificado por el propietario, 2026-12-31] Los marcadores están en la zona horaria del
  host y coinciden con el `mtime` del registro. La zona por defecto del PHP de
  línea de órdenes es UTC, así que la zona **no** se deduce de PHP: se toma de
  la del sistema.

### 2. Cómo se traduce al modelo existente

**Programación.**

| `frequency` | `schedule_kind` | Cómo se evalúa el atraso |
|---|---|---|
| `custom` con expresión válida | `cron` | El agente calcula la próxima ejecución en la zona del host y la publica como `next_expected`; el hub aplica la misma regla que a un temporizador (ADR-0031: atrasado si pasó `next_expected` más el margen sin un inicio nuevo). |
| `custom` con expresión que el evaluador no entiende | `cron` | Se muestra el texto; la próxima fecha es desconocida y no hay aviso de atraso. Nunca una fecha inventada. |
| `hourly`, `daily`, `weekly` | `hourly`, `daily`, `weekly` | Cadencia fija de ADR-0030: `every` de 1 h, 24 h y 7 días, con un margen (`grace`) de 1 h, 2 h y 6 h. No depende de la hora exacta del crontab de Unraid. |
| `monthly` | `monthly` | `every` de 31 días con margen de 1 día. |
| `start`, `stop`, `boot` | `array_start`, `array_stop`, `first_array_start` | Sin expectativa de hora: estado nuevo `event_triggered`, nunca atrasado. |
| `disabled` | `disabled` | Estado existente `timer_inactive`, que pasa a significar «programación inactiva en el origen». |
| Sin entrada, o `foregroundOnly` | `manual_only` | `timer_inactive`. |

El evaluador cron admite los cinco campos estándar con listas, rangos, pasos y nombres de mes y día. Cualquier otra forma (incluidas las abreviaturas `@…`)
cuenta como «no entendida» hasta que se demuestre que el cron de Unraid la interpreta igual.

**Ejecución en curso.** Si existe el marcador `running/<carpeta>` y su PID corresponde a un `startBackground.php` vivo, la entrada pasa a `running` con
`running_since` igual al `mtime` del marcador. Si el marcador existe pero el proceso no, se publica el marcador como huérfano (`running_unverified`) y la
entrada no se muestra como «en ejecución».

**Ejecuciones terminadas.** Por cada `Script Starting` nuevo observado, el agente emite un `Job` con `trigger: unraid-user-scripts`:

| Lo que hay en el registro | Estado del `Job` | `finished_at` | `exit_code` |
|---|---|---|---|
| `Starting` y luego `Finished` | `unknown` (terminó, resultado desconocido) | fecha de `Finished` | nulo |
| `Starting` y luego `aborted` | `killed` | `mtime` del registro (aproximado, marcado así) | nulo |
| `Starting` sin cierre y sin proceso vivo | `unknown` (interrumpida o sin cierre) | nulo (no se conoce) | nulo |
| `Starting` sin cierre y proceso vivo | `running` | nulo | nulo |

`unknown` es un estado **terminal** y es el único terminal que admite `finished_at` nulo. Hoy `Terminal()` es cierto para todo estado válido salvo
`running` (internal/schema/job.go:33-35) y `Validate` exige `finished_at` a todo estado terminal (internal/schema/job.go:129-131); la enmienda de ADR-0010
(punto 6) cambia esa regla solo para `unknown`. Se descarta hacerlo no terminal: el almacenamiento solo cierra un `Job` con un estado terminal
(internal/storage/jobs.go:134-136; internal/storage/postgres_jobs.go:42-44) y la consulta de una ejecución da por completa la que tiene estado terminal
(internal/hubapi/summary.go:656). Un `unknown` no terminal quedaría «en curso» para siempre, que es justo lo que no es: sin proceso vivo, la ejecución
ya no va a cambiar. Con `finished_at` nulo, la duración también es nula.

Que una ejecución abortada por el usuario sea `killed` es una elección deliberada, y tiene una consecuencia: el contador de atención de la flota
cuenta como problema el último `killed` (internal/hubapi/fleet.go:258); el resumen de historial también cuenta `killed` como problema
(web/src/overview.ts:186). El host aparece como «necesita atención» hasta la siguiente
ejecución. Se acepta porque una ejecución abortada no hizo su trabajo (una copia de seguridad abortada es una copia que no existe), aunque el
propietario lo sepa; la pregunta abierta 8 le deja decidir lo contrario.

El identificador del `Job` se deriva del host, de la carpeta y de la fecha de inicio, de modo que releer el mismo registro no duplica ejecuciones. El
colector guarda en su cursor (StateStore, ADR-0007) la última fecha de inicio publicada por script. Como `/tmp` se borra al reiniciar, la historia vive en
el hub: una entrada sin registro tras un reinicio usa el último `Job` que el hub ya guardó, y si no hay ninguno, el estado es `never_run` con la nota «sin
registro desde el arranque», nunca «nunca se ejecutó» sin más.

**Scripts borrados o renombrados.** Todo se identifica por el nombre de la carpeta. Cada ciclo que lee el directorio con éxito publica el inventario
completo, y el hub lo sustituye entero (internal/schema/inventory.go:86-91):

- Una carpeta que ya no existe (o ya no tiene fichero `script`) desaparece del
  inventario. Su expectativa desaparece con ella: deja de poder estar atrasada
  y, si lo estaba, el aviso se va. Sus `Job` ya guardados se conservan con la
  retención normal; como ya no hay programación que los respalde, el hub los
  muestra con el estado existente `undeclared`, que no cuenta para la atención
  (internal/schedule/schedule.go:44-46 y 141-147; internal/hubapi/fleet.go:255-257).
- Renombrar la carpeta es borrar un trabajo y crear otro: el nuevo empieza sin
  historial. Cambiar solo el nombre visible (fichero `name` o cabecera) no
  cambia la identidad.
- Una **lectura fallida** es otra cosa: no se publica inventario nuevo, se conserva el último marcado como antiguo y la capacidad queda degradada
  (punto 4); no se calcula atraso con ese inventario obsoleto. El hub distingue los dos casos porque un borrado llega
  como un inventario nuevo y completo sin esa entrada, y una lectura fallida no
  trae inventario. Si falla la lectura de una sola carpeta, esa entrada se
  publica marcada como ilegible, no se omite.

**Atraso y avisos.** El atraso lo calcula el hub con las reglas existentes; el panel lo marca como necesidad de atención y lo cuenta en la cabecera de la
flota, que deja de contar solo los trabajos declarados. Dos matices que el panel debe mostrar en vez de ocultar:

- Si el script tiene `arrayStarted` y el host informa
  (`storage.unraid_array`) de que el array no estaba arrancado, el atraso se
  marca como «omitido por array parado», no como fallo.
- Si tiene `noParity`, el panel indica que el plugin lo salta durante una
  comprobación de paridad; con el array informando de una en curso, el atraso
  se marca como «omitido por paridad».

La notificación fuera del panel queda donde estaba: pendiente del motor de ADR-0009 para todos los trabajos atrasados, no solo para estos.

### 3. Lista cerrada de campos que salen del host

Inventario (`scheduled_job`, uno por script):

| Campo | Contenido | Límite |
|---|---|---|
| `id` | Nombre de la carpeta, saneado | 128 runas; colisiones rechazadas |
| `name` | Nombre visible, saneado | 128 runas |
| `description` | Descripción, saneada, saltos de línea convertidos en espacios antes de sanear | 256 runas |
| `source` | `unraid_user_scripts` | — |
| `schedule_kind` | Valor de la tabla del punto 2 | enumerado cerrado |
| `unreadable`, `schedule_unreadable` | Carpeta o programación ilegible | booleanos |
| `schedule` | Solo si `schedule_kind` es `cron`: la expresión, si solo contiene `[0-9A-Za-z*,/ -]` | 64 bytes; si no cumple, se omite y se marca `schedule_unreadable` |
| `next_expected` | Solo `cron` entendido | fecha |
| `requires_array_started`, `skips_during_parity`, `foreground_only` | Booleanos de la cabecera | — |
| `running_since` | `mtime` del marcador verificado | fecha |
| `running_unverified` | Marcador sin proceso vivo | booleano |
| `last_started_at`, `last_finished_at`, `last_status` | De la última ejecución observada | fechas y estado |

`Job` (uno por ejecución): `id`, `job_name` (el `id` del script), `trigger`, `started_at`, `finished_at`, `status`, `exit_code` (siempre nulo en esta
fuente) y `finished_at_approximate` (solo para abortadas).

**No salen nunca:** el cuerpo del script, cualquier clave de la cabecera distinta de las cinco listadas (en particular `argumentDefault`), el contenido
del registro, rutas de ficheros, PID, líneas de crontab, la ruta del script ni `schedule.json` en bruto. Añadir un campo exige enmendar este ADR, como en
ADR-0033.

Si dos carpetas producen el mismo `id` tras sanear y truncar, se rechaza la segunda entrada y se informa la capacidad degradada; nunca se mezclan sus `Job`.

**Saneado.** El nombre, la descripción y el nombre de carpeta son entrada no confiable (ADR-0005, notas de implementación): los escribe cualquiera con
acceso a la página del plugin o al pendrive. Se aplican las reglas de `cleanDescription` (internal/collector/systemd/props.go:62-69): se eliminan
caracteres de control, separadores de línea y párrafo y caracteres de dirección bidireccional, y se trunca por runas, no por bytes (`truncate`,
props.go:71-76). Por eso los límites de la tabla van en runas. No es una reutilización directa: la función es privada del paquete `systemd` y fija su
límite en 256 (props.go:40); la implementación la mueve a un sitio común con el límite como parámetro, sin cambiar su comportamiento para systemd. El
`<br>` que el plugin pinta no se interpreta: es texto. El panel los **muestra** y nada más: no los interpreta como HTML ni Markdown, no los usa
como URL, ni como selector, ni como parte de una regla o acción. Ninguna decisión del producto se deriva de su contenido (ADR-0012).

### 4. Capacidad y estados en el panel

Capacidad nueva `jobs.unraid_user_scripts` (área nueva `jobs`, con la convención de ADR-0004). Está disponible si el host es Unraid y existe
`/usr/local/emhttp/plugins/user.scripts/` [verificado: es donde el paquete instala el plugin]. El panel distingue:

| Caso | Qué ve el propietario |
|---|---|
| El host no es Unraid | Nada: la capacidad no aplica y no se menciona. |
| Unraid sin el plugin | «Plugin User Scripts no instalado» (capacidad no disponible, con motivo). |
| Plugin instalado, ninguna carpeta con `script` | «Sin scripts»: un cero comprobado leyendo el directorio. |
| No se puede leer el directorio de scripts | Capacidad degradada y último inventario antiguo, sin cálculo de atraso (punto 2). |
| No se puede leer una carpeta concreta | Ese script, marcado como ilegible; los demás, normales. |
| `schedule.json` ilegible | Scripts visibles con programación «desconocida», sin aviso de atraso. |
| Lectura fallida, incluso tras tres intervalos | Prevalece «degradada», inventario antiguo sin cálculo de atraso. |
| El agente no informa (versión antigua, colector desactivado o sin comunicación durante tres intervalos, sin error de lectura conocido) | «No informado», como en ADR-0033. |

### 5. Cadencia y presupuesto

- El colector corre cada 60 s con un tiempo máximo de 10 s y republica el
  inventario sin cambios cada 5 min, como el de systemd. En cada ciclo solo
  hace `stat` de los ficheros; relee un fichero solo si cambió su tamaño o su
  `mtime`.
- Una ejecución más corta que 60 s no se ve como «en ejecución», pero sí queda
  su `Job` a partir del registro.
- Memoria: un único búfer reutilizado de 64 KiB para la cola del registro, y
  como máximo 200 scripts.
- Antes de aceptar la implementación se mide con el método de ADR-0024 en un
  host Unraid de pruebas con al menos 50 scripts. Tope propio: **≤ 2 MiB de
  RSS y ≤ 0,05 % de un core** añadidos, y el agente completo no puede empeorar
  respecto a la última medición publicada (la regla de ADR-0033). Si no se
  cumple, no se mergea.

### 6. Enmiendas que exige, si se acepta

- **ADR-0030:** se admite un evaluador de expresiones cron **en el agente**,
  solo para programaciones descubiertas. La declaración manual sigue siendo
  solo `every`. El motivo del descarte original («una lectura fallida haría
  desaparecer la expectativa») se resuelve conservando el último inventario y
  marcándolo como antiguo.
- **ADR-0031:** `source` admite `unraid_user_scripts`, con su clase de
  inventario propia `unraid_user_script`; nuevo estado `event_triggered`; `timer_inactive` pasa a significar «programación inactiva
  en el origen» (el valor de la API no cambia, el texto del panel sí).
- **ADR-0010:** nuevo estado `unknown` para ejecuciones cuyo resultado no puede
  demostrarse (aplica el principio que ADR-0031 ya escribió). `unknown` es
  terminal y es el único terminal en que `finished_at` puede ser nulo; si existe,
  no puede preceder a `started_at`. La implementación debe añadir `unknown` a
  `valid()` y adaptar `Validate` y `schema.Job` (internal/schema/job.go:24-30,
  86-102, 123-134): `exit_code` y `finished_at` opcionales y el nuevo booleano
  `finished_at_approximate`. El `trigger` será `unraid-user-scripts`.
- **Persistencia y transporte de la enmienda:** hoy los cierres de SQLite y
  Postgres escriben siempre `FinishedAt.UnixMilli()` y `ExitCode`, por lo que
  una fecha cero no se guarda como NULL (internal/storage/jobs.go:150;
  internal/storage/postgres_jobs.go:53). Hay que conservar los nulos en ambos,
  adaptar la comparación (internal/storage/jobs.go:379) y definir una fecha de
  evento válida para el búfer (internal/agentbuffer/sink.go:168). Los campos
  `finished_at_ms` y `exit_code` actuales no tienen presencia
  (proto/ingest.proto:85,88): se harán `optional`, conservando los números de
  campo, y se adaptarán emisor y receptor para distinguir ausencia de cero
  (internal/agentbuffer/transportsender.go:85-87;
  internal/ingestreceiver/convert.go:108). Esto cambia el protocolo y requiere
  compatibilidad y pruebas entre versiones, también para `finished_at_approximate`.
- **Panel:** `unknown` no muestra código de salida ni estilo de éxito, y una
  duración desconocida no se presenta como cero. Hoy los tipos no admiten esos
  nulos ni el estado (web/src/api.ts:260-263) y se imprime la salida
  incondicionalmente (web/src/components/JobsList.tsx:194). Se adaptarán esos
  lugares, los tipos de textos (web/src/i18n/types.ts:457,478) y ambos idiomas
  (web/src/i18n/locales/es.ts:536,554; web/src/i18n/locales/en.ts:536,554).
- **ADR-0004:** capacidad `jobs.unraid_user_scripts`.

### 7. «Ejecutar ahora», en el futuro

Un botón para lanzar desde Bitácora un script que ya existe en el servidor es una acción, y ADR-0012 exige para cualquier acción seis condiciones (lista
blanca en la configuración del agente, operación con nombre y sin parámetros libres, confirmación humana, registro de auditoría inmutable, segundo factor o
token aparte, y desactivada por defecto). ADR-0022 es el precedente de cómo cumplirlas. Si el propietario lo quiere, será un ADR propio; este no lo
diseña ni lo prepara.

### Fuera de alcance

Ejecutar, parar, crear, editar o borrar scripts; un terminal web; enviar registros o fragmentos de registro; notificar fuera del panel; cualquier host
que no sea Unraid. El evaluador cron y los estados de este ADR podrían servir más adelante para crontabs normales, pero eso exige su propio ADR (los
crontabs de usuario necesitan un helper, ADR-0030, y cron no deja rastro de las ejecuciones).

## Alternativas consideradas

- **No hacer nada: envolver cada script con `bitacora-run`.** Ya funciona y
  da el código de salida real. Se descarta como respuesta única: obliga a
  editar cada script, no muestra los scripts que no se han tocado, no dice que
  algo está «en ejecución» porque `bitacora-run` solo informa al terminar
  (ADR-0031, contexto), y el propietario pidió ver lo que ya tiene. Sigue
  siendo el complemento recomendado para los scripts cuyo resultado importa.
- **Leer el crontab generado en lugar de los ficheros del plugin.** Se
  descarta: `customSchedule.cron` solo contiene las programaciones `custom`
  (pkg:exec.php:151-152); `hourly`…`monthly` viven en `/etc/cron.<frecuencia>`
  como una llamada genérica a `startSchedule.php`, y `start`, `stop` y `boot`
  no están en cron. Además se pierden el nombre y la descripción, y cron no
  deja rastro de las ejecuciones.
- **Descubrimiento genérico de «cualquier cron».** Se descarta por ahora: en
  Unraid mostraría las líneas del plugin (`startCustom.php <ruta>`) en vez de
  los scripts, el cron de usuario exige un helper (ADR-0030) y cron no registra
  ni inicio ni resultado. Lo que se construye aquí (evaluador cron, estados)
  es reutilizable si un día se decide.
- **Usar el marcador `finished/` del plugin.** Se descarta: la página lo borra
  en cuanto lo ve (pkg:exec.php:90).
- **Enviar fragmentos del registro, con opción explícita.** Se descarta en
  este ADR: el registro es la salida del script y en Unraid es habitual que
  imprima rutas, nombres de recursos compartidos o credenciales; no hay
  saneado fiable (el mismo argumento que ADR-0033 aplica a `cmdline`). Si se
  quiere, necesita su propio ADR con límites y una advertencia.
- **Calcular la próxima ejecución cron en el hub.** Se descarta: el hub no
  sabe con certeza la zona horaria de cada host; el agente sí.
- **Usar `mtime` en lugar de los marcadores del registro.** Se descarta como
  fuente principal: el `mtime` del registro cambia con cada línea que escribe
  el script y no separa inicio de fin. Se usa solo como aproximación para las
  ejecuciones abortadas.

## Consecuencias

### Positivas

- Lo que el propietario mira hoy en la página del plugin aparece en Bitácora,
  para todos sus servidores Unraid, sin configurar nada y sin tocar los
  scripts.
- No hay modelo nuevo: el mismo panel, las mismas reglas de atraso y el mismo
  contador de atención que systemd y las declaraciones.
- El panel de trabajos programados deja de estar vacío en Unraid.
- El contenido de los scripts y sus registros no sale del servidor.

### Negativas

- El resultado real no se conoce; solo `bitacora-run` lo resuelve. Las
  ejecuciones en primer plano no dejan rastro y no se ven.
- Un script puede falsificar el marcador de fin; las fechas sin zona son
  ambiguas en la hora repetida del cambio de horario.
- Una ejecución con más de 64 KiB de salida puede perderse si no se vio el
  marcador; renombrar la carpeta separa su historial y un aborto cuenta como
  problema. Los márgenes genéricos pueden retrasar los avisos.
- Nombre, descripción y carpeta pueden revelar nombres internos a quienes
  tengan acceso al hub. Leer `/tmp` como root tiene el riesgo residual del punto 1.
- Se añade consumo a un agente fuera de presupuesto, un evaluador cron complejo
  y dependencia de un formato de terceros que puede cambiar sin aviso.
- Persiste la discrepancia con ADR-0005: si el agente deja de ser root en
  Unraid, necesitará un helper para leer `/boot`.

## Notas de implementación

- Orden sugerido: (1) enmiendas de modelo (`unknown`, `exit_code` opcional,
  `source`, `event_triggered`) con sus tests; (2) evaluador cron puro con
  tabla de casos, incluidos cambios de hora; (3) colector con ficheros de
  ejemplo en `testdata/` creados a mano (nunca copiados de un servidor real);
  (4) hub y panel; (5) medición de ADR-0024.
- Fixtures con nombres inventados, por ejemplo una carpeta
  `copia-fotos-nocturna` con descripción «Copia /mnt/user/fotos al disco
  externo» en un host `nas-ejemplo`.
- La versión del plugin leída es la `2025.06.21`. El colector debe tolerar que
  falten ficheros (`name`, `description`, `schedule.json`) y tratar cualquier
  otra forma como «no se puede leer», no como cero.
- Verificar en un Unraid real, antes de construir encima, los cuatro
  supuestos de los que depende el diseño: que los scripts corren como root,
  que `/tmp` está en memoria, que PHP usa la zona del sistema y qué
  abreviaturas cron acepta el cron de Unraid. [verificado por el propietario, 2026-12-31] root, sí
  (`crond` y emhttpd); `/tmp` está en rootfs; los marcadores van en la zona
  del host aunque el PHP de línea de órdenes use UTC por defecto; y solo hay en
  uso expresiones de cinco campos estándar, con un `crond` coherente con dcron.
  Qué abreviaturas aceptaría ese cron sigue sin comprobarse; el evaluador trata
  cualquier `@…` como «no entendida».

## Preguntas abiertas para el propietario

1. ¿Te vale ver «terminó, resultado desconocido» en todas las ejecuciones, o
   prefieres que se muestren solo «en ejecución» y «cuándo fue la última vez»,
   sin una columna de resultado?
2. Los scripts diarios, semanales y mensuales avisan con un margen de 2 h,
   6 h y 1 día. ¿Te parecen bien esos márgenes o quieres que se puedan cambiar
   por script?
3. Los scripts que solo corren al arrancar o parar el array no avisan nunca de
   atraso. ¿Quieres algún aviso para ellos (por ejemplo, «el array arrancó y
   este script no se ejecutó»)?
4. El nombre y la descripción de tus scripts pasarán a verse en el panel de
   Bitácora. ¿Hay algún servidor o script cuyo nombre no quieras que salga de
   la máquina? Si es así, ¿prefieres poder ocultar scripts concretos?
5. ¿Quieres que el aviso de atraso llegue también por notificación (correo,
   Telegram…)? Eso depende de una pieza común pendiente y se prioriza aparte.
6. ¿Quieres que más adelante se estudie el botón «ejecutar ahora» en un ADR
   propio, o lo descartamos?
7. ¿Hay scripts que lances a mano con «Run Script» y que esperes ver en
   Bitácora? Esos no dejan rastro y no aparecerán.
8. Si abortas un script a mano desde la página del plugin, ¿quieres que el
   servidor aparezca como «necesita atención» hasta la siguiente ejecución
   y que cuente como problema en el resumen de historial
   (internal/hubapi/fleet.go:258; web/src/overview.ts:186), o prefieres que un
   aborto manual no cuente como problema?

## Decisiones del propietario al aceptar (2026-12-30)

El propietario aceptó este ADR con las enmiendas propuestas a ADR-0030,
ADR-0031, ADR-0010 y ADR-0004. Respuestas a las preguntas abiertas:

1. **Resultado:** se muestra «terminó, resultado desconocido», pero el
   propietario lo acepta solo como estado provisional: quiere saber si cada
   script funcionó. La vía es que los scripts informen su resultado a través
   de `bitacora-run`; queda como trabajo de seguimiento, fuera de este ADR.
2. **Márgenes de atraso (2 h, 6 h, 1 día):** aceptados, fijos por ahora.
3. **Scripts de arranque o parada del array:** sin aviso en la primera
   versión.
4. **Ocultar scripts concretos:** no entra en la primera versión.
5. **Aviso de atraso por notificación:** sí, como trabajo aparte, cuando
   exista la pieza común.
6. **«Ejecutar ahora»:** el propietario quiere poder guardar scripts y
   ejecutarlos desde Bitácora en cualquier servidor, no solo en Unraid. Este
   ADR no lo decide ni lo autoriza: ADR-0012 sigue vigente y cualquier acción
   necesita su propio ADR con las condiciones que ADR-0012 exige.
7. **Ejecuciones lanzadas a mano:** no aparecen; limitación aceptada.
8. **Aborto manual:** no cuenta como problema ni marca el servidor como
   «necesita atención». Esta respuesta sustituye la elección de la sección
   de estados: la ejecución abortada desde el plugin se sigue registrando
   como `killed`, pero los contadores de atención de la flota y del resumen
   de historial no la cuentan cuando su origen es este descubrimiento.

## Adenda propuesta (pendiente de aceptación del propietario)

Esta sección no cambia ninguna decisión aceptada arriba. Recoge lo que la
implementación (parte 2) necesitó añadir fuera de la lista cerrada del punto 3
y un hueco que dejó sin construir, para que el propietario lo acepte o lo
rechace. Mientras no lo acepte, nada de esto se considera decidido.

**Ninguno de estos portadores lleva contenido del usuario**: solo valores de un
enumerado cerrado, que el hub valida a la entrada y descarta si no los conoce.
Nunca un nombre de script, una descripción, una ruta, un PID ni texto del
registro.

1. **Atributo de cabecera `degraded`** del inventario `unraid_user_script`.
   Es la única clave de cabecera; lista, separados por comas y ordenados, los
   motivos por los que un inventario publicado omitió entradas (punto 3 y
   punto 4, «capacidad degradada»). Valores cerrados:
   - `id_collision`: dos carpetas producen el mismo `id` tras sanear y
     truncar; se omite la segunda.
   - `invalid_id`: el nombre de una carpeta queda vacío tras sanear.
   - `too_many_scripts`: hay más de 200 carpetas de scripts; se omiten las
     que pasan del límite.
   El hub rechaza entero un inventario con cualquier otra clave de cabecera
   o cualquier otro valor, y solo almacena la clave `degraded`.
2. **Evento `unraid_user_scripts.read_failed`**, la «lectura fallida» del
   punto 2: el agente no publica inventario y emite este evento, con un único
   atributo `reason` de valores cerrados `scripts_dir_missing` |
   `scripts_dir_unreadable`. Se envía en la transición y se reenvía cada
   5 minutos mientras dure, para que el hub siga viendo la degradación.
3. **Estado `not_evaluated`**, solo del hub (no viaja desde el agente): la
   entrada no se juzga ni a tiempo ni atrasada porque aquello de lo que se
   calcularía no es fiable (inventario antiguo o degradado, carpeta o
   programación ilegible, expresión cron no entendida). Es el «sin cálculo de
   atraso» y «sin aviso de atraso» del punto 4 con nombre propio; no cuenta
   para la atención.
4. **Hueco sin construir: «omitido por array parado» y «omitido por
   paridad»** (punto 2, «Atraso y avisos»). No se implementan: el hub no
   recibe hoy el estado del array (arrancado, parado, comprobación de paridad
   en curso), así que no puede distinguir un atraso omitido de uno real. Frase
   propuesta para el punto 2: «Hasta que el host informe del estado del array
   (arrancado, parado, paridad en curso), un script con `arrayStarted` o
   `noParity` que no corrió se muestra atrasado como cualquier otro, con la
   nota de que el plugin lo salta en esos casos; el marcado "omitido por array
   parado" y "omitido por paridad" queda pendiente de esa fuente de datos».
