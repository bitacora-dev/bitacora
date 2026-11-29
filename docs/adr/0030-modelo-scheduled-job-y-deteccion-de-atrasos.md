# ADR-0030: Modelo `scheduled_job` y detección de atrasos

- **Estado:** Propuesto
- **Fecha:** 2026-11-29

## Contexto

ADR-0010 modela cada ejecución observada como un `Job` y permite asociarle una
próxima ejecución esperada. Ese dato no basta para detectar el caso más
peligroso: un trabajo declarado que nunca llega a ejecutarse. Tampoco distingue
la expectativa estable de programación de la evidencia mutable de una
ejecución.

Inferir la cadencia después de observar varias ejecuciones ayuda a proponer una
regla deadman, pero llega demasiado tarde para un trabajo nuevo y no cubre un
planificador inaccesible. Leer systemd o cron resuelve parte del descubrimiento,
pero convertirlos en autoridad acoplaría el modelo a mecanismos que no existen
en todos los hosts, en particular Unraid.

Se necesita una fuente de verdad que permita calcular ausencias aun cuando no
haya integración con el planificador, sin dar al agente capacidad de modificarlo
ni de ejecutar acciones correctivas.

## Decisión

### Autoridad declarativa

La configuración declarativa gestionada explícitamente por Bitácora es la única
autoridad de cada `scheduled_job`. Una declaración válida basta para calcular si
el trabajo está atrasado; no requiere que Bitácora pueda leer systemd, cron ni
otro planificador.

Los lectores de planificadores son opcionales. Descubren candidatos, proponen
declaraciones y detectan deriva entre la declaración y el planificador, pero no
crean ni cambian silenciosamente la expectativa autoritativa. El usuario debe
confirmar cualquier importación o actualización en la configuración de
Bitácora.

Una declaración contiene, como mínimo:

| Campo | Semántica |
|---|---|
| `id` | Identidad estable del `scheduled_job`, independiente del nombre visible y de las ejecuciones. |
| `host_id` | Host en el que se espera la ejecución. |
| `name` | Nombre visible y clave de asociación con los `Job` observados. |
| `schedule` | Cadencia o expresión de calendario, con tipo explícito. |
| `timezone` | Zona horaria IANA usada para evaluar la expresión; nunca se presupone la zona del hub. |
| `grace` | Margen posterior a cada instante programado antes de declarar atraso. |
| `source` | Procedencia declarada (`manual`, `systemd_timer`, `cron` o `unraid`) y localizador estable, sin incluir secretos ni el comando completo. |
| `due_at` | Ocurrencia esperada pendiente más antigua. Puede permanecer en el pasado hasta que una ejecución observada permita contabilizar esa ocurrencia. Es el cursor autoritativo para evaluar atrasos. |
| `next_calendar_at` | Primer disparo futuro calculado desde el calendario. Sirve para anticiparlo en la UI; nunca sustituye a `due_at` ni se usa para decidir si hay atraso. |
| `missed_occurrences` | Número de ocurrencias vencidas todavía no contabilizadas desde `due_at`, para exponer omisiones múltiples sin colapsarlas en una sola ausencia. |
| `last_run_started_at` / `last_run_finished_at` | Última ejecución asociada, si existe. |
| `last_success_at` / `last_failure_at` | Últimos resultados conocidos, conservados por separado. |

`scheduled_job` representa una expectativa; `Job` representa una ejecución. Son
entidades separadas y se relacionan mediante `scheduled_job_id`. El
`next_expected` de ADR-0010 puede conservarse en un `Job` como instantánea de
compatibilidad, pero no es la autoridad de programación.

Al crear la declaración, `due_at` apunta a su primera ocurrencia evaluable. El
paso del tiempo por sí solo no lo adelanta. Cuando llega un `Job`, se asocia a
una única ocurrencia mediante su instante programado explícito o, si la fuente
no lo aporta, mediante una regla determinista y acotada. Las ocurrencias
anteriores no satisfechas se registran como omitidas, la ocurrencia asociada se
considera ejecutada con independencia de su resultado y `due_at` avanza a la
primera ocurrencia posterior.

Si el nuevo `due_at` también está vencido, el estado continúa en `overdue` sin
una resolución intermedia. Por tanto, una ejecución tardía no satisface varias
ocurrencias ni oculta un atraso acumulado. `next_calendar_at` se recalcula por
separado para mostrar el siguiente disparo futuro, aunque `due_at` siga en el
pasado. Si no llega ninguna ejecución, `due_at` conserva la primera omisión y
`missed_occurrences` aumenta al vencer cada ocurrencia posterior.

### Estados inequívocos

El estado de programación y el resultado de la última ejecución son ejes
independientes. Bitácora no convierte ausencia de evidencia en éxito.

- **Atrasada (`overdue`)**: existe una declaración autoritativa evaluable, ha
  pasado `due_at + grace` y no se ha observado un `Job` asociado que
  haya comenzado para esa ocurrencia. Una ejecución iniciada satisface la
  presencia, aunque después termine en fallo.
- **Última fallida (`last_failed`)**: existe al menos una ejecución terminal y
  la más reciente terminó en `failed`, `timeout` o `killed`. Puede coexistir con
  una programación al día o atrasada; nunca significa que la ejecución estuvo
  ausente.
- **Nunca ejecutada (`never_run`)**: no existe ningún `Job` asociado. Antes del
  primer vencimiento es informativo; después de `due_at + grace`
  coexiste con `overdue`.
- **Programación desconocida (`schedule_unknown`)**: no existe una declaración
  autoritativa o no pueden calcularse `due_at` y el calendario futuro. No se
  infiere atraso, puntualidad ni éxito. Una declaración inválida se rechaza al
  cargarla en vez de degradarse silenciosamente a este estado.

Deshabilitar o eliminar una declaración detiene su evaluación, pero no registra
una ejecución correcta. El historial conserva que la alerta terminó por un
cambio administrativo, no por éxito del trabajo.

### Lectores opcionales y de solo lectura

- **systemd timers**: el agente consulta por D-Bus únicamente propiedades y
  métodos de lectura y obtiene `OnCalendar` y los próximos disparos. No invoca
  `systemctl`, no habilita unidades y no modifica timers.
- **cron**: el agente lee los crontabs accesibles. Cuando los spools privados
  exijan privilegios, un helper efímero y sin red lee exclusivamente esos
  ficheros, escribe al spool de ADR-0005 un JSON saneado mediante escritura
  atómica y termina. No edita crontabs ni ejecuta sus comandos.
- **Unraid**: como no hay systemd y la raíz se reconstruye en cada arranque, la
  declaración autoritativa se conserva bajo `/boot/config/` junto a la
  instalación persistente de Bitácora y se repone al arrancar. El lector puede
  inspeccionar en solo lectura la configuración persistente y el cron activo,
  pero la copia efímera en `tmpfs` no se convierte en autoridad.

Todos los lectores publican su disponibilidad y antigüedad como capacidad. Un
lector ausente, obsoleto o incapaz de interpretar una expresión produce estado
de diagnóstico y posible deriva; no borra la declaración ni resuelve una
ausencia.

### Evento y alerta de atraso

La transición de no atrasada a `overdue` emite una sola vez el evento
`scheduled_job.overdue`, con `scheduled_job_id`, `host_id`, instante esperado,
margen, fuente, `due_at`, `next_calendar_at`, `missed_occurrences` y última
ejecución conocida. Mientras siga atrasado, las nuevas omisiones actualizan el
contexto y el historial sin crear una falsa transición de resolución. El motor
de ADR-0009 consume el evento con un `fingerprint` estable por
`scheduled_job_id` y host, aplica su máquina de estados, silencios, agrupación e
historial, y resuelve la alerta solo cuando el avance deja `due_at` sin vencer o
cambia administrativamente la declaración. El motivo de resolución se conserva
explícitamente.

Una ejecución fallida puede resolver la ausencia porque demuestra que el
trabajo se ejecutó, pero genera o mantiene su alerta de fallo independiente; no
se registra como éxito. Bitácora no relanza el trabajo, no modifica el
planificador y no dispara ninguna remediación, de acuerdo con ADR-0012.

Esta propuesta no autoriza implementación. La instrumentación, los lectores y
la interfaz quedan fuera de la fase 2 y requieren aceptación previa de este ADR
y planificación posterior.

## Alternativas consideradas

- **Usar `Job` también como definición de programación.** Descartado: mezcla
  expectativa con evidencia, impide representar limpiamente un trabajo nunca
  ejecutado y hace que cambios históricos alteren el estado declarativo.
- **Inferir siempre la cadencia de ejecuciones anteriores.** Descartado como
  autoridad: no detecta el primer incumplimiento, confunde ejecuciones manuales
  con periódicas y puede aprender una cadencia ya degradada. Se mantiene solo
  para proponer declaraciones que el usuario confirma.
- **Tomar systemd, cron o Unraid como autoridad.** Descartado: ninguna fuente
  está presente en todos los hosts, sus permisos y sintaxis difieren y una
  lectura temporalmente fallida haría desaparecer expectativas válidas.
- **Soportar únicamente timers de systemd.** Descartado: deja fuera cron y
  Unraid, contradice el alcance multihost y hace que el modelo dependa de una
  implementación concreta.
- **Añadir un planificador propio al hub o al agente.** Descartado: Bitácora
  observa trabajos, no los ejecuta. Convertirla en planificador amplía la
  superficie de privilegios y contradice ADR-0012.
- **Considerar que un trabajo ausente terminó correctamente.** Descartado: borra
  precisamente el fallo silencioso que ADR-0009 exige detectar.

## Consecuencias

### Positivas

- Los atrasos se detectan desde la primera ejecución esperada, incluso sin
  acceso al planificador.
- La misma semántica funciona en systemd, cron y Unraid.
- El historial diferencia ausencia, fallo, falta de ejecuciones y programación
  desconocida sin fabricar éxitos.
- Los lectores mejoran descubrimiento y diagnóstico sin ampliar la capacidad de
  escritura del agente.

### Negativas

- Cada trabajo importante requiere una declaración explícita y mantenimiento
  cuando cambia su calendario.
- Las zonas horarias, cambios de horario y expresiones de calendario exigen un
  evaluador determinista y pruebas específicas.
- Los lectores de systemd, cron y Unraid son tres integraciones adicionales,
  aunque no sean necesarias para detectar atrasos.
- El helper de cron añade una pieza privilegiada y un formato de spool que hay
  que instalar, blindar, versionar y diagnosticar.
- Una declaración desactualizada puede producir falsos atrasos; la detección de
  deriva reduce el riesgo, pero no elimina el coste operativo.

## Notas de implementación

- Persistir `due_at`, `next_calendar_at` y las ocurrencias omitidas junto con la
  zona y expresión que los produjeron para poder auditar cambios de horario.
- Asociar una ejecución a una única ocurrencia con reglas deterministas y
  tolerancia acotada; una ejecución manual no debe ocultar automáticamente una
  ocurrencia programada distinta.
- Probar como mínimo: primer vencimiento sin ejecuciones, ejecución fallida en
  hora, fallo seguido de una ausencia, cambio DST, lector inaccesible,
  declaración deshabilitada y reinicio de Unraid.
- Sanear los datos de lectores y helpers como entrada no confiable. No almacenar
  comandos completos si pueden contener credenciales.
