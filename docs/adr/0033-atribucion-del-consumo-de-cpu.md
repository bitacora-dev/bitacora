# ADR-0033: Atribución del consumo de CPU por consumidor

- **Estado:** Propuesto
- **Fecha:** 2026-12-19

## Contexto

### El caso que lo motiva

El 2026-12-19 un host de producción con 32 CPU lógicas mostró en el panel un
99 % de CPU y una carga media de 86. Para saber por qué, el propietario tuvo
que pedir a alguien con acceso por shell que lo mirase. La respuesta: varios
servicios systemd de ejecutores de CI, todos de un mismo usuario de sistema,
estaban corriendo en paralelo baterías de tests, una comprobación de tipos, la
compilación de un framework y la compresión de una caché. Según esa
investigación manual sumaban unos 33 núcleos. Todo lo demás junto usaba menos
de medio núcleo y los contenedores, 0,10 núcleos.

El panel no podía decir nada de esto:

- La celda «Procesador» de la banda de KPI mostraba `bandNoContext` («Sin
  datos de contexto reportados», `web/src/components/ConstantsBand.tsx`): su
  contexto solo admite temperatura y potencia.
- El panel por núcleo mostraba todos los núcleos en rojo, que confirma el
  síntoma sin explicarlo.
- El panel de contenedores mostraba, correctamente, que los contenedores
  **no** eran la causa. El propietario no tenía cómo pasar de ahí a la
  pregunta «entonces, ¿quién es?».

Objetivo de producto: cuando la CPU está ocupada, el panel responde «quién la
está consumiendo» de un vistazo, en un teléfono y sin acceso por shell. Es el
objetivo declarado del proyecto (ADR-0012: «no tener que entrar por SSH para
entender qué pasa»).

### Lo que ya existe

- El colector `cpu` emite `bitacora_cpu_usage_ratio{cpu="total"|"<n>"}` a
  partir de `/proc/stat`: cuánto, pero no quién.
- El colector `docker` lee `usage_usec` de
  `/sys/fs/cgroup/system.slice/docker-<id>.scope/cpu.stat` y emite
  `bitacora_container_cpu_seconds_total`. El hub lo convierte en
  `cpu_cores_used`, en fracciones de una CPU lógica (`ContainerSeries`,
  `VMSeries` en `internal/hubapi/summary.go`). Es el patrón de lectura de
  cgroup v2 que ADR-0005 ya autoriza sin privilegio.
- El colector `systemd` (ADR-0031) ya publica como inventario las unidades de
  servicio con su nombre, y su reconocedor de ejecutores de GitHub Actions ya
  lee `cgroup.procs` de la unidad y `/proc/<pid>/comm` con límites de lectura
  (`internal/collector/systemd/recognizer.go`). Los nombres de unidad de
  sistema ya salen del host.
- El modelo `Inventory` (ADR-0015) se guarda en la capa relacional como última
  foto por `(host_id, kind)` (`internal/storage/inventory.go`).
- El detector de capacidades marca `container.cgroupv2` como disponible solo
  si existe `/sys/fs/cgroup/cgroup.controllers`, es decir, si
  `/sys/fs/cgroup` es la jerarquía unificada (`internal/capabilities/detect.go`).
  Un host v1 o híbrido ya se reporta sin esa capacidad.

### Hechos verificados sobre las interfaces del kernel

Cada afirmación lleva su fuente en la sección «Fuentes». Las verificaciones
locales se hicieron el 2026-12-19 en el host de los workers (Linux
6.8.0-151-generic, x86_64, 30 CPU lógicas en línea, `/sys/fs/cgroup` de tipo
`cgroup2fs`, `/proc` montado sin `hidepid`), como usuario sin privilegios.

1. **`cpu.stat` de cgroup v2** es un fichero plano de solo lectura que «existe
   tanto si el controlador está habilitado como si no». Siempre informa
   `usage_usec`, `user_usec` y `system_usec`, que «contabilizan todos los
   procesos de la cgroup, incluidos los de cgroups descendientes». Las
   duraciones van en microsegundos [cgroup-v2, «CPU Interface Files»]. Por
   tanto no depende de que el operador active `CPUAccounting=` ni el
   controlador `cpu`. En el host de verificación el fichero tiene modo
   `0444` y existe también en la cgroup raíz.
2. **Los procesos que ya terminaron siguen contados.** `usage_usec` es un
   acumulado de la cgroup. Comprobación local: cuatro procesos que quemaron
   CPU 0,5 s cada uno y terminaron hicieron subir `usage_usec` de su cgroup en
   2 038 352 µs, leído con todos ellos ya finalizados. Esto es lo que una
   exploración de `/proc` no puede dar (punto 5).
3. **`cgroup.procs`** lista los PID de la cgroup, sin orden y con posibles
   repeticiones [cgroup-v2, «Core Interface Files»]. Este ADR no lo necesita
   para atribuir: el acumulado de `cpu.stat` ya incluye a todos los procesos.
4. **`/proc/<pid>/stat`**: campo 2 `comm` (nombre del ejecutable, truncado a
   15 bytes más el nulo), 14 `utime` y 15 `stime` (tiempo planificado en modo
   usuario y núcleo, en ticks de reloj), 16 `cutime` y 17 `cstime` (lo mismo
   para los hijos **ya esperados**), 22 `starttime`. Los campos marcados
   `[PT]` (direcciones de pila y código, `wchan`, `exit_code`, entre otros)
   valen 0 si una comprobación `PTRACE_MODE_READ_FSCREDS` lo deniega; `utime`,
   `stime` y `comm` no están marcados [proc_pid_stat(5)]. Localmente
   `/proc/1/stat` es `0444` y legible por un usuario sin privilegios.
5. **Un proceso que vive menos que el intervalo no aparece en ninguna
   exploración de `/proc`**, y su tiempo solo se suma a `cutime`/`cstime` de su
   padre cuando este lo espera [proc_pid_stat(5), campos 16 y 17]. En una
   compilación con miles de procesos cortos, eso atribuye el consumo al
   proceso padre (`make`, `bash`, `node`), o a nadie si el padre tampoco se
   observa.
6. **`/proc/<pid>/cmdline`** contiene la línea de órdenes completa y es,
   literalmente, «la línea de órdenes que el proceso quiere que veas»: el
   proceso puede reescribirla [proc_pid_cmdline(5)]. Localmente es `0444`.
   **`/proc/<pid>/environ`** exige `PTRACE_MODE_READ_FSCREDS`
   [proc_pid_environ(5)]; localmente es `0400` y la lectura sobre el PID 1
   fue denegada.
7. **`comm` lo elige el propio proceso**: cualquier hilo puede cambiarlo
   escribiendo en `/proc/self/task/<tid>/comm` o con `prctl(PR_SET_NAME)`, y se
   trunca a 15 bytes [proc_pid_comm(5)].
8. **`hidepid`**: con `hidepid=noaccess` (1) un usuario no accede a ningún
   `/proc/<pid>/` ajeno y `cmdline`, `sched*` y `status` quedan protegidos; con
   `hidepid=invisible` (2) esos directorios ni siquiera aparecen; con
   `hidepid=ptraceable` (4) solo aparecen los que el llamante puede trazar.
   `gid=` nombra un grupo exento [proc.rst, «4.1 Mount options»]. `hidepid` no
   afecta a `/sys/fs/cgroup`.
9. **`ProtectProc=`** de systemd aplica `hidepid` a la instancia de `procfs`
   de una unidad concreta; no afecta a root y requiere `User=` [systemd.exec(5),
   `ProtectProc=`]. La unidad `packaging/systemd/bitacora-agent.service` no lo
   fija hoy.
10. **cgroup v1** expone el acumulado en `cpuacct.usage` (nanosegundos) y el
    reparto usuario/núcleo en `cpuacct.stat`, por grupo y con los hijos
    acumulados [cgroup-v1/cpuacct.rst]. Es otra ruta, otro formato y otra
    unidad de tiempo.

## Decisión

Se decide una sola cosa: **cómo el agente informa de quién consume la CPU**.
Se desglosa en las siete preguntas que hay que responder para poder
implementarla. Cada una lleva alternativas, compromisos y una recomendación. La
recomendación de cada apartado es la decisión propuesta.

### 1. Unidad de atribución

| Opción | Cómo | Qué habría mostrado en el caso real | Compromisos |
|---|---|---|---|
| **(a) Por cgroup v2** (unidad, slice o scope de systemd) | Leer `cpu.stat` de las cgroups hasta una profundidad acotada y derivar núcleos de la diferencia de `usage_usec` entre ciclos. | Los servicios `actions.runner.*` como consumidores principales, sumando prácticamente toda la máquina; el resto por debajo de medio núcleo; los `docker-<id>.scope`, 0,10. Con el reconocedor de ADR-0031, además, «ejecutor de GitHub Actions, ocupado». **Habría respondido la pregunta.** | Barato y acotado (punto 3). Cuenta procesos de vida corta (hecho 2). No dice qué programa dentro de la unidad. En sistemas sin systemd los nombres de cgroup son los que ponga quien las cree. |
| **(b) Por usuario de sistema** | Sumar `utime + stime` de `/proc/<pid>/stat` por UID del propietario de `/proc/<pid>`. En `user.slice` sale gratis de `user-<uid>.slice`. | «El usuario de los ejecutores: casi toda la máquina». Dice quién, no qué. | Exige recorrer `/proc` y hereda sus límites (hechos 5 y 8). Con varios servicios bajo el mismo usuario no los distingue. |
| **(c) Por proceso o grupo de procesos** (solo `comm`) | Recorrer `/proc`, agrupar por `comm`. | «`node`, `tsc`, `go`, `zstd`…» con cifras infravaloradas: los procesos de vida corta se pierden o se cargan a su padre (hecho 5). Dice qué, no de quién ni por qué. | El más caro y el más impreciso justo en el caso real. Es el único que funciona sin cgroups. |
| **(d) Combinación**: árbol de cgroups primero, procesos solo para el resto | (a) siempre; (c) solo para explicar lo que (a) no atribuye o en hosts sin cgroup v2. | Lo de (a), y para el «resto» algo como «`kworker`, `ksoftirqd`». | Coste de (c) acotado al residuo; complejidad de dos fuentes en un solo modelo. |

**Recomendación:** (a) en la primera versión; (d) como camino posterior.

- El agente lee `cpu.stat` de la cgroup raíz y de sus descendientes hasta
  **profundidad 2** (`system.slice/<unidad>`, `user.slice/user-<uid>.slice`,
  `machine.slice/<scope>`, `init.scope`). No baja de `user-<uid>.slice`: los
  nombres de unidades de usuario los elige cada usuario (ver punto 2), y
  ADR-0031 ya deja las unidades de usuario fuera de alcance.
- Una cgroup con hijos se informa por sus hijos y por su propio residuo, nunca
  sumada dos veces: el acumulado de un padre incluye a sus descendientes
  (hecho 1).
- `docker-<id>.scope` se identifica como contenedor por su ID truncado a 12
  caracteres (ADR-0006), y el hub lo cruza con el nombre del inventario
  `docker_container`. El agente no consulta otra vez el proxy de Docker.
- El usuario de `user.slice` sale del nombre `user-<uid>.slice`, sin recorrer
  `/proc`. La opción (b) para servicios de sistema no entra en la primera
  versión (ver «Preguntas abiertas»).
- **cgroup v1 o híbrido:** la primera versión no lo implementa. El host se
  declara sin la capacidad (punto 5) con el motivo «cgroup v2 unificado no
  montado». Leer `cpuacct` es otra ruta y otro formato (hecho 10), y el parque
  conocido tiene la jerarquía unificada salvo lo que haya que verificar en
  UnRaid.
- **UnRaid (sin systemd):** no se decide por plataforma (ADR-0004). Si el host
  monta cgroup v2 unificado, el colector funciona igual y muestra los nombres
  de cgroup tal cual, con `kind = "cgroup"`. Si no lo monta, aplica el punto
  anterior. Qué jerarquía usa UnRaid hoy **no está verificado**: es una
  pregunta abierta, no un supuesto.

### 2. Privacidad y seguridad

Las líneas de órdenes contienen secretos con frecuencia (tokens, contraseñas,
URL con credenciales), y el proceso puede reescribirlas (hecho 6). El entorno
también los contiene. Se decide una **lista cerrada** de campos que pueden
salir del host. Cualquier campo nuevo exige enmendar este ADR.

**Pueden salir del host**, por consumidor:

| Campo | Origen | Notas |
|---|---|---|
| `id` | ruta de la cgroup relativa a la raíz, profundidad ≤ 2 | Máximo 255 bytes. Saneado como entrada no confiable (ADR-0005): bytes de control y secuencias de escape fuera. |
| `kind` | enumerado cerrado | `systemd_unit`, `systemd_slice`, `user_slice`, `container`, `vm`, `cgroup`. Y en el camino posterior de (d), `process_group`. |
| `uid` | número de `user-<uid>.slice` | Solo para `user_slice`. |
| `user_name` | campo `pw_name` de `/etc/passwd` para ese UID | Nunca el campo GECOS: suele llevar nombre real, teléfono o despacho, que son datos personales. |
| `container_id` | 12 caracteres del ID del scope | Igual que ADR-0006. |
| `cores`, `user_cores`, `system_cores` | diferencia de `usage_usec`, `user_usec`, `system_usec` | Números. |
| `comm` | campo 2 de `/proc/<pid>/stat` | **Solo** en el camino posterior de (d), agrupado. Sin PID. |

**No salen nunca:** `cmdline`, `environ`, `cwd`, `exe` ni ninguna ruta de
ejecutable, descriptores de fichero, argumentos, nombres de cgroup por debajo
de la profundidad 2, GECOS, PID como identidad, direcciones de red.

Riesgo residual, dicho sin rodeos: los nombres de unidad y `comm` los elige
quien crea la unidad o el propio proceso (hecho 7). Ninguno está pensado para
transportar secretos, pero ninguno es imposible de abusar. Se acepta por tres
motivos:

1. Crear una unidad de sistema exige privilegios, y su nombre ya sale del host
   por ADR-0031.
2. `comm` está limitado a 15 bytes, es visible para cualquier usuario local
   con `ps`, y ya sale del host en el `subject.name` de los eventos de ADR-0006
   (`kernel.segfault`) y en ADR-0011.
3. Cortar en `user-<uid>.slice` impide que un usuario sin privilegios publique
   nombres arbitrarios a través de sus unidades de usuario.

Encaje con los ADR existentes:

- **ADR-0005.** Leer `/sys/fs/cgroup/**` y `/proc` está en su matriz «sin
  privilegio». No se añade ningún grupo ni capacidad al usuario `bitacora`. En
  particular, **no** se le hace miembro del `gid=` de un montaje con `hidepid`:
  sería ampliar su privilegio para ver procesos ajenos. Con `hidepid`, la
  primera versión no se ve afectada porque no lee `/proc` (hecho 8). El camino
  posterior (c) se marca con cobertura parcial, no se inventa.
- **ADR-0012.** Solo lectura de ficheros: ningún `exec`, ningún comando,
  ninguna escritura fuera de `/var/lib/bitacora`. Nada de lo observado dispara
  una acción (ver punto 7). El paquete nuevo no entra en la lista blanca de
  `scripts/ci/check-no-exec.sh`.
- **ADR-0015.** Ese ADR ya aceptó publicar usuarios con su nombre de
  `/etc/passwd`. Aquí se publica `pw_name` también de cuentas de sistema que
  ADR-0015 excluía por relevancia, no por privacidad. Se deja como pregunta
  abierta por si el propietario prefiere solo el UID.

### 3. Coste

Presupuesto (ADR-0001, ADR-0024): **≤ 60 MiB RSS y ≤ 2 % de un core** para el
agente entero. ADR-0024 ya documenta un exceso de RSS (72,6 MiB estable,
84,1 MiB de pico). Este colector no puede usarse para normalizarlo.

**Muestreo.** Un colector `cpuconsumers` en la clase media de ADR-0007
(**30 s**, la de «procesos, cgroups de contenedor, systemd»). Cada ciclo lee
`/proc/stat` (total del host) y los `cpu.stat` en la misma pasada, para que
numerador y denominador cubran la misma ventana (punto 4). El estado entre
ciclos es el último `usage_usec` por cgroup.

**Cota de trabajo por ciclo:**

- Como máximo **512 cgroups** leídas, cada `cpu.stat` con un máximo de
  **4 KiB** de lectura. Peor caso: 2 MiB leídos por ciclo, sin `exec` y sin
  asignar por línea.
- Si hay más cgroups, se leen primero los nodos de profundidad 1 y después los
  hijos, por orden de nombre. Lo que no cabe cuenta en el residuo del padre y
  la foto se marca `truncated`.
- El estado entre ciclos tiene como máximo 512 entradas. Se descartan las que
  desaparecen.
- El contexto de ADR-0007 corta el ciclo en `min(0,8 × intervalo, timeout)`.

**Medición orientativa** en el host de verificación descrito en «Contexto»
(programa Go aislado, tres pasadas, sin el runtime del agente): 90 cgroups
hasta profundidad 2 leídas en 0,6–1,6 ms. Equivale a entre el 0,002 % y el
0,005 % de un core a 30 s. Una exploración completa de `/proc/<pid>/stat` para
el camino (c) leyó 937 PID en 7–8 ms (≈ 0,03 % a 30 s). Escala con el número
de procesos y por eso necesita su propia cota cuando se implemente: como
mínimo 8192 PID por ciclo, el mismo límite que `maxCgroupPIDs` en el
reconocedor de ADR-0031. **Estas cifras dimensionan el diseño. No son la
evidencia que exige ADR-0024.**

**Cómo se demuestra el presupuesto (ADR-0024).** Antes de aceptar la
implementación:

1. Medición aislada con el método de ADR-0029: runtime real de ADR-0007,
   colector real, `Sink` de descarte, dos ventanas de 120 s y RSS/CPU leídos de
   `/proc/<pid>/status` y `/proc/<pid>/stat`, con CPU calculada como
   `(cpu_final - cpu_inicial) / tiempo_mural`. Se mide en dos escenarios: host
   en reposo, y host con una carga sintética de muchos procesos de vida corta
   (el caso real).
2. Medición del agente completo con el catálogo completo de colectores, con y
   sin este colector, según la prueba de ADR-0024.
3. Criterio: el incremento aislado no supera **0,05 % de un core ni 2 MiB de
   RSS** en ninguno de los dos escenarios, y la medición completa no empeora
   el exceso ya documentado. Si lo empeora, no se mergea hasta que una
   decisión posterior trate ese exceso, igual que ADR-0029.

### 4. Modelo de datos y almacenamiento

Los consumidores tienen alta cardinalidad y cambian mucho: unidades
transitorias (`run-*.service`, `session-*.scope`), contenedores que nacen y
mueren.

| Opción | Compromisos |
|---|---|
| **Métrica por cgroup** (`bitacora_cgroup_cpu_seconds_total{cgroup=…}`) | Historia gratis en la capa 1. Pero cada unidad transitoria crea una serie nueva: el recambio de series se come el presupuesto de ≤ 2000 series por host (ADR-0006), y elegir un top-N de contadores en el agente rompe las tasas cuando una serie entra y sale del top. |
| **Métrica solo de slices de primer nivel** (`system.slice`, `user.slice`, `machine.slice`, `init.scope`) | Cardinalidad fija (≤ 8 series) e historia barata, pero solo responde «fue `system.slice`», que en el caso real no basta. |
| **Foto de inventario con tasas ya calculadas** (última foto) | Cardinalidad cero en el TSDB, el mismo almacén y transporte que los demás inventarios, el número exacto que el panel necesita. Sin historia. |
| **Eventos por consumidor** | Un consumo no es un suceso: obligaría a emitir uno por ciclo. ADR-0015 ya descartó este patrón. |

**Recomendación:** foto de inventario, `kind = "cpu_consumers"`, solo la
última, en la capa 3 relacional, con el mismo `upsert` por `(host_id, kind)`
que los demás inventarios (ADR-0003, ADR-0015). Sin retención propia: cada
foto reemplaza a la anterior.

Contenido de la foto:

- **Cabecera** (`attrs` del inventario): `window_start` y `window_end` (reloj
  del agente; la deriva ya la vigila ADR-0004), `online_cpus`,
  `host_busy_cores`, `listed_cores`, `other_cores`, `unattributed_cores`,
  `source` (`cgroup2`), `coverage` (`full`, `partial`, `truncated`) y
  `coverage_reason`.
- **Elementos:** los **N = 10** consumidores con más `cores` en la ventana,
  con los campos del punto 2.
- **Unidad: núcleos**, fracciones de una CPU lógica: 0,5 es medio núcleo. Es
  la misma unidad que `cpu_cores_used` de contenedores y VM. Nunca se guarda un
  porcentaje. Si la interfaz muestra un porcentaje, lo calcula ella contra
  `online_cpus` de la misma foto y lo rotula así. Nadie suma porcentajes de
  bases distintas.
- **Los números cuadran con el total del host**:
  `host_busy_cores = Σ elementos + other_cores + unattributed_cores`, donde:
  - `host_busy_cores` sale de `/proc/stat` en la misma ventana: la fracción
    ocupada multiplicada por `online_cpus`.
  - `other_cores` es lo que suman las cgroups atribuidas que quedaron fuera
    del top-N.
  - `unattributed_cores` es el resto: hilos del kernel y tareas de la cgroup
    raíz, interrupciones, y la diferencia de contabilidad entre `/proc/stat` y
    `cpu.stat`.
- Si `unattributed_cores` sale negativo por más del 2 % de `online_cpus`, se
  pone a 0 y la foto se marca `coverage = partial` con
  `coverage_reason = "inconsistent_window"`. Nunca se publica un negativo ni
  se reparte el error entre los consumidores.

Un consumidor no puede pasar de `online_cpus` en una ventana medida así. La
cifra de «unos 33 núcleos en 32 CPU» del caso real viene de una investigación
manual con ventanas distintas. Este modelo existe precisamente para que eso no
se repita.

### 5. Contrato con la interfaz `Collector` y el manifiesto de capacidades

- **Capacidad nueva `cpu.consumers`** en el manifiesto (ADR-0004), con
  `detail: "cgroup2"` cuando está disponible y `reason` cuando no («cgroup v2
  unificado no montado», «`cpu.stat` ilegible en la raíz»). No se reutiliza
  `container.cgroupv2`: su nombre es parte del contrato y dice «contenedores».
  Se comparte el detector, no el nombre.
- El colector declara `Requires() = [cpu.consumers]`. Si falta, el runtime no
  lo registra y emite `agent.collector_disabled` una vez (ADR-0007). El host
  aparece en *capacidades degradadas* con el motivo.
- El panel distingue cuatro estados y **nunca muestra un cero inventado**:
  1. Capacidad no declarada (agente anterior a esta versión): «el agente de
     este host no informa de esto».
  2. Capacidad no disponible: «no disponible en este host: <motivo>».
  3. Capacidad disponible pero sin foto todavía: «sin datos todavía».
  4. Foto con más de tres intervalos de antigüedad: se muestra con su hora
     como dato antiguo, no como actual. Es la misma regla de frescura que
     ADR-0005 aplica al spool.
- ADR-0004 §5 pide no dibujar pestañas vacías. Aquí no hay pestaña: es la
  línea de contexto de la celda «Procesador» y un desplegable. En los estados
  1 y 2 esa línea dice por qué no hay dato, en lugar de `bandNoContext`.

### 6. ¿Hace falta historia en la primera versión?

| Opción | Responde | Coste |
|---|---|---|
| **Solo foto en vivo** | «¿Quién es ahora?», con hasta 30 s más el retardo de ingesta. | El del punto 3. |
| **Historia de fotos** («¿quién era a las 13:40?») | Investigación posterior. | Tabla nueva en la capa 3, con retención y con un muestreo que hay que acotar. |
| **Modo en vivo a 2 s** (ADR-0029) | Lo mismo que la foto, con menos latencia. | Ampliar un perfil cerrado de ADR-0026/ADR-0029, ambos en `Propuesto`. |
| **Caja negra** (ADR-0011) | Quién era en los 15 minutos anteriores a un cuelgue. | Contradice su restricción de búfer preasignado y lecturas baratas, salvo que se guarden índices de tamaño fijo. |

**Recomendación:** la primera versión es **solo la foto en vivo**. El caso
real se resolvía mirando el panel en el momento, y la foto lo resuelve sin
inventar retención.

Camino posterior, cada paso con su propio ADR o enmienda:

1. **Historia acotada.** Guardar la foto (N = 5) solo cuando
   `host_busy_cores ≥ 0,5 × online_cpus`, como mucho una por minuto, con
   7 días de retención: la misma que la resolución cruda de ADR-0003. Peor
   caso: 10 080 fotos por host y semana.
2. **Perfil vivo.** Añadir `cpu_consumers` a ADR-0029 cuando ADR-0026 esté
   aceptado.
3. **Caja negra.** Solo si aparece un incidente donde la falta de ese dato en
   el post-mortem haya costado el diagnóstico.

### 7. Fuera de alcance, explícitamente

- **Matar, cambiar la prioridad (`renice`), limitar o mover nada:** ni
  procesos, ni unidades, ni cgroups. Prohibido por ADR-0012 y no lo reabre este
  ADR.
- **Alertas sobre consumidores.** Se nombra como trabajo futuro: exigiría
  reglas de ADR-0009 sobre inventario en lugar de métricas, y la historia del
  punto 6.
- Desglose de unidades de usuario y de hilos.
- `cmdline` en cualquier forma, aunque sea «saneada»: no existe un saneado
  fiable de secretos.
- Atribución de memoria y de E/S. `memory.current` e `io.stat` tienen la misma
  forma y merecen la misma decisión, pero en otro ADR.
- Qué flujo o PR ejecuta un ejecutor de CI: sigue fuera, como en ADR-0031.

## Alternativas consideradas

- **Solo exploración de `/proc`, como `top`.** Descartada como primera
  versión: es la más cara, pierde los procesos de vida corta (hechos 2 y 5)
  y habría infravalorado justo el caso real. Queda como complemento acotado
  del residuo y como alternativa en hosts sin cgroup v2.
- **Pedir el consumo a systemd por D-Bus** (propiedad `CPUUsageNSec` de cada
  unidad). En la jerarquía unificada la contabilidad de CPU está siempre
  disponible; systemd documenta `DefaultCPUAccounting=` como obsoleto por no
  tener efecto allí [systemd-system.conf(5)]. Se descarta igualmente: es un
  viaje de ida y vuelta por el bus por cada unidad, solo existe donde hay
  systemd (UnRaid queda fuera) y el valor procede del mismo `cpu.stat` que el
  agente puede leer directamente con una lectura de fichero.
- **Ejecutar `systemd-cgtop`, `ps` o `top` en un helper.** Descartada:
  añade un `exec` (ADR-0012) para leer ficheros que el agente ya puede leer
  sin privilegios.
- **Dar al agente el `gid=` de `hidepid` o `CAP_SYS_PTRACE`.** Descartada:
  amplía ADR-0005 para ver procesos ajenos cuando la primera versión no lo
  necesita.
- **Un quinto tipo de dato canónico «Snapshot».** Descartada: `Inventory` ya
  tiene la forma adecuada (foto entera y reemplazable). Basta con enmendar su
  definición (ver «Conflictos»).

## Conflictos con ADR existentes y enmiendas propuestas

1. **ADR-0015, definición de `Inventory`.** Lo describe como «una foto
   declarativa que se reenvía entera cada vez que cambia» y como «estado
   persistente». `cpu_consumers` es una **medición sobre una ventana**, que
   cambia en cada ciclo y se reenvía cada 30 s.
   *Enmienda propuesta:* admitir «inventarios de medición». Son kinds cuyos
   elementos llevan una medida sobre una ventana declarada
   (`window_start`/`window_end` obligatorios en la cabecera), se reenvían en
   cada ciclo, solo se guarda la última foto y nunca se tratan como
   historial. `cpu_consumers` sería el primero.
2. **ADR-0015, nota de implementación sobre `/v1/summary`.** Prohíbe meter
   listas de tamaño variable en el resumen. La celda «Procesador» necesita el
   consumidor principal en la misma llamada (ADR-0014: una llamada, una
   pantalla).
   *Enmienda propuesta:* permitir en el resumen un extracto de tamaño fijo, de
   como mucho 3 consumidores más `other_cores` y `unattributed_cores`. La lista
   completa se sirve por `GET /v1/inventory?host_id=…&kind=cpu_consumers`.
3. **ADR-0004, catálogo de capacidades.** Se añade `cpu.consumers`. No hay
   conflicto, pero el manifiesto es un contrato versionado: el nombre no se
   podrá cambiar después.
4. **ADR-0024 y ADR-0029.** No es un conflicto sino una condición: la
   implementación queda supeditada a la evidencia del punto 3, porque el
   agente ya supera el límite de RSS.
5. **ADR-0005.** No hay conflicto mientras no se toque `hidepid` ni se añadan
   capacidades. Si el propietario quisiera cobertura completa de `/proc` en
   hosts con `hidepid`, haría falta enmendar ADR-0005. Este ADR recomienda no
   hacerlo.

## Consecuencias

### Positivas

- El caso real se responde en el panel: «los ejecutores de CI consumen la
  máquina; los contenedores, 0,10 núcleos; el resto, menos de medio núcleo».
- Los procesos de vida corta cuentan, que es justo lo que pierden las
  herramientas basadas en `/proc`.
- No sale del host ningún campo que contenga argumentos ni entorno.
- Coste del orden de milisegundos cada 30 s y cero series nuevas en el TSDB.
- La unidad «núcleos» y la identidad `total = Σ + otros + no atribuido` dejan
  sumar y comparar con el panel de contenedores sin trampas.

### Negativas (lo que se vuelve más difícil)

- **Sin historia en la primera versión**: si nadie mira el panel en el
  momento, «¿quién era a las 13:40?» sigue sin respuesta hasta el paso 1 del
  punto 6.
- **Hosts v1 o híbridos se quedan sin la función**, y UnRaid queda por
  verificar. Se muestra como capacidad degradada, pero es una carencia real.
- **No dice qué programa dentro de la unidad.** «El ejecutor X consume 30
  núcleos» no dice si es `tsc` o `go test`. Hay que abrir el detalle de
  ADR-0031 o esperar al camino (d).
- **`Inventory` gana un segundo significado** (medición), que hay que
  documentar para que nadie lo historifique por error.
- **El modelo es un contrato** (campos, `kind`, capacidad): ampliarlo exige
  enmendar este ADR, y la lista cerrada de privacidad debe defenderse en cada
  revisión.
- **El residuo `unattributed_cores` mezcla causas** (kernel, interrupciones,
  desfase de ventana). Se publica honesto, pero no se explica solo.
- **Un colector más, con su prueba de presupuesto**, en un agente que ya
  incumple el límite de RSS.

## Preguntas abiertas para el propietario

1. ¿N = 10 en la foto y 3 en el extracto del resumen, o prefiere otros
   valores?
2. ¿Se envía `pw_name` de cuentas de sistema, o solo el UID para todo lo que
   no sea un usuario de ADR-0015?
3. ¿Se añade al inventario `systemd_service` (ADR-0031) la propiedad `User=`
   de cada servicio? Daría «servicios del usuario X» sin recorrer `/proc`.
4. ¿Acepta la enmienda 2 (extracto fijo en `/v1/summary`), o prefiere que la
   celda haga una segunda llamada a `/v1/inventory`?
5. ¿Qué jerarquía de cgroups monta el UnRaid del parque? Hay que comprobarlo en
   el host antes de prometer nada allí.
6. ¿Entra la historia acotada del punto 6 en la misma tanda de
   implementación, y con qué umbral y retención?
7. ¿Se agrupan en la interfaz los consumidores por familia reconocida (por
   ejemplo, «7 ejecutores de GitHub Actions: X núcleos»)? El dato existe; la
   pregunta es de producto.

## Notas de implementación

- Paquete `internal/collector/cpuconsumers`, interfaz de ADR-0007 sin
  excepciones. Fixtures reales de `/sys/fs/cgroup` en `testdata/`: un host con
  ejecutores ocupados, un host v1 y otro híbrido. Test de cancelación, test de
  la cota de 512 cgroups y test de la identidad de suma con datos que no
  cuadran.
- Leer `/proc/stat` y los `cpu.stat` en la misma pasada y con el reloj
  inyectado. La primera pasada tras arrancar solo fija la línea base y no
  publica foto, en lugar de publicar ceros.
- Un `usage_usec` que baja (cgroup recreada con el mismo nombre) reinicia la
  línea base de esa cgroup en ese ciclo. No se publica un delta negativo.
- Sanear `id` antes de enviarlo y antes de renderizarlo (ADR-0005). La
  interfaz trata `id` como texto, nunca como HTML ni como ruta.
- Interfaz: la línea de contexto de «Procesador» muestra el consumidor
  principal y su cifra en núcleos (por ejemplo, «actions.runner…: 30,2
  núcleos de 32»), y
  un desplegable con la foto completa y su ventana. Si se toca `web/src/`, hay
  que reconstruir y commitear `internal/webui/dist` (ADR-0021).
- La implementación no empieza hasta que este ADR y las enmiendas de ADR-0015
  estén aceptados.

## Fuentes

Consultadas el 2026-12-19.

- [cgroup-v2] Linux kernel, `Documentation/admin-guide/cgroup-v2.rst`,
  secciones «Core Interface Files» (`cgroup.procs`) y «CPU Interface Files»
  (`cpu.stat`). <https://docs.kernel.org/admin-guide/cgroup-v2.html>
- [cgroup-v1/cpuacct.rst] Linux kernel,
  `Documentation/admin-guide/cgroup-v1/cpuacct.rst`.
  <https://docs.kernel.org/admin-guide/cgroup-v1/cpuacct.html>
- [proc.rst] Linux kernel, `Documentation/filesystems/proc.rst`, capítulo 4,
  «4.1 Mount options» (`hidepid`, `gid`, `subset`).
  <https://docs.kernel.org/filesystems/proc.html>
- [proc_pid_stat(5)] <https://man7.org/linux/man-pages/man5/proc_pid_stat.5.html>
- [proc_pid_cmdline(5)] <https://man7.org/linux/man-pages/man5/proc_pid_cmdline.5.html>
- [proc_pid_environ(5)] <https://man7.org/linux/man-pages/man5/proc_pid_environ.5.html>
- [proc_pid_comm(5)] <https://man7.org/linux/man-pages/man5/proc_pid_comm.5.html>
- [systemd.exec(5)] `ProtectProc=`.
  <https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html#ProtectProc=>
- [systemd-system.conf(5)] `DefaultCPUAccounting=`.
  <https://www.freedesktop.org/software/systemd/man/latest/systemd-system.conf.html>
