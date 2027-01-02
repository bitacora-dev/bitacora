# ADR-0037: Resultados reales de los scripts programados en todos los servidores mediante `bitacora-run`

- **Estado:** Propuesto
- **Fecha:** 2027-01-01

## Resumen para el propietario

- Quieres saber si tus tareas programadas funcionaron.
- En Linux, muchas ya muestran su resultado sin cambios.
- En Unraid, hoy no se guarda si terminaron bien o mal.
- Proponemos añadir una línea a cada tarea que quieras vigilar.
- Esa línea permite registrar el inicio y el resultado.
- Nadie vuelve a lanzar una tarea por un fallo del vigilante.
- El contenido y la salida de las tareas no salen del servidor.
- La comprobación previa puede tardar hasta 3 s, más 1 s para registrar el inicio.
- Si el vigilante se cae antes de arrancar la tarea, esta puede no ejecutarse ni repetirse; la comprobación puede retrasarla hasta 3 s, más 1 s para el registro inicial.

## Contexto

ADR-0034 (aceptado) muestra los scripts de Unraid en solo lectura y deja el resultado como «terminó, resultado desconocido»; el propietario lo aceptó solo
como estado provisional y pidió que los scripts informen a través de `bitacora-run`
(docs/adr/0034-scripts-de-usuario-de-unraid-como-trabajos-programados.md:628-631). La ejecución desde el panel se trata aparte, en ADR-0038 (pospuesto);
este documento **no** la necesita ni la prepara, y **no** enmienda ADR-0012.

Hechos comprobados en `development` (9e209ca67a24f6746c8511515e1fa21d5c1f4cb6):

| Hecho | Dónde |
|---|---|
| systemd ya da el resultado real: el colector lee `Result`, `ExecMainCode` y `ExecMainStatus` de cada invocación y construye un `Job` con estado, código y señal | internal/collector/systemd/jobs.go:89-122, 128-139; registrado en cmd/bitacora-agent/main.go:427-432 |
| Envolver unidades systemd con `bitacora-run` no es requisito y duplicaría ejecuciones | docs/adr/0031-descubrimiento-automatico-de-unidades-systemd.md:153-160, 180-182 |
| `bitacora-run` siempre ejecuta el comando y propaga su código, pero **solo informa al terminar**: no escribe nada antes de lanzar | cmd/bitacora-run/main.go:58-77, 85-107 |
| ADR-0010 pedía registrar el inicio; el código no lo hace | docs/adr/0010-modelo-job-y-bitacora-run.md:68; cmd/bitacora-run/main.go:61-75 |
| `execwrap` guarda en memoria **toda** la salida del script y la duplica por una tubería | internal/execwrap/execwrap.go:77-79, 111-112, 163-168 |
| La duración se calcula con la hora de pared: `.UTC()` descarta el reloj monotónico de Go, así que un cambio de hora la falsea | internal/execwrap/execwrap.go:81, 110; cmd/bitacora-run/job.go:31 |
| La entrega no bloquea: socket con 500 ms de límite y, si falla, un fichero en el spool (directorio de intercambio) | internal/jobwriter/jobwriter.go:35, 52-61; internal/spool/spool.go:52-92 |
| El agente no escucha aún en el socket: todo acaba en el spool, que el colector `job-spool` importa cada 5 s y borra tras guardarlo | internal/jobwriter/README.md:15-20, 39-40; cmd/bitacora-agent/main.go:420-423; internal/collector/jobspool/jobspool.go:93, 142 |
| El agente sustituye el `host_id` que traiga el fichero por el suyo | internal/collector/jobspool/jobspool.go:202-206 |
| El hub ya acepta un `Job` `running` y después el terminal con el mismo `id`, y no deja que otro host lo reescriba | internal/storage/jobs.go:114-137, 156-190; internal/storage/postgres_jobs.go:27 |
| `running` y `unknown` existen y se aceptan; falta el campo `unknown_reason` | internal/schema/job.go:13-26, 45-47 |
| El colector de ADR-0034 no existe aún en el código (búsqueda de `user.scripts` sin resultados) | — |
| El paquete de Unraid solo trae el agente (binario en el pendrive) y un script rc que lo arranca como root; **no incluye `bitacora-run`** | packaging/unraid/README.md:3-11; packaging/unraid/bitacora-agent.plg:7-18; packaging/unraid/rc.bitacora-agent:3-6, 17-18 |
| El plugin escribe `Script Starting`/`Script Finished` en `log.txt`, crea un marcador `running/` con el PID del proceso PHP y **no guarda el código de salida** | docs/adr/0034-…:145-173 |
| La lista blanca de `os/exec` ya incluye `cmd/bitacora-run` e `internal/execwrap` | scripts/ci/check-no-exec.sh:15-16 |

## Decisión

### 1. Vía soportada por plataforma

| Plataforma | Vía | Cambio para el propietario |
|---|---|---|
| Linux con systemd, trabajo con temporizador | Descubrimiento de ADR-0031 (ya funciona). **No** se envuelve con `bitacora-run`. | Ninguno |
| Linux, cron o trabajos sin systemd | `bitacora-run --job NOMBRE -- comando` en la línea de cron, como hoy, con el registro de inicio nuevo | Opcional, por trabajo |
| Unraid, User Scripts | Línea de guarda al principio del script (punto 3) | Una vez por script que quiera resultado |

### 2. Cambios en `bitacora-run` (paquetes Apache, ADR-0018)

- **Autochequeo nuevo:** `--self-check` debe devolver 0 solo si puede arrancar, sin E/S ni acceso al spool. Hoy no existe y `--job` es obligatorio (cmd/bitacora-run/main.go:36-53).
- **Campo nuevo `unknown_reason`:** añadirlo al esquema, ingestión y almacenamiento de SQLite y PostgreSQL; hoy no existe.

- **Registro de inicio antes de lanzar.** Escribe un `Job` `running` con su `id` definitivo y, al terminar, el terminal con el **mismo** `id`. Ambos
  usan el mismo nombre de fichero en el spool: si el agente aún no leyó el de inicio, el final lo sustituye. El hub ya cierra `running` → terminal.
- **Metadatos locales:** el inicio previo contiene PID e instante de arranque del wrapper y `boot_id`. Tras crear el hijo se escribe un segundo registro solo de metadatos, correlacionado por `id`, con PID e instante de arranque del hijo; su escritura tiene límite de 1 s y nunca espera al agente. Si solo llega el primero, no se presupone que el hijo existe ni que sigue vivo. Los metadatos no salen del host. Se guarda aparte como `<id>.meta`, nunca como `.json`: los agentes antiguos omiten ficheros sin ese sufijo (internal/collector/jobspool/jobspool.go:104-110) y siguen leyendo el `Job`, sin vigilancia de identidad del hijo. El agente nuevo lee ese fichero local; no sustituye el inicio ni el final.
- **Nada de informar puede retrasar el script:** el registro de inicio corre con un límite total de 1 s; si no termina, se lanza el script igualmente y
  el intento se abandona. El registro final tiene 2 s; pasado ese tiempo, `bitacora-run` sale con el código del script aunque no haya escrito nada.
- **Modo User Scripts** (`--unraid-user-script NOMBRE`): el script hereda directamente la salida estándar y de errores del wrapper (mismo descriptor, sin
  tubería ni copia en memoria), así que su salida llega a `log.txt` byte a byte como hoy; no hay extracción de estadísticas. Se pone en el entorno del
  script una única variable, `BITACORA_RUN=1`, que evita que la guarda se vuelva a envolver; la guarda la elimina después de comprobarla, antes de ejecutar el cuerpo, para que los scripts anidados puedan informar. Hereda también stdin, entorno, directorio de trabajo y umask; conserva el código de salida. Hoy stdin no se asigna (internal/execwrap/execwrap.go:75-79) y el hijo recibe `/dev/null`: esto debe cambiar.
- En este modo reenvía al hijo todas las señales capturables recibidas en el PID original, incluidas SIGINT, SIGTERM, SIGHUP, SIGQUIT, SIGUSR1, SIGUSR2, SIGTSTP y SIGCONT, sin convertirlas ni enviar SIGKILL por iniciativa propia; `--timeout` queda desactivado aunque tarde en limpiar. SIGKILL y SIGSTOP no son capturables. Espera al hijo y propaga su terminación. Hoy SIGINT/SIGTERM cancelan el contexto (cmd/bitacora-run/main.go:58-64) y `execwrap` envía SIGTERM y después SIGKILL tras la gracia (internal/execwrap/execwrap.go:118-134); el modo nuevo debe evitar esa escalada.
- **Duración con reloj monotónico**; `started_at` y `finished_at` siguen siendo hora de pared. Un cambio de hora no produce duraciones negativas.
- Sin escucha de red ni de socket, sin lectura de nada que venga del agente o del hub: solo lanza su propia línea de comandos y escribe en el spool.

### 3. Unraid en concreto

**Paquete.** El plugin añade `bitacora-run` junto al agente en `/boot/config/plugins/bitacora-agent/` (el pendrive FAT, que sobrevive a reinicios) y en
cada arranque lo copia a `/usr/local/bin/bitacora-run`, `root:root 0755`, en la raíz en memoria, porque FAT no guarda propietario ni permisos Unix. El
spool queda en `/var/lib/bitacora/spool/jobs`, en memoria, creado `root 0700` (en Unraid el agente es root, no hace falta grupo). Lo que no se haya
importado se pierde al reiniciar; también se pierden `log.txt` y los marcadores del plugin, que viven en `/tmp` (docs/adr/0034-…:157-160).

**El cambio de una vez.** Justo debajo de la primera línea del script (nombres inventados):

```bash
#!/bin/bash
if [ -z "${BITACORA_RUN:-}" ] && [ -x /usr/local/bin/bitacora-run ] && [ -f "$0" ] && command -v timeout >/dev/null 2>&1 && timeout -k 1 2 /usr/local/bin/bitacora-run --self-check >/dev/null 2>&1; then _bitacora_dir=${0%/*}; _bitacora_name=${_bitacora_dir##*/}; shopt -s execfail; exec /usr/local/bin/bitacora-run --unraid-user-script "$_bitacora_name" -- /bin/bash "$0" "$@"; shopt -u execfail; unset _bitacora_dir _bitacora_name; fi; unset BITACORA_RUN
# ... el resto del script, sin cambios ...
```

La vía soportada exige scripts Bash con `#!/bin/bash`; los demás no se modifican y el panel mantiene el resultado desconocido de ADR-0034. La guarda obtiene el nombre de la carpeta de `$0`; con una invocación relativa como `./script` o `bash script` obtiene otro nombre y no se empareja con el registro del plugin. Para emparejar se requiere la ruta absoluta. Si el plugin usa una copia con otro nombre, puede haber dos entradas: esa ruta es un supuesto que debe verificarse. En cada ejecución comprueba el binario con `--self-check` con 2 s de plazo y 1 s adicional antes de SIGKILL, antes de `exec`: cuesta un proceso adicional por ejecución. Se asume que `timeout` está disponible; si falta, falla el autochequeo o agota el plazo, se omite el wrapper y corre el script original. El autochequeo de instalación no cubre daños posteriores ni detecta toda sustitución maliciosa. `execfail` permite seguir si `exec` devuelve error; daño entre chequeo y `exec`, o un fallo del wrapper tras `exec`, aún pueden impedir el arranque. Nadie lo reintenta. Para deshacerlo se borra la línea. `/bin/bash "$0"` no depende del permiso de ejecución de la copia; el plugin conserva sus marcadores y registro.

**Un solo trabajo en el panel.** El agente empareja cada ejecución envuelta con la que ADR-0034 deduce del `log.txt`: misma carpeta, y el inicio envuelto
cae entre 2 s antes y 30 s después de `Script Starting` (mismo reloj del host). El emparejamiento es uno a uno y en orden, para ejecuciones solapadas. Un salto de reloj o una ejecución manual dentro de la ventana puede provocar un emparejamiento incorrecto o una entrada duplicada; no se presenta esa asociación como certeza.
Si hay pareja, solo sale el `Job` envuelto; el deducido no se emite. Una ejecución del registro sin pareja se retiene hasta 2 minutos después de su
`Script Finished` antes de emitirse como «resultado desconocido», por si el registro envuelto llega tarde por el spool. El agente guarda las últimas
4 ejecuciones envueltas por script (máximo 200 scripts) en su estado local, para no duplicar tras reiniciarse. Se hace en el agente y no en el hub
para que una ejecución nunca viaje dos veces. Ejecuciones envueltas sin línea en el registro (lanzadas a mano en primer plano o desde una terminal)
aparecen igualmente con su resultado: se propone modificar la respuesta 7 del propietario en ADR-0034 (docs/adr/0034-scripts-de-usuario-de-unraid-como-trabajos-programados.md:642), que las dejaba fuera; esa modificación solo entra en vigor al aceptarse este ADR.

**Scripts sin la línea:** siguen como decide ADR-0034, «terminó, resultado desconocido», y, por decisión de este ADR, no cuentan como problema.

### 4. Privilegios

En Unraid el agente ya corre como root (packaging/unraid/rc.bitacora-agent:18) y los scripts también (docs/adr/0034-…:188-191, supuesto de ese ADR). El wrapper corre con el
usuario del script, no abre puertos, no recibe órdenes y solo escribe en el spool: no da a nadie, ni al hub ni al agente, una forma de ejecutar nada.
El único efecto nuevo es que un proceso root ya presente puede falsificar un resultado escribiendo en el spool; quien es root ya controla el host, así
que no empeora. En Linux con systemd el spool sigue como `root:bitacora 2770` (internal/jobwriter/README.md:27-30): cualquier miembro del grupo `bitacora` ya puede escribir y falsificar un resultado.

### 5. Campos que salen del host, lista cerrada

`Job`: `id`, `job_name` (el nombre de la carpeta saneado como en ADR-0034), `host_id` (el del agente), `started_at`, `finished_at`, `duration_seconds`,
`status`, `exit_code`, `signal`, `trigger` (`unraid-user-scripts-wrapped`, `cron`, `manual` o `systemd`) y `unknown_reason` (punto 6). En modo User
Scripts, `stats` va vacío. Confirmación periódica de ejecuciones en curso: solo la lista de `id` (máximo 64). **No salen nunca:** cuerpo del script,
argumentos, salida, rutas, PID, instante de arranque del proceso ni `boot_id`. **No se permite línea de resultado**, ni opcional: la salida de un script
puede contener secretos, y un texto libre elegido por el script rompería la lista cerrada. Añadir un campo exige enmendar este ADR.

### 6. Modos de fallo y continuidad

Regla del propietario (2027-01-01): **el script siempre tiene prioridad y Bitácora nunca lanza un script por segunda vez**, ni el wrapper, ni el agente,
ni el hub. Esta prioridad no se garantiza ante las ventanas de fallo del wrapper o corte de luz descritas abajo. Si el wrapper muere cerca del inicio, no se reintenta nada. Ejecutar dos veces una copia o una sincronización es peor que no saber su resultado.

| Caso | Qué pasa con el script | Qué muestra el panel |
|---|---|---|
| Falta `bitacora-run` o el paquete está desinstalado | La guarda no hace nada; corre como hoy | «Terminó, resultado desconocido» (ADR-0034) |
| Agente parado | Corre; los registros esperan en el spool | Resultado real cuando el agente vuelve |
| Spool lleno o sin permiso de escritura | Corre; inicio y fin se abandonan en su límite de tiempo | Sin registro envuelto: el deducido del `log.txt` |
| Se escribió el inicio pero no el final (disco lleno al terminar) | Ya terminó con su código | «No se pudo saber» (ver abajo) |
| Cambio de hora durante la ejecución | Corre | Duración correcta (monotónica) |
| Wrapper muerto antes de lanzar el hijo (`SIGKILL`, falta de memoria o corte de luz) | El script no se lanza; nadie lo reintenta | Sin resultado envuelto; el registro del plugin puede indicar el intento |
| Wrapper muerto a mitad (`kill -9`, falta de memoria) | El script sigue hasta terminar; nadie lo relanza | En curso mientras el script viva; después, «no se pudo saber» |
| El servidor se reinicia o se apaga | Lo que decida el sistema | «No se pudo saber» |
| Binario ausente, no ejecutable, truncado o inválido; autochequeo falla o agota el plazo; falta `timeout` | La guarda ejecuta el script original | El deducido del registro |
| Daño después del chequeo o wrapper falla tras `exec` antes de lanzar el hijo | Puede no correr; nadie lo reintenta | Nada del envoltorio; el deducido del registro |

**Lo que se garantiza:** el autochequeo puede retrasar el lanzamiento hasta 3 s si se cuelga, más hasta 1 s para el registro de inicio; el registro final tiene un límite de 2 s; ningún fallo al informar cambia el código de
salida (cmd/bitacora-run/main.go:80-107); sin binario o sin `timeout`, la guarda ejecuta el script original. **Lo que no:** continuidad ante la muerte o fallo arbitrario del propio proceso
`bitacora-run` antes de lanzar el hijo, ni ante un corte eléctrico. El chequeo limitado antes de cada `exec` reduce daños posteriores, pero no evita cambios entre chequeo y ejecución ni fallos del wrapper. Además, la instalación ejecuta `bitacora-run --self-check` tras copiar el binario y, si falla, no lo
deja en `/usr/local/bin`, de modo que la guarda no lo usa.

**«Desconocido» es el último recurso.** El agente vigila cada inicio sin final: si el `boot_id` cambió, el servidor se reinició; si el PID del wrapper ya no existe o su instante de arranque no coincide, el wrapper murió. El PID del hijo, su instante de arranque y el mismo `boot_id` permiten comprobar por separado si el script sigue vivo sin confundir un PID reutilizado; mientras viva se muestra en curso. Si no se pudo registrar la identidad del hijo, no se afirma que siga vivo y, tras la espera, se indica que no se pudo saber el resultado. Antes de rendirse espera 2 minutos por si el final llega por el spool. En Unraid usa el
`log.txt` como segunda fuente: un `Script Finished` emparejado da al menos la hora real de fin. Si el estado local del agente se pierde (en Unraid,
al reiniciar), el hub cierra como desconocido un `running` envuelto que un agente conectado deja de confirmar durante 10 minutos. Conectado significa que el hub recibe confirmaciones autenticadas periódicas del mismo host; el tiempo desconectado no cuenta. Por tanto, si el agente está desconectado, el estado permanece en curso hasta recuperar conexión y evidencia. Si después llega un final real válido del mismo host y `id`, sustituye únicamente el `unknown` producido por este plazo del hub; ningún otro estado terminal se reabre. Esto exige cambiar SQLite y PostgreSQL: hoy el estado terminal es definitivo (internal/storage/jobs.go:130-134, 156-190; internal/storage/postgres_jobs.go:27). Nunca se muestra ni
se cuenta como éxito. Los únicos casos en que el panel dice que no pudo saberlo:

| `unknown_reason` | ES | EN |
|---|---|---|
| `watcher_stopped` | «No se pudo saber el resultado: el programa que vigilaba el script se detuvo antes de que terminara.» | "The result could not be determined: the program watching the script stopped before it finished." |
| `host_restarted` | «No se pudo saber el resultado: el servidor se reinició o se apagó durante la ejecución.» | "The result could not be determined: the server restarted or shut down during the run." |
| `result_not_saved` | «No se pudo saber el resultado: el servidor no pudo guardar cómo terminó.» | "The result could not be determined: the server could not save how it ended." |

Un «no se pudo saber» de un script envuelto cuenta como «necesita atención», porque algo se rompió; uno sin envolver no, por decisión de este ADR; la respuesta 8 de ADR-0034 trata los abortos manuales (docs/adr/0034-scripts-de-usuario-de-unraid-como-trabajos-programados.md:643-646).

### 7. Presupuesto (ADR-0024)

El agente ya supera el límite medido (docs/adr/0024-…:13-17); esto no puede sumar de forma apreciable. Coste nuevo del agente: una tabla de hasta 64
inicios abiertos, hasta dos lecturas de `/proc/<pid>/stat` por entrada cada 30 s, el anillo de 800 ejecuciones del punto 3 y la confirmación de `id` cada
60 s. El wrapper no es el agente, pero en modo User Scripts deja de guardar la salida en memoria. La implementación mide RSS y CPU del agente con 64
inicios abiertos y lo aporta como exige ADR-0024.

## Alternativas consideradas

- **Mover el cuerpo a otro fichero y dejar en el plugin solo `exec bitacora-run …`.** Descartada: cambio más grande para el propietario, y si falta el
  binario el script deja de ejecutarse.
- **Que el script informe con `trap` al salir, sin wrapper.** Descartada: más líneas en cada script, no ve los `kill -9` y se lleva mal con `set -e`.
- **Leer el código de salida de otro sitio de Unraid.** No existe: el plugin no lo guarda (docs/adr/0034-…:170-173).
- **Deduplicar en el hub.** Descartada: la ejecución viajaría dos veces y el hub tendría que adivinar con datos de dos fuentes.
- **Enviar una línea final de resultado.** Descartada en el punto 5.

## Consecuencias

### Positivas

- Resultado real (éxito, fallo, código, duración) en todos los servidores, con «en curso» también para `bitacora-run`.
- Sin ningún poder nuevo: solo informar. ADR-0012 sigue intacto.

### Negativas

- Hay que editar cada script de Unraid una vez, y cada script nuevo nace sin resultado hasta que se edite.
- Un vigilante que arranca y muere antes de lanzar el hijo puede impedir que el script arranque; no se reintenta.
- En Unraid, lo que no llegó al hub antes de un reinicio se pierde.
- Más piezas: emparejamiento, vigilancia de inicios abiertos y confirmación periódica.

## Comprobado frente a supuesto

| Supuesto (nadie ha accedido a los servidores del propietario) | Comprobación de solo lectura en el Unraid real |
|---|---|
| El plugin lanza el script desde un fichero, de modo que `$0` es su ruta | `grep -n 'exec\|script' /usr/local/emhttp/plugins/user.scripts/startBackground.php` |
| Los scripts son de bash | `head -n 1 /boot/config/plugins/user.scripts/scripts/*/script` |
| `/boot` es FAT y la raíz vive en memoria | `mount \| grep -E ' / \| /boot '` y `df -h / /var/lib /tmp` |
| Abortar desde la página mata también el hijo del wrapper | `sed -n 110,135p /usr/local/emhttp/plugins/user.scripts/exec.php` |
| Los plugins se instalan antes de los scripts de arranque del array | `ls -l /boot/config/plugins/*.plg` y revisar el orden en el syslog del último arranque |
| `boot_id` disponible | `cat /proc/sys/kernel/random/boot_id` |

## Notas de implementación

**Pruebas antes del código:** inicio escrito antes de lanzar; inicio o final colgados sin retrasar más de 1 s / 2 s; código y señales propagados; stdin, stdout, stderr, entorno, directorio y umask heredados; captura de SIGTERM con limpieza superior a 5 s sin SIGKILL, reenvío de señales capturables y `--timeout` desactivado; guarda sin binario, no ejecutable, vacío, ELF inválido o truncado con cabecera válida, texto, autochequeo colgado, sin `timeout`, con variable puesta y sin fichero; daño entre comprobación y exec; scripts anidados; el wrapper establece `BITACORA_RUN=1`; registro de identidad del hijo ausente y lectura por agentes antiguos; caída antes del hijo sin relanzamiento; identidad y vida del hijo tras caída del wrapper; duración con reloj falso que salta;
wrapper matado con `SIGKILL` → `watcher_stopped`; `boot_id` distinto → `host_restarted`; final no escrito → `result_not_saved`; emparejamiento con
registro, sin registro, solo registro y solapadas; reinicio del agente sin duplicar; cierre del hub por falta de confirmación y sustitución exclusiva del `unknown` por plazo ante resultado real tardío en SQLite y PostgreSQL;
textos EN/ES; ningún campo fuera de la lista cerrada; medición de presupuesto.
No se puede probar automáticamente: el comportamiento real del plugin, del pendrive y de abortar en un Unraid de verdad.

**Guion manual del propietario:** (1) ejecutar las comprobaciones de la tabla anterior y enviar el resultado; (2) instalar la versión nueva del plugin;
(3) crear un script de prueba `prueba-bitacora` que imprima algo y termine con `exit 3`, añadir la línea y lanzarlo en segundo plano: el panel debe
mostrar un solo trabajo, fallido, código 3, y `log.txt` la salida de siempre; (4) cambiar a `exit 0` y repetir: éxito; (5) borrar
`/usr/local/bin/bitacora-run` y repetir: el script corre y el panel dice «resultado desconocido»; (6) lanzar uno con `sleep 300`, abortarlo desde la
página y confirmar que el proceso desaparece; (7) reiniciar con uno en curso: el panel dice que no pudo saberlo.

## Preguntas abiertas para el propietario

1. ¿Te parece aceptable añadir una vez una línea al principio de cada script de Unraid cuyo resultado quieras saber?
2. Si el programa que vigila el guion se cae a mitad, Bitácora no vuelve a lanzarlo y dice que no pudo saber el resultado: ¿de acuerdo?
3. Aunque se comprueba el vigilante antes de usarlo, si se rompe después de la comprobación o se cae justo antes de iniciar la tarea, esta puede no arrancar y no se repite: ¿estás de acuerdo?
4. ¿Quieres que «no se pudo saber» en un script con la línea cuente como «necesita atención»?
5. Si lanzas a mano un script con la línea, también aparecerá con su resultado: ¿te parece bien?
6. ¿En qué servidor quieres hacer primero la prueba manual?
