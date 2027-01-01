# Architecture Decision Records — Bitácora

Este directorio contiene las decisiones de arquitectura del proyecto. Cada ADR
documenta **una** decisión: su contexto, las alternativas descartadas y sus
consecuencias, incluidas las malas.

## Reglas

1. Los ADR son **inmutables**. No se editan tras aceptarse. Si una decisión
   cambia, se escribe un ADR nuevo que la sustituye y se marca el anterior como
   `Superseded by ADR-XXXX`.
2. Todo cambio de arquitectura relevante empieza con un ADR en estado `Propuesto`
   y una PR contra `development`.
3. Los agentes de IA (Claude Code, Codex CLI) **deben** leer este directorio
   antes de implementar. Si una tarea contradice un ADR, se detiene la tarea y se
   abre un ADR nuevo — no se improvisa.
4. Ningún agente hace merge. El merge lo hace una persona.

## Índice

| ADR | Título | Estado |
|-----|--------|--------|
| [0000](0000-plantilla-y-proceso.md) | Plantilla y proceso de ADR | Aceptado |
| [0001](0001-lenguajes-y-stack.md) | Lenguajes y stack tecnológico | Aceptado |
| [0002](0002-separacion-agente-hub.md) | Separación agente / hub | Aceptado |
| [0003](0003-almacenamiento-tres-capas.md) | Almacenamiento en tres capas | Aceptado |
| [0004](0004-multihost-y-manifiesto-de-capacidades.md) | Multi-host y manifiesto de capacidades | Aceptado |
| [0005](0005-modelo-de-privilegios.md) | Modelo de privilegios y helpers | Aceptado |
| [0006](0006-esquema-canonico-de-datos.md) | Esquema canónico de métricas, eventos y logs | Aceptado |
| [0007](0007-interfaz-collector.md) | Interfaz `Collector` y ciclo de vida | Aceptado |
| [0008](0008-transporte-autenticacion-y-buffer.md) | Transporte, autenticación y buffer local | Aceptado |
| [0009](0009-motor-de-alertas.md) | Motor de alertas y notificación | Aceptado |
| [0010](0010-modelo-job-y-bitacora-run.md) | Modelo `Job` y wrapper `bitacora-run` | Aceptado |
| [0011](0011-caja-negra-y-diagnostico-de-cuelgues.md) | Caja negra y diagnóstico de cuelgues | Aceptado |
| [0012](0012-solo-lectura.md) | Sistema de solo lectura | Aceptado |
| [0013](0013-nombre-licencia-y-gobernanza.md) | Nombre, licencia y gobernanza | Aceptado |
| [0014](0014-clientes-y-notificaciones.md) | Clientes nativos y notificaciones push | Aceptado |
| [0015](0015-ampliacion-de-superficie.md) | Ampliación de superficie: compartidos, VMs, usuarios, red y alimentación | Aceptado |
| [0016](0016-identidad-de-hardware-y-desglose-de-almacenamiento.md) | Identidad de hardware y desglose de almacenamiento | Aceptado |
| [0017](0017-actualizaciones-pendientes.md) | Paquetes, plugins y contenedores desactualizados | Aceptado |
| [0018](0018-frontera-licencia-bitacora-run.md) | Frontera de licencia de bitacora-run | Propuesto |
| [0019](0019-autenticacion-humana.md) | Autenticación humana del hub | Aceptado |
| [0020](0020-distribucion-agente-journald-cgo.md) | Distribución del agente Linux con soporte de journald | Aceptado |
| [0021](0021-artefactos-web-generados-y-merge.md) | Artefactos web generados y resolución de merges | Aceptado |
| [0022](0022-actualizaciones-con-confirmacion-humana.md) | Actualizaciones con confirmación humana | Aceptado |
| [0023](0023-autenticacion-local-y-alcance-por-servidor.md) | Autenticación local limitada y alcance por servidor | Aceptado |
| [0024](0024-evidencia-presupuesto-recursos-agente.md) | Evidencia reproducible del presupuesto de recursos del agente | Aceptado |
| [0025](0025-instalacion-y-recuperacion-local-de-credencial.md) | Instalación y recuperación local de la credencial | Aceptado |
| [0026](0026-canal-de-ordenes-de-recoleccion.md) | Canal de órdenes de recolección bajo demanda | Propuesto |
| [0027](0027-alta-de-agentes-y-ciclo-de-vida-del-token.md) | Alta de agentes y ciclo de vida del token de ingesta | Aceptado |
| [0028](0028-sesiones-activas-en-compartidos.md) | Sesiones activas en compartidos | Propuesto |
| [0029](0029-modo-vivo-bajo-demanda.md) | Modo en vivo bajo demanda para CPU y red | Propuesto |
| [0030](0030-modelo-scheduled-job-y-deteccion-de-atrasos.md) | Modelo `scheduled_job` y detección de atrasos | Aceptado |
| [0031](0031-descubrimiento-automatico-de-unidades-systemd.md) | Descubrimiento automático de unidades systemd | Aceptado |
| [0032](0032-el-hub-distribuye-el-agente-e-instalador.md) | El hub distribuye el agente Linux y su instalador | Aceptado |
| [0033](0033-atribucion-del-consumo-de-cpu.md) | Atribución del consumo de CPU por consumidor | Aceptado |
| [0034](0034-scripts-de-usuario-de-unraid-como-trabajos-programados.md) | Scripts de usuario de Unraid como trabajos programados, en solo lectura | Aceptado |
| [0035](0035-inicio-de-sesion-con-passkeys.md) | Inicio de sesión con passkeys (WebAuthn) para el operador local | Aceptado |
| [0036](0036-reintento-de-collectors-desactivados-en-ejecucion.md) | Reintento de los collectors desactivados en ejecución | Aceptado |
| [0037](0037-resultados-reales-de-scripts-programados.md) | Resultados reales de los scripts programados en todos los servidores mediante `bitacora-run` | Propuesto |

## Estado del proyecto

- **Nombre:** Bitácora · organización `bitacora-dev` · repositorio `bitacora`
- **Licencia:** AGPL-3.0 (núcleo) y Apache-2.0 (`bitacora-run`) — ver ADR-0013
- **Registro de contenedores:** `ghcr.io/bitacora-dev/`
- **Idioma:** repositorio en inglés, ADR en español — ver ADR-0013

## Estados

- **Propuesto** — en discusión, no implementar todavía.
- **Aceptado** — vinculante. El código debe cumplirlo.
- **Rechazado** — se documenta para no volver a discutirlo.
- **Superseded** — reemplazado por otro ADR, que se cita.

## Nota de numeración para la PR

La decisión de evidencia del presupuesto del agente se movió de ADR-0023 a
ADR-0024 para resolver una numeración duplicada. ADR-0023 conserva la decisión
de autenticación local, a la que ya apuntaba ADR-0019; el movimiento evita que
los enlaces y referencias futuras asignen dos decisiones distintas al mismo
número.
