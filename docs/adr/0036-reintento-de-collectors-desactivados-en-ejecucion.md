# ADR-0036: Reintento de los collectors desactivados en ejecución

- **Estado:** Aceptado
- **Fecha:** 2026-12-30
- **Aceptado por el propietario:** 2026-12-31
- **Enmienda parcialmente:** ADR-0007, regla 2 («Timeout duro»): la
  desactivación en ejecución deja de ser «para el resto de la vida del
  proceso». El resto de ADR-0007 no cambia.

## Resumen para el propietario

1. Cuando el agente deja de leer algo (por ejemplo la CPU) porque tardaba demasiado, ya no se queda así hasta que alguien lo reinicie: lo vuelve a intentar él solo.
2. El primer intento llega 5 minutos después; si falla, espera el doble cada vez (10, 20, 40 minutos) hasta un máximo de una hora, y sigue intentándolo una vez por hora mientras haga falta, sin límite de intentos.
3. Si el intento sale bien, la lectura vuelve a su ritmo normal y el panel deja de decir «Lectura detenida por el agente».
4. Tras volver, la lectura queda «a prueba» durante 3 ciclos: si vuelve a fallar enseguida, se detiene otra vez y la siguiente espera no vuelve a empezar en 5 minutos, para que no entre y salga sin parar.
5. El panel dice cuándo será el próximo intento («el agente la reintenta dentro de 12 minutos»); reiniciar el agente la sigue reanudando al momento.
6. Lo que se detiene al arrancar (falta un permiso o un dispositivo) no se reintenta, igual que hoy; y el diario del servidor recibe como mucho un aviso por hora mientras una lectura sigue fallando; si entra y sale, como mucho dos por hora (una detención y una recuperación).

## Contexto

Hechos verificados en `development` (ccb4a2a, PR #190):

| Hecho | Evidencia |
|---|---|
| ADR-0007, regla 2: el runtime cancela a `min(intervalo × 0.8, timeout_configurado)`; a la tercera violación consecutiva desactiva el collector. | `docs/adr/0007-interfaz-collector.md`, «Timeout duro» |
| La desactivación era terminal: el bucle del collector salía y solo un reinicio del agente lo traía de vuelta. | `internal/collector/runtime.go` antes de este cambio (`collect` devolvía `disabled` y `runLoop` hacía `return`) |
| En producción (30/12/2026) cpu y diskio quedaron desactivados durante días en un host con carga sostenida 30-40. Cuando la carga bajó, nada los reactivó. | Cuerpo de la PR #190, «Propuesta de enmienda a ADR-0007» |
| La causa de esos timeouts no está demostrada. La latencia de sincronización del buffer de salida por emisión es una hipótesis, no un hecho medido. | Cuerpo de la PR #190, «Why cpu and diskio time out…» |
| Desde la PR #190 cada desactivación queda en el journal y como evento `agent.collector_disabled` con `stage=runtime`, y el panel dice «Lectura detenida por el agente». | `internal/collector/reporter.go`, `internal/hubapi/collector_stops.go` |
| La PR #190 también garantiza que nunca corren dos `Collect` del mismo collector a la vez: un ciclo espera a la llamada abandonada antes de empezar otra. | `internal/collector/runtime.go`, `collectOnce` |
| `cmd/bitacora-agent/main.go` registraba los collectors de 10 s con 5 s de timeout. Ese 5 s era un valor del fichero, no de ADR-0007, cuyo tope para esa clase es 8 s. | `buildRegistry` en `ccb4a2a` |

El 30/12/2026 el propietario aceptó la idea de la propuesta de la PR #190 (que
un collector desactivado en ejecución vuelva solo) y dejó las cifras al
orquestador. Las cifras de este ADR son esa decisión y sustituyen a las de la
propuesta (15 min, 4 h, 6 reintentos).

## Decisión

1. **La desactivación en ejecución deja de ser terminal.** Un collector
   desactivado por la regla 2 de ADR-0007 (tercera violación consecutiva del
   timeout duro) entra en un enfriamiento y se reintenta. Los collectors
   desactivados al arrancar (capacidad ausente, `Init` fallido) no se
   reintentan: no llegan al runtime, como hasta ahora.
2. **Enfriamiento.** El primer reintento llega 5 minutos después de la
   desactivación. Cada reintento fallido duplica la espera, hasta un máximo de
   1 hora: 5, 10, 20, 40, 60, 60… minutos. **No hay límite** de reintentos: un
   host sobrecargado durante días se recupera solo cuando acaba la carga, y el
   coste es como mucho un intento por hora. Cada espera se reparte un ±10 %
   al azar, para que los collectors desactivados a la vez no reintenten en el
   mismo instante. Todo el tiempo sale del reloj inyectado (ADR-0007, regla 8).
3. **Un reintento es una sola ejecución de `Collect`** con el mismo timeout
   duro. Si cumple: el collector vuelve a su intervalo normal, los contadores
   se ponen a cero y se emite `agent.collector_recovered` una vez. Si vence el
   timeout o devuelve error: se desactiva de nuevo en el acto, sin conceder
   tres violaciones, y la espera siguiente se duplica. Un reintento nunca
   arranca mientras siga en curso una llamada abandonada de ese collector: eso
   cuenta como reintento fallido.
4. **Periodo de prueba.** Tras un reintento con éxito el collector queda a
   prueba hasta completar 3 ciclos limpios consecutivos (un error reinicia la
   cuenta). Un timeout durante la prueba lo desactiva otra vez y conserva la
   espera duplicada en lugar de volver a 5 minutos. Completada la prueba, una
   desactivación futura vuelve a empezar en 5 minutos. Así un collector que
   entra y sale no lo hace al ritmo de su intervalo.
5. **Eventos y journal.** Se reutiliza el informador de la PR #190.
   - Cada `agent.collector_disabled` (`stage=runtime`) lleva el atributo
     `next_retry` (RFC 3339) y su título dice cuándo será el reintento y que
     reiniciar el agente lo reanuda ya. La línea del journal dice lo mismo.
   - Un collector cuyos reintentos siguen fallando produce como mucho **una**
     línea y **un** evento de desactivación por hora. La primera desactivación
     se informa siempre, y también la que sigue a una recuperación: el hub
     tiene que saber que la lectura se ha vuelto a detener.
   - Si entra y sale, como mucho dos avisos por hora (una detención y una recuperación) una vez alcanzada la espera de una hora.
   - Un reintento con éxito emite un `agent.collector_recovered` con
     `retried=true`.
   - Una parada del agente (contexto padre cancelado) durante la espera o
     durante un reintento no se informa, igual que en la PR #190.
6. **Hub y panel.** `/v1/summary` añade a cada elemento de `collector_stops`
   el campo `retry_at` (el `next_retry` anunciado; ausente si el agente no lo
   anunció). Un `agent.collector_recovered` de ese collector más nuevo que la
   parada la retira. El panel dice «el agente la reintenta dentro de N
   minutos · reiniciar el agente la reanuda ya» (EN/ES); si ese instante ya
   pasó —el agente limita los avisos de fallo continuo a uno por hora—, dice «el agente la
   reintenta al menos una vez por hora». Con un agente anterior, sin
   `retry_at`, conserva «reiniciar el agente la reanuda».
7. **Timeout duro.** Los collectors de la clase de 10 s (cpu, memory, diskio,
   hostvitals, network, journald, hwmon) se registran con el tope de ADR-0007,
   `intervalo × 0.8` = 8 s, en vez del 5 s fijo. Da un 60 % más de margen a un
   host cargado; **no corrige** la causa no demostrada de los timeouts. Los
   intervalos no cambian. Los demás collectors conservan su timeout
   configurado, al que el runtime ya aplica el mismo tope.
8. **Presupuesto (ADR-0024).** No cambia ningún valor del presupuesto. Coste
   extra en el peor caso, por collector: 3 reintentos en la primera hora tras
   la desactivación (minutos 5, 15 y 35) y después como mucho uno cada 54-66
   minutos; cada uno es un único `Collect` acotado por su timeout duro (8 s en
   la clase de 10 s; el máximo del catálogo actual son los 2 min de
   `pkgupdates`). En 48 h de fallo continuo son 50 reintentos (sin contar la dispersión). Nunca corren
   dos llamadas del mismo collector a la vez, así que el camino de reintento
   no añade goroutines más allá de la llamada abandonada que ya permitía la
   PR #190. La prueba de presupuesto cubre este camino para todo el catálogo.

## Alternativas consideradas

- **Dejar la regla como estaba** (la alternativa de la propuesta). Descartada
  por el propietario: con la PR #190 la parada ya era visible, pero seguía
  exigiendo que alguien reiniciara el agente, y en el incidente eso tardó
  días.
- **Las cifras de la propuesta de la PR #190** (15 min, máximo 4 h, como
  mucho 6 reintentos por proceso). Descartadas: con el tope de 6 intentos un
  host cargado más de un día vuelve a quedarse sin lectura hasta el reinicio,
  que es justo el incidente; y 4 h entre intentos deja la lectura parada
  horas después de que acabe la carga.
- **Reintentar al ritmo normal en cuanto pase la carga** (sin enfriamiento).
  Descartada: el agente no sabe cuándo «pasa la carga» sin medirla, y volver
  a ejecutar cada 10 s un collector que acaba de vencer tres veces su timeout
  añade E/S al disco saturado en el peor momento.
- **Mantener tres violaciones también durante la prueba.** Descartada:
  permitiría que un collector que vuelve y falla enseguida pase tres ciclos
  más bloqueando su goroutine y repita el ciclo entero cada vez.
- **Limitar a uno por hora también el evento de recuperación.** Descartada:
  si se calla la recuperación, el panel seguiría diciendo «detenida» con la
  lectura funcionando; si se calla la desactivación que sigue a una
  recuperación, diría lo contrario.
- **Subir el timeout por encima del tope de ADR-0007.** Descartada: la regla
  2 no cambia en eso, y ya se usa su máximo.

## Consecuencias

### Positivas

- Un host sobrecargado recupera sus lecturas solo al acabar la carga, sin
  reinicio manual y sin límite de días.
- El operador ve en el panel cuándo será el próximo intento.
- El journal y el flujo de eventos siguen acotados: como mucho un aviso de
  desactivación por hora y collector.
- La clase de 10 s gana margen hasta el tope que ya permitía ADR-0007.

### Negativas

- La desactivación deja de ser un estado estable: un collector puede oscilar
  entre detenido y recuperado. Un collector que oscila sin parar produce una
  desactivación y una recuperación por ciclo; con la espera ya en una hora,
  eso son unos dos avisos por hora, no uno.
- Cada reintento añade E/S en el peor momento posible, con el host saturado,
  y puede dejar una llamada abandonada en curso (como mucho una por
  collector).
- Para `pkgupdates` (cada 6 h) y `shareusage` (cada 24 h) los reintentos,
  hasta uno por hora, son más frecuentes que su calendario normal. Llegar a
  desactivarlos exige tres timeouts consecutivos a su intervalo (18 h y 3
  días), y cada intento está acotado por su timeout (2 min y 1 min), pero es
  coste extra que antes no existía. Si no se acepta, la alternativa es que la
  espera nunca sea menor que el intervalo del collector; no se hace aquí
  porque cambia las cifras decididas.
- El aviso del panel puede quedarse con un instante de reintento ya pasado,
  porque el agente limita los avisos de fallo continuo a uno por hora; el panel lo dice con un
  texto genérico en lugar de una hora concreta.
- El timeout de 8 s no explica ni corrige la causa de los timeouts; un host
  con más núcleos o discos más lentos puede seguir venciéndolo.
- Más estados que probar en el runtime (espera, reintento, prueba).

## Notas de implementación

- `internal/collector/runtime.go`: `coolDown` lleva la espera y el
  reintento; `loopState` guarda `retryWait` (espera sin dispersión del
  episodio actual) y `probation`. Las constantes `firstRetryWait`,
  `maxRetryWait`, `retryJitter` y `probationCycles` son las cifras de este ADR.
- Las peticiones de recolección (`RequestCollection`) que llegan durante el
  enfriamiento se descartan: el reintento recolecta de todos modos.
- `Events.CollectorDisabled` recibe el instante del próximo reintento.
- `Clock` admite una capacidad opcional, `TimeoutClock`, para que el reloj
  inyectado decida también cuándo vence el timeout duro; `SystemClock` usa
  `context.WithTimeout` como antes. Así las pruebas recorren días de espera
  sin dormir.
- Pendiente, fuera de este ADR: medir el coste del buffer de salida y decidir
  si se agrupan las escrituras por ciclo, que cambiaría la unidad de
  durabilidad de ADR-0008. Necesita su propia medición y su propio ADR.

## Decisiones del propietario al aceptar (2026-12-31)

El propietario aceptó este ADR el 2026-12-31. La pregunta que quedaba abierta
era:

> Las lecturas que se ejecutan cada 6 o 24 horas se reintentan cada hora tras detenerse, más a menudo que su ritmo normal. ¿Mantenemos esta solución, más sencilla y con un pequeño coste, o evitamos reintentar más a menudo que su propio ritmo?

Respuesta: **se deja así.** Las lecturas de 6 y 24 horas se reintentan cada
hora tras detenerse, igual que las demás. No se añade ninguna regla especial
para ellas.
