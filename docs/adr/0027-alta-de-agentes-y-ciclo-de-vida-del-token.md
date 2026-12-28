# ADR-0027: Alta de agentes y ciclo de vida del token de ingesta

- **Estado:** Aceptado
- **Fecha:** 2026-11-18
- **Amplía a:** ADR-0008 (no lo sustituye: todo lo que decide sigue vigente)

> **Enmienda (2026-12-14):** un código sin fijar solo puede dar de alta un host
> que no existe, y reemplazar uno existente exige un código fijado a ese host
> (ver «Enmienda 2026-12-14: reinstalar un host existente»).

> **Enmienda (2026-12-17):** el presupuesto de `POST /v1/enroll` se carga al
> cliente que resuelve el hub (no a la dirección del proxy), la tabla de
> presupuestos expulsa en vez de reiniciarse, la verificación de códigos tiene
> su propia compuerta Argon2id y `bitacora-agent enroll` reintenta ante `429` y
> `503` (ver «Enmienda 2026-12-17: el alta no puede quedar bloqueada por un solo
> actor»).

> **Enmienda (2026-12-17, II):** el código de alta lleva un identificador de
> búsqueda no secreto, de modo que presentar un código cuesta como mucho **una**
> verificación Argon2id y un código que no puede corresponder a ninguna fila
> pendiente no cuesta ninguna (ver «Enmienda 2026-12-17 (II): un código cuesta
> como mucho una verificación»). Sustituye al párrafo «Coste por petición» de la
> enmienda anterior.

> **Nota de proceso.** Este ADR llegó junto a su implementación de
> referencia y estuvo como `Propuesto` hasta el 2026-12-10, cuando el
> responsable lo aceptó al aceptar ADR-0032, que se apoya en el alta por
> código de un solo uso que aquí se decide.

## Contexto

ADR-0008 decide que hay **un token por agente**, vinculado a un `host_id`,
almacenado solo como hash Argon2id, generado con `bita agent create <nombre>`,
entregado una sola vez, y **revocable y rotable sin reinstalar el agente**.

De eso, antes de esta decisión, el árbol tenía la mitad: el hash Argon2id, el
vínculo con `host_id` y el rechazo de un lote cuyo `host_id` no coincide. No
tenía ni `bita agent`, ni revocación, ni rotación: `ingest_tokens` guardaba
`(host_id, token_hash, created_at)` y la única forma de dar de alta un agente
era `bitacora-hub -add-token <host_id>:<token>` o `POST /v1/hosts` desde la web.
Un token comprometido no se podía invalidar sin editar SQLite a mano, y nadie
podía responder «qué agentes hay dados de alta y desde cuándo».

Queda además un problema que ADR-0008 no aborda y que es el que más cuesta en
la práctica: el token en claro existe en el hub y tiene que terminar en
`/etc/bitacora/token` de otra máquina. Hoy eso es un copia-y-pega manual, y el
camino manual es el que acaba dejando el secreto en el historial del shell, en
un portapapeles, o en el canal por el que se mandó.

## Decisión

### Ciclo de vida del token

`ingest_tokens` gana `label`, `last_seen_at`, `revoked_at`, `expires_at` y
`rotated_from`. La migración se aplica leyendo el esquema vivo
(`PRAGMA table_info`) y añadiendo solo las columnas que faltan, de modo que es
re-ejecutable y compatible con un `tokens.db` existente: toda columna nueva es
anulable o tiene valor por omisión, y `revoked_at IS NULL` significa
exactamente «activo», que es el estado en que estaban los tokens anteriores.

Una credencial **no se borra nunca**. Revocar escribe `revoked_at`, y la fila
sobrevive: la pregunta de auditoría «¿este token fue válido, y hasta cuándo?»
tiene que poder responderse después de la revocación.

El camino de ingesta excluye las credenciales revocadas y caducadas **en la
propia consulta**. No hay caché de tokens verificados en ninguna parte, así que
una revocación surte efecto en la petición siguiente. Si alguna vez se añade
una caché para ahorrar el Argon2id por petición, su TTL tiene que ser lo
bastante corto para que «revocado» y «rechazado» sigan siendo lo mismo, y
revocar tiene que invalidarla.

`last_seen_at` se escribe como máximo una vez por minuto y por credencial. Cada
petición autenticada es candidata a una escritura —cada diez segundos por
agente, según ADR-0008—, y convertir un camino de solo lectura en carga de
escritura sostenida para responder algo que nadie pregunta al segundo no sale a
cuenta. Una escritura fallida de `last_seen_at` nunca decide el resultado de la
autenticación.

### Rotación con ventana de gracia

Rotar mina una credencial nueva y retira las anteriores con una **ventana de
gracia de 15 minutos por omisión**, durante la cual la vieja sigue valiendo.
Rotar existe para no reinstalar el agente, y eso implica un hueco entre minar
el reemplazo e instalarlo en la máquina; sin ventana, rotar costaría justo la
pérdida de datos que el buffer de ADR-0008 evita.

La ventana es un plazo, no una debilidad: quien crea que un token está
comprometido pide gracia cero (`-grace 0`, `grace_seconds: 0`) y la credencial
anterior queda revocada antes de que la respuesta se escriba.

La retirada de las viejas y la inserción de la nueva comparten transacción. Un
fallo no puede dejar un host sin credencial utilizable ni con dos vivas.

### Alta por código de un solo uso

Se añade un segundo tipo de credencial, de vida corta y distinta del token de
ingesta: el **código de alta**.

- El hub lo emite en `POST /v1/enrollments`, que exige una sesión humana con
  permiso `operate` (ADR-0023) **o** el token de dispositivo que `POST /v1/hosts`
  ya pedía. El token de dispositivo se mantiene para no romper los clientes de
  «Añadir servidor» que ya existen.
- El código es aleatorio (160 bits de secreto; desde la enmienda 2026-12-17 (II)
  lleva además un identificador de búsqueda no secreto), se guarda **solo como hash Argon2id**,
  caduca en 15 minutos, es de un solo uso y puede ir fijado a una etiqueta y,
  opcionalmente, a un `host_id` esperado.
- La máquina nueva lo canjea en `POST /v1/enroll` y recibe su `host_id` y su
  token de ingesta. Es la **única ruta de escritura sin autenticar** del hub, y
  por eso: presupuesto por IP acotado antes de hacer cualquier trabajo,
  comparación en tiempo constante, un único error genérico para todo fallo, y
  consumo atómico en la base de datos (`WHERE consumed_at IS NULL`), no en Go.
- Un código desconocido, uno caducado y uno ya canjeado responden lo mismo. Si
  se distinguieran, probar códigos sería un oráculo de cuáles existen.
- `bitacora-agent enroll` lo canjea y escribe el token en `/etc/bitacora/token`
  como `root:bitacora` con modo `0640` (ADR-0020, ADR-0032), negándose a sobrescribir uno existente salvo `--force`.
  Es un paso de instalación que ejecuta el operador una vez; el demonio no lo
  ejecuta nunca y sigue sin escribir fuera de `/var/lib/bitacora` (ADR-0005).

El código no sustituye al token: lo sustituye al **transporte manual** del
token. El secreto que se pasea entre máquinas pasa a ser de un solo uso y a
caducar en 15 minutos.

### `bita agent`

`bita agent create|list|revoke|rotate` opera **sobre el `tokens.db` del hub,
no sobre su API**. Tiene que funcionar con el hub caído o antes de que exista
un dispositivo emparejado, que es justo cuando más falta hace mirar o
reemplazar una credencial. El fichero pertenece al usuario sin privilegios del
hub (ADR-0005), así que el operador lo ejecuta como ese usuario
(`sudo -u bitacora bita agent ...`). ADR-0012 no se toca: nada de esto ejecuta
nada, abre un fichero SQLite.

`tokens.db` y sus ficheros WAL se restringen a `0600` al abrirlos. Contienen
todos los hashes de la instalación y SQLite los crea con `0644` menos el
umask.

## Alternativas consideradas

- **Revocar borrando la fila.** Se descarta: deja la auditoría sin respuesta y
  hace indistinguible «se revocó» de «nunca existió».
- **Rotación sin ventana de gracia.** Se descarta como comportamiento por
  omisión: obliga a instalar el token nuevo en el mismo instante en que se mina,
  y mientras no está instalado el agente no ingiere. Se conserva como opción
  explícita, que es lo que hace falta ante una sospecha de compromiso.
- **Ventana de gracia larga (horas o un día).** Se descarta: deja viva una
  credencial superada durante una tarde entera, y el motivo normal para rotar es
  precisamente dejar de confiar en la anterior.
- **Caché de tokens verificados en el camino de ingesta.** Se descarta en esta
  decisión: ahorra un Argon2id por petición y a cambio le da al agente revocado
  una ventana en la que todavía ingiere. Con cuatro agentes (ADR-0004) el ahorro
  no compra nada.
- **Que `bita agent` hable con la API del hub.** Se descarta: necesitaría un
  token de dispositivo y un hub en pie, y el escenario de uso incluye no tener
  ninguno de los dos.
- **Alta por mTLS o por certificado de la máquina.** Se descarta: ADR-0008 ya
  descartó mTLS por la carga operativa de gestionar una CA, y nada de lo que
  aquí se decide cambia ese cálculo.
- **Código de alta corto, estilo el de emparejamiento por QR de ADR-0014.** Se
  descarta: aquel es corto porque una persona lo lee de una pantalla, y lo
  protege un TTL de cinco minutos y un solo uso. Un código de alta concede
  capacidad de **escritura permanente** sobre un host, así que no se le concede
  ese canje.
- **Tomar el `host_id` que presente la máquina sin más.** Se descarta: un código
  fijado a un `host_id` no puede dejar que quien lo presente redirija el alta a
  un identificador de su elección.
- **Entregar el código solo por consola local, como los tokens de ADR-0025.**
  Se descarta: ADR-0025 protege la **única identidad humana** de la instalación,
  donde la posesión local es la frontera entera. Aquí la frontera ya la probó
  quien pidió el código —sesión humana con `operate`, o token de dispositivo—, y
  obligar a acceso administrativo local al hub para dar de alta un servidor
  devolvería el flujo al SSH que esta decisión existe para quitar.

## Consecuencias

### Positivas

- La promesa de ADR-0008 —revocar y rotar sin reinstalar— pasa a existir.
- Un token comprometido se corta con un comando, y la siguiente petición del
  agente ya se rechaza.
- El secreto que viaja entre máquinas es de un solo uso y caduca en 15 minutos.
- `bita agent list` responde qué agentes hay, desde cuándo y cuándo se les oyó
  por última vez, que es la pregunta que antes no tenía respuesta.
- Nada de esto reinstala un agente ni toca su buffer: un agente revocado sigue
  acumulando localmente y, al rotarlo, recupera el atraso en vez de perderlo.

### Negativas

- Hay una ruta de escritura sin autenticar en el hub. Está acotada por el
  presupuesto por IP, el uso único, la caducidad y el error genérico, pero
  existe, y es superficie nueva que antes no estaba.
- La ventana de gracia deja viva una credencial superada hasta quince minutos.
  Es un plazo elegido, no un descuido, y se puede pedir cero.
- Dos tipos de credencial de vida corta conviven en el hub —el código de
  emparejamiento de ADR-0014 y el código de alta— con parámetros distintos por
  motivos distintos. Es una fuente real de confusión al leer el código, y por
  eso cada constante dice en su comentario por qué no vale la del otro.
- `bita agent` abre el mismo SQLite que el hub tiene abierto. WAL lo soporta,
  pero es un segundo escritor sobre el fichero y hay que contarlo.
- Las filas revocadas no se purgan nunca: `ingest_tokens` crece de forma
  monótona. Con el parque que ADR-0004 contempla es irrelevante; una instalación
  mucho mayor necesitaría una política de retención, que esta decisión no fija.

## Notas de implementación

- La migración lee `PRAGMA table_info` en vez de llevar un número de versión:
  un `tokens.db` escrito por cualquier build anterior converge a la misma forma,
  y abrirlo dos veces es inocuo.
- El nombre (`label`) es la clave con la que el operador se refiere a un agente;
  `host_id` es un ULID que nadie recuerda. `bita agent` rechaza crear dos
  agentes con el mismo nombre y rechaza actuar sobre un nombre ambiguo, en vez
  de adivinar cuál.
- `GET /v1/hosts` añade `status`, `created_at`, `token_last_seen_at` y `revoked`
  de forma **aditiva**: los campos que el frontend ya leía no se mueven, así que
  el contrato existente no cambia y no hace falta reconstruir
  `internal/webui/dist` (ADR-0021).
- Prefiere `-code -` y pasar el código por una tubería. Un código en un
  argumento queda en el historial del shell y en `/proc/<pid>/cmdline`, que
  cualquier usuario de la máquina puede leer.
- La instalación debe dejar `/etc/bitacora/token` como `root:bitacora` con modo
  `0640`, que es lo que fija ADR-0020: con `0600` y propietario `root` el
  agente sin privilegios no puede leerlo (ADR-0005). Ver ADR-0032.

## Enmienda 2026-12-14: reinstalar un host existente

**Problema.** El código de alta sin fijar tomaba el `host_id` que presentaba la
máquina, también cuando ese host ya existía: añadía una credencial nueva, le
cambiaba el nombre y dejaba viva la anterior. La diferencia entre instalación
nueva y `--replace` solo existía en el instalador, no en el hub, de modo que un
código de alta —que se emite para *crear* un servidor— servía también para
tomar el control de uno ya dado de alta.

**Decisión.**

- Un código **sin fijar** solo crea hosts que no existen. Si el `host_id`
  presentado ya existe, `POST /v1/enroll` responde `409` con el código estable
  `host_already_enrolled` y no escribe nada: ni credencial nueva, ni cambio de
  nombre, ni de metadatos. El código **se consume** igualmente, de forma
  atómica: un código válido da como mucho **una** respuesta sobre la existencia
  de un `host_id`, y no sirve para sondear identificadores. Quien se equivoca
  al teclear necesita un código nuevo, que debe ser uno emitido para ese
  servidor.
- El `409` solo se responde después de validar el código. Sin un código válido
  la respuesta sigue siendo la misma `401` genérica exista o no el `host_id`,
  así que la ruta no es un oráculo de existencia para quien no tiene código.
  Un fallo del almacén (no una negativa) revierte la transacción y deja el
  código sin gastar.
- «Existe» significa que el host aparece en **cualquiera** de los dos
  almacenes: tiene alguna fila en `ingest_tokens` —revocada o caducada
  incluida— o tiene registro en la tabla de hosts. Un host cuyas credenciales
  se revocaron todas sigue existiendo: su histórico pertenece a ese
  `host_id`, y entregarlo a la primera máquina que lo presente con un código
  general sería el mismo problema. Se vuelve a dar de alta con un código fijado.
- Reemplazar un host existente exige un código **fijado a ese host**. Al
  canjearlo, en **una sola transacción**: se consume el código, se guarda la
  credencial nueva y se revocan todas las credenciales activas anteriores del
  host (también las que seguían vivas por una ventana de gracia de rotación).
  O ocurre todo o no cambia nada. Funciona también con un host sin
  credenciales activas, que es como se recupera uno revocado.
- Si, ya confirmada la credencial, no se puede escribir el registro del host,
  la respuesta lleva igualmente el token (si no, el agente quedaría sin
  credencial con la anterior ya revocada): se registra el fallo, se reintenta un
  número acotado de veces y el primer lote que ingiere crea el registro. Un host
  que ya tiene registro conserva su nombre al reemplazar su credencial.
- Un código fijado sigue sin poder canjearse para otro `host_id`: se rechaza con
  la respuesta genérica y se consume.
- La comprobación de existencia y la escritura de la credencial comparten
  transacción: la inserción es `INSERT … WHERE NOT EXISTS` sobre `ingest_tokens`
  (con índice por `host_id`), de modo que dos códigos sin fijar canjeados a la
  vez para el mismo `host_id` nuevo producen exactamente un ganador. La consulta
  a la tabla de hosts, que vive en otro almacén, se hace justo antes y cubre a
  los hosts que solo existen allí (altas anteriores al seguimiento de tokens);
  entre ambas no hay ninguna ruta que cree un host sin credencial.
- El panel ofrece «Reinstalar este servidor» en la barra del host: emite, con
  sesión y `operate` como el resto de mutaciones, un código fijado a ese
  servidor y muestra la orden de instalación con `--replace`.
- `bitacora-agent enroll` lee el código estable y dice qué hacer: usar un
  código emitido para ese servidor desde su página del panel.

**Coste aceptado.** Reinstalar un servidor ya dado de alta con un código general
deja de funcionar. Es el comportamiento buscado: hay que pedir el código desde
la página de ese servidor. `install.sh --replace` con un código general sigue
dando de alta la máquina, pero como un servidor **nuevo**: el instalador retira
el `host_id` local antes de canjear, así que el hub le asigna uno distinto y el
histórico anterior queda en el host viejo.

**Consecuencias para el instalador.** Tras un canje con código fijado el hub ya
ha revocado el token anterior, de modo que el `restore.sh` de una copia hecha
antes puede restaurar un token que el hub no acepta. `bitacora-agent enroll`
distingue ahora dos estados de salida: `3` (el hub respondió que no: no cambió
nada y la inscripción anterior sigue vigente) y `4` (resultado desconocido:
tiempo agotado, red, respuesta ilegible o fallo al escribir los ficheros
después de que el hub respondiera). Con `4` el instalador restaura igualmente,
pero dice que el token restaurado puede estar ya revocado y que hay que emitir
un código nuevo para ese servidor desde su página del panel. La vuelta atrás
en sí no cambia.

### Adenda (2026-12-14): `POST /v1/hosts` tampoco añade credenciales a un host existente

La misma regla se aplica a `POST /v1/hosts`, que con un `host_id` indicado
añadía una credencial al host y le cambiaba el nombre sin revocar las
anteriores. Ahora, con un `host_id` que ya existe —con alguna fila en
`ingest_tokens`, revocada incluida, o con registro en la tabla de hosts—,
responde `409` con el código estable `host_already_enrolled` y no escribe nada:
ni credencial, ni nombre. La inserción en el almacén de tokens es
«insertar si no existe» en una sola sentencia, de modo que dos altas
simultáneas del mismo `host_id` dan un único ganador. El `409` solo se alcanza
tras la comprobación de sesión y de `operate` sobre ese host, que no cambia: un
operador con alcance limitado que indica un `host_id` fuera de su alcance
recibe el mismo `404` que si no existiera. Los identificadores generados por el
hub siguen funcionando. Como en el alta por código, si la credencial ya está
confirmada la respuesta lleva el token aunque falle el registro del host.
`bitacora-hub -add-token` (local, con acceso al fichero) no cambia.

## Enmienda 2026-12-17: el alta no puede quedar bloqueada por un solo actor

**Problema.** `POST /v1/enroll` era la única ruta que presupuestaba por
`RemoteAddr` en bruto. El hub corre normalmente detrás de un proxy inverso, así
que todos los clientes compartían la dirección del proxy y su presupuesto (dos
intentos de golpe, luego uno cada diez segundos): la tercera alta en diez
segundos recibía `429`, y cualquiera en internet podía mantener el alta
indisponible para todos enviando basura. Además, al llenarse la tabla de
presupuestos (4096 entradas) se descartaba entera, de modo que quien variaba su
dirección borraba el estado de los demás. Por último, `bitacora-agent enroll`
trataba `429` y `503` como una negativa definitiva y el instalador mandaba
generar un código nuevo, aunque en ambos casos el hub responde **antes** de
consumirlo, y la compuerta de verificación Argon2id «general» se compartía con
el código de alta, los tokens de dispositivo y la confirmación de acciones.

**Decisión.**

- **Dirección del cliente.** Se reutiliza la resolución que ya existe
  (`websecurity.ClientIP`, `BITACORA_TRUSTED_PROXY_CIDRS`): la cabecera de
  reenvío solo se lee cuando el par directo pertenece a esa lista, y de un par
  que no es de confianza se ignora siempre. **Requisito del proxy:** `ClientIP`
  da prioridad a `CF-Connecting-IP` sobre `X-Forwarded-For` desde *cualquier*
  par de confianza (es lo correcto tras Cloudflare, que la fija él mismo), y
  solo recorre `X-Forwarded-For` desde la derecha, saltando los saltos de
  confianza, cuando esa cabecera falta. Tras un proxy que no sea Cloudflare y
  la deje pasar, un cliente puede elegir su propia dirección, cargar el
  presupuesto a la de otro o nombrar una dirección de confianza para quedar sin
  presupuesto: ese proxy **debe sobrescribirla o eliminarla**. El
  comportamiento actual está fijado por una prueba, de modo que cambiarlo sea
  una decisión deliberada.
- **Qué cuenta como cliente (`websecurity.ClientBudgetKey`, donde vive la
  regla).** El presupuesto de `POST /v1/enroll` se carga a:
  1. con proxies de confianza configurados: la dirección que resuelve
     `ClientIP`; si el par es de confianza y no hay cabecera utilizable, o la
     cadena resuelta es de confianza entera, no hay cliente y no se aplica
     presupuesto;
  2. sin configurar y con un par público: la dirección del par (las cabeceras
     de reenvío se ignoran), como antes;
  3. sin configurar y con un par de loopback, privado o de enlace local que
     **no** envía cabecera de reenvío: es un cliente directo (un equipo de la
     LAN, el puente de Docker) y se presupuesta por la dirección del par, como
     antes;
  4. sin configurar y con un par de loopback, privado o de enlace local que
     **sí** envía una cabecera de reenvío (`X-Forwarded-For`, `Forwarded`,
     `X-Real-IP`, `CF-Connecting-IP`): se presume un proxy compartido por todos
     y **no se aplica presupuesto por cliente**, porque cargarlo a la
     dirección compartida permitiría que un extraño agotase el de todos.
  Consecuencia asumida del caso 4: en una red privada sin proxies configurados,
  un cliente directo puede escapar de su propio presupuesto añadiendo una
  cabecera de reenvío falsa, así que ahí el presupuesto solo protege de
  inundaciones accidentales. Cerrarlo sin recrear el bloqueo compartido exige
  saber cuál es el proxy, es decir, configurar `BITACORA_TRUSTED_PROXY_CIDRS`.
  No se añade ningún límite global, porque un solo actor podría agotarlo. Lo que
  sigue acotando el trabajo es la compuerta de verificación de códigos y, como
  el hub responde `503` con `Retry-After` cuando está saturada, el agente
  reintenta. Mientras la variable esté vacía y lleguen peticiones con cabeceras
  de reenvío, el hub lo avisa una sola vez en el registro.
- **IPv6.** Se presupuesta por /64, no por dirección: a un abonado se le asigna
  de ordinario un /64 entero y, por dirección, un solo equipo rotaría entre 2^64
  identidades. Es la misma regla de `ThrottleGroup` que ya usan el resto de
  limitadores.
- **Presupuesto.** Diez intentos de golpe y uno cada dos segundos por cliente
  (antes, dos y uno cada diez). El presupuesto no existe para frenar adivinanzas
  —160 bits no se adivinan a ninguna tasa—, sino para acotar el trabajo Argon2id
  que un origen puede pedir. Con el valor anterior, un operador que instalaba
  diez servidores a la vez desde una misma dirección (un NAT, un centro de datos)
  recibía `429` en la tercera.
- **Tabla acotada.** Se usa la misma tabla LRU de `websecurity` que el resto de
  presupuestos (100 000 clientes): al llenarse expulsa el cliente menos
  recientemente usado en O(1), sin recorrer la tabla ni reiniciar a nadie, de
  modo que un origen solo puede desplazar a otros si controla decenas de miles de
  /64 distintos. La saturación se cuenta (`Evictions`) y se registra como mucho
  una vez por minuto. Solo se usa el reloj del hub.
- **`Retry-After`.** El `429` del alta lo lleva, calculado con el reloj del hub.
- **Compuerta propia.** La verificación del código de alta pasa a una tercera
  compuerta Argon2id de 2 plazas, con la misma espera acotada (2 s por petición).
  Las tres compuertas son: agente 4, general 2 (token de dispositivo y
  confirmación de acciones) y alta 2. Memoria máxima concurrente de
  verificación: 8 × 19 MiB = 152 MiB (parámetros reales: `m=19456 KiB`, `t=2`,
  `p=1`). Una ráfaga de altas, o de códigos basura *(que desde la enmienda
  2026-12-17 (II) cuestan como mucho una verificación, y ninguna si el
  identificador no existe)*, satura solo la suya: las
  comprobaciones humanas de dispositivo y de acción dejan de responder `503` por
  ese motivo, y al revés. El hash del token de ingesta que acuña un canje válido
  (`HashTokenContext`) pasa por la misma compuerta de alta y se calcula antes de
  consumir el código: si está saturada, responde `503` con el código sin gastar,
  y N peticiones paralelas con un mismo código válido no pueden reservar N
  espacios de trabajo Argon2id fuera de la cota. Emitir un código (`HashToken`)
  no pasa por compuerta: exige un operador autenticado.
- **Coste por petición.** *(Sustituido por la enmienda 2026-12-17 (II): hoy una
  petición cuesta como mucho una verificación.)* Una petición verifica el código presentado contra cada
  código vigente, uno tras otro: el número de verificaciones es el de códigos
  pendientes (no consumidos y no caducados) y no tiene tope propio más allá de
  que cada código caduca a los 15 minutos y solo los emiten operadores. Con cero
  códigos pendientes no se calcula ningún hash. Rediseñar esa búsqueda queda
  fuera de esta enmienda.
- **Respuestas de «ocupado» con código estable.** El `429` del presupuesto y el
  `503` de la compuerta saturada de `POST /v1/enroll` llevan en el cuerpo JSON
  `"code": "enroll_rate_limited"` y `"code": "enroll_verifier_busy"`
  respectivamente (además de `Retry-After`), en el mismo estilo que
  `host_already_enrolled`. Ambas se dan antes de mirar el código y de consumirlo.
- **`bitacora-agent enroll` reintenta solo esas respuestas.** Ante un `429` o
  `503` **con uno de esos códigos** repite la misma petición, con espera
  acotada: la de `Retry-After` (como máximo 20 s; si falta o no es un número de
  segundos, 1, 2, 4… s) más una dispersión de hasta un 25 %, y como máximo 60 s
  en total entre intentos. Un `429` o `503` sin esos códigos (HTML, sin cuerpo,
  código desconocido) puede ser de un proxy o una CDN, emitido incluso después de
  que el hub confirmara el alta: es un **resultado desconocido** (estado `4`), no
  se reintenta y se muestra una sola vez, acotado y sin caracteres de control. El
  `503` con `enrollment_not_configured` («este hub no tiene alta») es permanente
  y termina con `3`. Un fallo de red, un tiempo agotado o cualquier otro estado
  tampoco se reintentan. El texto de progreso no incluye el código ni el cuerpo
  de la respuesta.
- **Nuevo estado de salida `5`** («hub ocupado»): agotado el plazo con las
  respuestas de «ocupado» del propio hub, no se ha dado de alta nada y el código
  sigue vigente hasta que caduque. Los estados `1`, `3` (el hub respondió que no)
  y `4` (resultado desconocido) conservan su significado. **Límites:** `5` solo se
  da cuando **todas** las respuestas llevaron el código del hub; un hub anterior
  a esta enmienda (sin códigos) o un proxy que sustituya la respuesta da `4`. En
  `--replace`, `4` hace que el instalador restaure los ficheros anteriores pero
  avise de que el hub pudo haber revocado ese token y de que hay que emitir un
  código nuevo para ese servidor; con `5` el token anterior sigue vigente y el
  instalador solo pide repetir la orden. El instalador (ADR-0032) muestra, con
  `5`, que no se inscribió nada y que basta repetir la misma orden en unos
  segundos.

**Qué protege y qué no.** Con `BITACORA_TRUSTED_PROXY_CIDRS` configurado, un
cliente que envía basura solo agota **su** presupuesto; los demás siguen
dándose de alta. Sin configurar y detrás de un proxy privado, no hay presupuesto
por cliente: quedan el tamaño máximo del cuerpo, los 160 bits del código, la
compuerta acotada (que puede contestar `503` a altas legítimas mientras dure un
ataque sostenido de códigos basura con códigos pendientes; *tras la enmienda
2026-12-17 (II) solo un identificador pendiente acertado ocupa una plaza, y solo
con códigos heredados una cadena de 27 caracteres cuesta más de una
verificación*) y el reintento del
agente, solo para las peticiones que traen cabeceras de reenvío (caso 4). Un par directo con dirección pública conserva el presupuesto por
dirección de siempre, y un cliente directo en una red privada, también (con la
salvedad del caso 4 de arriba). No se añade ningún límite global.

**Efecto lateral que se evita.** Que el agente solo reintente las respuestas
con el código del hub evita que un `503` o `429` emitido por un proxy después de
que el hub procesara la petición haga reintentar, reciba `401` (código ya
gastado) y se informe de un «hub ocupado» falso.

## Enmienda 2026-12-17 (II): un código cuesta como mucho una verificación

**Problema.** Presentar un código recorría **todos** los códigos pendientes y
calculaba un Argon2id contra cada uno hasta dar con el que coincidía. Una sola
petición con un código basura costaba N verificaciones (N = códigos pendientes),
todas por la compuerta de verificación de altas (2 plazas). El presupuesto por
cliente limita las peticiones de un cliente, no el trabajo de cada una: quien
enviaba códigos basura podía mantener la compuerta saturada y las altas legítimas
recibían `503` con `enroll_verifier_busy`.

**Decisión.**

- **Formato.** Los códigos nuevos son una sola cadena que se copia como un único
  valor: `<id>-<secreto>`. Ambas partes son base32 en minúsculas sin relleno
  (alfabeto `a-z` y `2-7`), de modo que no hay caracteres que el shell
  interprete ni que se confundan al leer (`0`/`o`, `1`/`l`/`i`), y el separador
  `-` no pertenece al alfabeto, así que la división no es ambigua. Ejemplo con
  caracteres inventados: `abcdefghijklmnop-abcdefghijklmnopqrstuvwxyzabcdef`
  (16 + 1 + 32 = 49 caracteres). Cabe en lo que ya aceptan el instalador
  (`[A-Za-z0-9_-]{16,128}`), el panel y la comprobación de la orden pegada, así
  que no cambian. El identificador son 80 bits aleatorios, independientes del
  secreto: con códigos que viven 15 minutos y solo emiten operadores, una
  colisión entre pendientes es despreciable. El secreto conserva los **160
  bits** de entropía que tenía todo el código.
- **Almacén.** `enrollment_codes` gana la columna `lookup_id` (anulable), con un
  índice **único parcial** (`WHERE lookup_id IS NOT NULL`). La migración sigue el
  mecanismo de ADR-0027 (`PRAGMA table_info`, solo se añade lo que falta) y crea
  el índice después de la columna; abrir dos veces es inocuo. No hay variante
  Postgres de esta tabla: `tokens.db` es SQLite.
- **Qué cubre el hash.** El Argon2id cubre la **cadena completa**, identificador
  incluido, no solo el secreto. Así el identificador queda ligado al secreto: si
  alguien con acceso de escritura al fichero cambia el `lookup_id` de una fila
  por el de otra, el código original deja de coincidir con la fila movida y un
  código reconstruido con el identificador nuevo tampoco verifica. Hashear solo
  el secreto haría que el intercambio de identificadores fuese algo con
  significado. Esto no reduce lo que protege ADR-0027: una copia de `tokens.db`
  sigue sin contener nada presentable al hub, porque el identificador es solo la
  mitad pública del código.
- **Búsqueda.** La cadena presentada se clasifica **antes** de tocar el almacén o
  una plaza de la compuerta:
  1. Ni formato nuevo ni heredado (vacía, de más de 128 caracteres, con
     caracteres fuera de `[A-Za-z0-9_-]`, o de una longitud que ningún código
     tiene): rechazada sin consultar la base de datos, sin plaza y **cero**
     derivaciones. El tamaño ya estaba acotado antes de llegar aquí (cuerpo
     máximo de 16 KiB) y se vuelve a acotar a 128 antes de analizar o hashear.
  2. Formato nuevo (`<16>-<32>` en `a-z2-7`): se busca la fila con ese
     identificador que esté vigente. Si no hay ninguna, **cero** derivaciones y
     ninguna plaza; si la hay, **exactamente una** verificación contra esa fila.
     Un código con formato nuevo nunca se comprueba contra filas heredadas.
  3. Formato heredado (27 caracteres base64url, la longitud de todo código
     emitido hasta ahora): solo se comprueba contra las filas **sin**
     identificador.
- **Unicidad.** El índice único acota a una las filas con un mismo
  identificador. Si al guardar un código su identificador ya existe, el almacén
  devuelve `ErrEnrollmentCodeIDTaken` y el hub acuña otro código (hasta 5
  intentos), sin que el operador lo vea. Los identificadores de filas caducadas o
  gastadas siguen ocupando el índice; con 80 bits no importa.
- **Códigos heredados.** Los códigos pendientes creados antes de la migración no
  se invalidan: quedan con `lookup_id` nulo y se canjean como siempre. Mientras
  haya filas heredadas pendientes, una cadena de 27 caracteres cuesta una
  verificación por cada una de ellas, y solo por ellas. Ese coste residual
  **desaparece cuando caduca el último código heredado**: el TTL de un código es
  de 15 minutos (`DefaultEnrollmentCodeTTL`), así que 15 minutos después de
  actualizar el hub ya no queda ninguno, y el hub no emite ya el formato antiguo.
  El almacén se niega a guardar un código que no sea de ninguno de los dos
  formatos, porque ninguna cadena presentada podría coincidir con él.
- **La respuesta no cambia.** Identificador desconocido, secreto erróneo, código
  caducado y código ya canjeado dan la misma respuesta en cuerpo y estado
  (`401`, `enrollRejection`), como antes. Un código con identificador conocido y
  secreto erróneo no se gasta: puede seguir usándose.

**Diferencia de tiempos que se acepta.** Un identificador desconocido no calcula
ningún hash y uno conocido calcula uno, así que quien mide tiempos puede
distinguirlos. Se acepta a propósito: el identificador no es un secreto. Lo que
aprende un observador es que **existe un código pendiente con ese identificador**.
No le sirve para dar de alta nada: lo que autoriza el alta es el secreto de 160
bits, que no se puede adivinar a ninguna tasa y que solo se verifica con una
comprobación Argon2id en tiempo constante. Tampoco le permite sondear
identificadores de forma útil: son 80 bits, de modo que acertar uno por azar no es
viable, y acertar el identificador sin el secreto no gasta el código. Los
identificadores no aparecen en ninguna respuesta del hub (el código solo se
muestra una vez, a quien lo pidió) ni en el registro.

**Coste aceptado.**

- Los códigos son más largos (49 caracteres frente a 27). Se pegan, no se
  teclean, y la orden de instalación ya los lleva dentro de una tubería.
- El identificador se guarda en claro en `tokens.db`. Es la mitad pública del
  código y por sí sola no autoriza nada (ver arriba).
- Durante los 15 minutos siguientes a actualizar, con códigos heredados
  pendientes, el coste de una cadena de 27 caracteres sigue siendo una
  verificación por código heredado. Después, ninguno.
- Se mantiene la propiedad de ADR-0027 en la compuerta: la verificación del
  código y el hash del token de ingesta que acuña un canje válido pasan por la
  compuerta de altas, y este último se calcula antes de consumir el código, de
  modo que una compuerta saturada deja el código sin gastar. Una prueba lo fija
  para el paso del hash.

**Qué protege.** Una petición con un código basura ya no puede costar N
verificaciones: cuesta cero salvo que acierte un identificador pendiente, y
entonces una. La compuerta de verificación deja de ser un recurso que se agota
con códigos inventados; solo lo ocupan peticiones que presentan un identificador
real.
