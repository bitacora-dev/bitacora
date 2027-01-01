# ADR-0030: Modelo `scheduled_job` y detección de atrasos

- **Estado:** Aceptado
- **Fecha:** 2026-12-01
- **Enmendado parcialmente por:** ADR-0034 (evaluador de expresiones cron en el agente, solo para programaciones descubiertas).
- **Enmienda parcialmente:** ADR-0010 (`next_expected` deja de ser la fuente de
  la programación).
- **Concreta:** la regla deadman de trabajos de ADR-0009.
- **Enmendado parcialmente por:** ADR-0031 (los trabajos de systemd se
  descubren; la declaración queda para lo que systemd no conoce).

## Contexto

ADR-0010 modela cada ejecución observada como un `Job`. Bitácora solo conoce un
trabajo cuando `bitacora-run` informa de que **ha terminado**: no hay registro
de inicio y no hay ninguna declaración de cuándo debería ejecutarse. Por eso
hoy no puede decir lo más importante: que una copia que debía ejecutarse no lo
hizo.

ADR-0009 ya define la regla que cubre ese caso (deadman: «esperaba una
ejecución cada 24 h y llevo 31 h sin verla», con `expect_every` y `grace`).
Existe el evaluador (`internal/alerting.DeadmanTracker`), pero no hay de dónde
sacar la cadencia esperada de cada trabajo ni dónde mostrarla.

ADR-0010 preveía rellenar `next_expected` en cada `Job`. Eso no sirve como
fuente: un trabajo que nunca se ha ejecutado no tiene ningún `Job` en el que
guardarlo, y un valor escrito por la última ejecución no dice nada cuando esa
ejecución deja de ocurrir.

Dos restricciones condicionan la solución:

- ADR-0012 y ADR-0005: el agente no ejecuta nada ni lee con privilegios. Leer
  los crontabs de usuario exige un helper privilegiado nuevo.
- `bitacora-run` tiene licencia distinta del núcleo. Cambiarlo para que informe
  del inicio de un trabajo queda fuera de este ADR.

## Decisión

### 1. La programación se declara, no se adivina

El operador declara cada trabajo que quiere vigilar en un fichero de
configuración del agente, bajo `/etc/bitacora/`:

```yaml
scheduled_jobs:
  - job: rclone-aginsur-sync   # el mismo nombre que `bitacora-run --job`
    every: 24h
    grace: 6h
```

| Campo | Semántica |
|---|---|
| `job` | Nombre del trabajo. Es la clave de asociación con los `Job` observados (`job_name`) en ese host. Único por host. |
| `every` | Cadencia esperada entre ejecuciones. Obligatorio, mayor que cero. |
| `grace` | Margen adicional antes de declarar atraso. Obligatorio. Debe cubrir la duración habitual del trabajo (ver punto 3). |

Una declaración inválida (campo ausente, duración no positiva, nombre
duplicado) se rechaza entera al cargar, con un evento de diagnóstico; nunca se
degrada en silencio a «sin programación».

En esta fase solo se admite cadencia fija (`every`). Las expresiones de
calendario, con su zona horaria y sus cambios de hora, quedan fuera: el
intervalo más el margen cubre el caso que motiva este ADR sin un evaluador de
calendario.

### 2. Quién hace qué

- **El agente** lee la declaración (solo lectura, sin privilegios) y la publica
  como inventario de tipo `scheduled_job` (ADR-0015), un elemento por trabajo.
  Si el fichero no existe, no publica nada. Si no puede leerlo o es inválido,
  tampoco publica: conserva en el hub la última declaración válida en lugar de
  borrarla.
- **El hub** evalúa el estado en el momento de la lectura, con una función pura
  que recibe la declaración, las ejecuciones conocidas y la hora. No persiste
  cursores ni estados derivados.
- **La interfaz** muestra el resultado; no calcula atrasos por su cuenta.

### 3. Definición de «atrasada»

Sea `última` el `started_at` de la ejecución más reciente conocida de ese
trabajo en ese host, cualquiera que sea su resultado.

- **Al día:** hay `última` y `ahora ≤ última + every + grace`.
- **Atrasada:** hay `última` y `ahora > última + every + grace`. Se muestra con
  su antigüedad, medida desde `última + every`.
- **Nunca ejecutada:** hay declaración y ningún `Job`. Se dice en palabras y
  cuenta como algo que revisar; nunca como correcto.
- **Sin programación declarada:** hay ejecuciones de un trabajo sin
  declaración. No se afirma ni puntualidad ni atraso.

El **resultado de la última ejecución** es un eje independiente. Una ejecución
fallida demuestra que el trabajo se lanzó, así que no está atrasada; se muestra
como «falló la última».

**Limitación conocida.** Como solo se conocen las ejecuciones terminadas, una
ejecución en curso es invisible. Por eso `grace` debe cubrir la duración
habitual: con `every: 24h` y `grace: 6h`, una copia que empieza a las 02:00 y
tarda 41 minutos no aparece nunca como atrasada; una que tardase más de seis
horas, sí, hasta que termine. Es un falso atraso acotado y explicable, y se
prefiere a ocultar una ausencia real.

La **próxima ejecución** que muestra la interfaz es `última + every`. Es una
estimación a partir de la cadencia declarada y se rotula como «esperada», no
como un dato del planificador.

### 4. Relación con ADR-0009 y ADR-0010

- La declaración es la fuente de `expect_every` y `grace` de la regla deadman
  de trabajos de ADR-0009. No hay dos lugares donde declarar la misma
  cadencia: cuando el motor de alertas evalúe ausencias de trabajos, lo hará
  con esta misma función y estos mismos datos.
- `next_expected` de ADR-0010 deja de ser la fuente de la programación. El
  campo se conserva en el esquema por compatibilidad y no interviene en la
  detección de atrasos.

### 5. Alcance de la primera implementación

Entra: la declaración, el inventario `scheduled_job`, la evaluación en el hub,
su exposición en la API y el panel «Próximas copias».

Queda fuera, y necesita su propia tarea:

- La notificación al pasar a atrasada, a través del motor de ADR-0009.
- Leer la programación de systemd, cron o Unraid para proponer declaraciones o
  detectar que la declaración ya no coincide con el planificador.
- Que `bitacora-run` informe del inicio de un trabajo, lo que eliminaría la
  limitación del punto 3.

## Alternativas consideradas

- **Guardar la programación en cada `Job` (`next_expected`).** Descartado: no
  representa un trabajo que nunca se ha ejecutado y deja de actualizarse justo
  cuando hace falta.
- **Inferir la cadencia de las ejecuciones anteriores.** Descartado como
  fuente: no detecta la primera ausencia, confunde ejecuciones manuales con
  periódicas y puede aprender una cadencia ya degradada. Sigue siendo válido
  para proponer declaraciones (ADR-0009).
- **Tomar systemd, cron o Unraid como fuente.** Descartado: ninguno existe en
  todos los hosts, cron de usuario exige un helper privilegiado nuevo y una
  lectura fallida haría desaparecer la expectativa.
- **Definir el atraso por inicio de ejecución, con un cursor de ocurrencias
  persistido.** Descartado en esta fase: Bitácora no recibe el inicio de los
  trabajos, así que la condición no se puede evaluar; y el cursor añade estado
  persistente que la evaluación en el momento de la lectura no necesita.
- **Declarar la cadencia como parámetro de `bitacora-run`.** Descartado: el
  dato solo llegaría cuando el trabajo se ejecuta, que es justo lo que puede
  no ocurrir.
- **Evaluar el atraso en el agente.** Descartado, como en ADR-0009: si el host
  está caído, nadie avisa.

## Consecuencias

### Positivas

- Se detecta la ausencia de una copia sin leer ningún planificador y sin
  privilegios nuevos, igual en systemd, cron y Unraid.
- Una sola declaración sirve al panel y a la futura alerta de ausencia.
- No se añade estado persistente: el resultado se recalcula y se puede probar
  con un reloj inyectado.

### Negativas

- Cada trabajo vigilado necesita una declaración a mano, y hay que mantenerla
  si cambia la cadencia. Una declaración desactualizada produce falsos
  atrasos.
- Una ejecución más larga que `grace` aparece como atrasada mientras dura.
- Un trabajo que no se ejecuta con cadencia fija (por ejemplo, solo los días
  laborables) necesita un `every` y un `grace` holgados hasta que haya
  calendario.
- Sin la notificación, el atraso solo se ve al abrir el panel.

## Notas de implementación

- La función de evaluación recibe la hora como parámetro; pruebas en tabla
  para: al día, atrasada, justo en el límite, nunca ejecutada, última fallida
  al día, última fallida y atrasada, ejecuciones sin declaración.
- El elemento de inventario lleva `job`, `every` y `grace` como duraciones en
  segundos. No contiene comandos ni rutas.
- El panel no se pinta si el host no declara ningún trabajo.
