# ADR-0014: Clientes nativos y notificaciones push

- **Estado:** Aceptado — cliente nativo **rechazado**, PWA como alternativa
- **Fecha:** 2026-08-28
- **Enmienda parcialmente:** ADR-0027 y ADR-0032 en lo que aceptaban el token de
  dispositivo para emitir códigos de alta y mutar hosts (ver «Enmienda 2026-12-13»).

> **Enmienda (2026-12-13):** el emparejamiento ya no tiene ruta anónima, el token
> de dispositivo es de solo lectura y se puede listar y revocar. Ver la sección
> «Enmienda 2026-12-13: emparejamiento con sesión y ciclo de vida del token».

## Contexto

El objetivo declarado incluye poder consultar el estado del servidor sin abrir un
SSH, lo que naturalmente incluye hacerlo desde el móvil. Existe además el deseo
de una aplicación nativa para iOS y macOS.

Hay un obstáculo estructural que conviene enunciar antes de diseñar nada: **las
notificaciones push de Apple (APNs) son incompatibles con un proyecto open source
autoalojado**. APNs exige una cuenta de desarrollador de pago y certificados
ligados a un identificador de aplicación concreto. Quien descargue el código y lo
compile no tendría notificaciones, salvo que exista un relay operado por alguien
con esos certificados — lo cual introduce un servicio central obligatorio, en
contradicción directa con el principio de no depender de terceros.

## Restricción determinante: un solo mantenedor

El proyecto lo mantiene una persona, como afición y sin ingresos. Esa es la
restricción real del proyecto, más que el dinero. Mantener un cliente Swift
implica un tercer lenguaje y un tercer ecosistema junto a Go y TypeScript,
renovaciones de firma, cambios de SDK de Apple cada año, y revisiones de la App
Store. Es una carga desproporcionada para el valor que aporta sobre una PWA.

Esta restricción convierte lo que era una decisión de prioridad en una decisión
de alcance.

## Decisión

### Separar consulta de notificación

Son dos problemas distintos y se resuelven por caminos distintos.

**Notificación → ntfy.** Self-hosted, con aplicaciones nativas para iOS y
Android ya publicadas y mantenidas, que resuelven el problema de APNs por su
cuenta y de forma legítima. Es el notificador por defecto (ADR-0009). Un usuario
recibe avisos en el móvil sin que este proyecto necesite tocar APNs.

**Consulta → interfaz web primero, cliente nativo después.**

### Fase 1-3: interfaz web adaptable

La interfaz web debe funcionar bien en un móvil desde el primer día. Sobre
Tailscale, abrir `http://icloudserver:8080` desde el iPhone ya cubre la mayor
parte del caso de uso, sin App Store, sin firma de código y sin mantener un
cliente aparte.

Requisitos móviles del web UI, no negociables:
- Diseño adaptable real, no una versión de escritorio encogida.
- Vista de resumen legible en una pantalla.
- Gráficas manejables con el dedo (uPlot lo soporta).
- Instalable como PWA, con icono en la pantalla de inicio.

### Cliente nativo Apple: rechazado

**No se construirá una aplicación nativa para iOS ni macOS.** Se rechaza de forma
explícita, no se aplaza: dejarlo como "fase 4" convertiría una decisión razonada
en una deuda pendiente que pesa sin producir nada.

Lo que se renuncia a tener, para que quede constancia:

- Widgets de pantalla de inicio con el estado del parque.
- Live Activities durante un backup en curso.
- Aplicación de barra de menús en macOS.

Es el 10 % del valor y una fracción muy superior del coste de mantenimiento.

Si en el futuro un contribuidor externo quiere construirla y mantenerla, será
bienvenida como repositorio separado dentro de la organización, con su propio
mantenedor. Nunca como responsabilidad del núcleo.

### Autenticación de clientes

Se mantiene el diseño de **token de dispositivo**, distinto del token de agente,
emitido desde la interfaz web y transferible por código QR. Sirve igual para la
PWA y para cualquier cliente de terceros que alguien quiera escribir.

## Alternativas consideradas

- **APNs propio con relay.** Descartado por el motivo del contexto: introduce un
  servicio central obligatorio operado por el mantenedor, contradiciendo el
  principio fundacional del proyecto. Podría ofrecerse como servicio opcional
  para quien lo quiera, pero nunca como requisito.
- **React Native o Flutter.** Descartado: pierde widgets, Live Activities y
  barra de menús, que es justamente lo que un navegador no puede dar. Si se
  renuncia a lo nativo, la PWA es mejor opción que un envoltorio.
- **SwiftUI multiplataforma en fase 4.** Era la propuesta original de este ADR y
  se rechaza por la restricción de mantenimiento descrita arriba.
- **Telegram como único canal.** Descartado como *único*: es un servicio de
  terceros. Se mantiene como notificador opcional, que es distinto.

## Consecuencias

### Positivas
- El proyecto no adquiere ninguna dependencia de la infraestructura de Apple ni
  de una cuenta de pago.
- ntfy resuelve el push móvil hoy, sin escribir una línea de código de cliente.
- El valor móvil se entrega en la fase 1, no en la 4.
- **Dos lenguajes en lugar de tres.** Es la consecuencia más importante para la
  viabilidad a largo plazo del proyecto.

### Negativas
- La experiencia móvil es la de un navegador: sin widgets y sin notificaciones
  enriquecidas más allá de lo que dé ntfy.
- En macOS se renuncia a la barra de menús, que era el mayor valor diferencial
  frente al navegador. Es la pérdida que más se notará.
- El proyecto será menos atractivo para quien valore una app nativa. Se asume.

## Notas de implementación

- Diseñar la API de lectura del hub **pensando en un cliente móvil desde el
  principio**: respuestas paginadas, endpoints de resumen que devuelvan en una
  sola llamada lo que una pantalla necesita, y SSE para actualización en vivo.
  Es barato hacerlo ahora e incómodo después.
- El endpoint `GET /v1/summary?host_id=...` debe devolver todo lo necesario para
  pintar la pantalla principal en una sola petición. Es el contrato del que
  dependerán tanto el widget como la barra de menús.

## Enmienda 2026-12-13: emparejamiento con sesión y ciclo de vida del token

La decisión original dejaba pasar sin credencial el primer emparejamiento, cuando
aún no existía ningún token de dispositivo, y daba al token el mismo poder que a
una sesión para dar de alta servidores. Tras ADR-0019, ADR-0023 y ADR-0025 todo el
resto del hub exige una persona identificada, y esa excepción era la única vía
anónima a un token con lectura de toda la flota y capacidad de crear credenciales
de ingesta. Se sustituye por estas reglas:

- **Emparejar exige sesión humana, siempre.** `POST /v1/devices/pair` requiere una
  sesión con `operate` sobre todos los servidores (el token resultante lee todos
  ellos y no entiende de alcance, ADR-0023). Ya no existe el «primer
  emparejamiento anónimo» ni se acepta un token de dispositivo para emparejar otro.
  Con el hub en estado de instalación (ADR-0025) la ruta responde 503, como el resto.
- **Reclamar también exige sesión.** `POST /v1/devices/claim` requiere una sesión
  humana que pueda leer todos los servidores (`AllHosts.View`, ADR-0023) además del
  código: el token resultante lee toda la flota y no entiende de alcance, así que
  quien lo recibe no puede tener menos alcance que el token. Una sesión sin ese
  permiso recibe 403 y no consume el código. El dispositivo que escanea el QR abre `/?pair=<código>`;
  la interfaz está detrás de `requireHuman`, así que inicia sesión (con `return_to`)
  y reclama ya autenticado: exigirlo no rompe el flujo. El código sigue siendo
  de un solo uso y caduca a los 5 minutos. Con 32 bits de entropía el código no
  se protege por tamaño sino por contexto: un solo uso, vida de 5 minutos, el
  límite por dirección que el middleware compartido aplica a `pair` y `claim`, y
  el requisito de sesión, que impide sondearlo de forma anónima.
- **El token de dispositivo es de solo lectura.** Crear hosts, emitir códigos de
  alta, rotar o revocar credenciales de ingesta y escribir la visibilidad de
  unidades requieren sesión humana con `operate` (ADR-0023). La lectura
  (`/v1/summary`, `/v1/hosts`, etc.) no cambia.
- **Ciclo de vida.** La tabla `device_tokens` gana `label`, `last_used_at` y
  `revoked_at`. `GET /v1/devices` lista los dispositivos activos y
  `POST /v1/devices/{id}/revoke` revoca uno; ambos exigen sesión. La revocación
  surte efecto en la siguiente petición (no hay caché de verificación). La fila
  revocada se conserva con su fecha, por auditoría. La interfaz lo muestra bajo el
  QR de emparejamiento.
- **Sin filas huérfanas.** El hash del token se guarda al reclamar, no al iniciar el
  emparejamiento; un código que caduca sin reclamarse no deja nada en SQLite.

### Impacto en la migración

- Las columnas nuevas se añaden al arrancar de forma idempotente (todas nulas o con
  valor por defecto): una base existente se abre sin pasos manuales y sus tokens
  siguen valiendo, sin etiqueta y sin último uso.
- Las filas huérfanas que ya hubiera de versiones anteriores no se pueden
  distinguir de un token válido; se muestran en la lista como «Dispositivo N, sin
  usar» y se pueden revocar desde ahí.
- **Rompe** a quien emparejara sin sesión, y a los scripts que llamaran con un token
  de dispositivo a `POST /v1/hosts`, `POST /v1/enrollments`, `POST /v1/hosts/{id}/rotate`,
  `POST /v1/hosts/{id}/revoke` o `PUT/DELETE /v1/unit-visibility`: deben usar una sesión.
