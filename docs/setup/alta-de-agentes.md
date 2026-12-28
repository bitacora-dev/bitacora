# Alta de agentes y ciclo de vida del token

Implementa [ADR-0008](../adr/0008-transporte-autenticacion-y-buffer.md) y
[ADR-0027](../adr/0027-alta-de-agentes-y-ciclo-de-vida-del-token.md), con el
modelo de privilegios de [ADR-0005](../adr/0005-modelo-de-privilegios.md) y los
permisos por servidor de
[ADR-0023](../adr/0023-autenticacion-local-y-alcance-por-servidor.md).

Cada agente tiene **un token propio**, vinculado a su `host_id`. El hub guarda
solo su hash Argon2id: el token en claro se ve **una sola vez**, cuando se
emite. No hay comando, endpoint ni fichero que lo vuelva a mostrar. Si lo
pierdes, **rota**; no lo busques.

## Lo que conviene saber antes

| Hecho | Por qué importa |
| --- | --- |
| El token va vinculado a un `host_id` | El hub rechaza un lote cuyo `host_id` no coincida. Un agente comprometido no puede falsificar datos de otra máquina. |
| El hub guarda solo el hash | Un volcado de `tokens.db` no contiene nada que se le pueda presentar al hub. |
| Revocar surte efecto en la petición siguiente | No hay caché de tokens verificados en el camino de ingesta. |
| Revocar **no** borra nada | La fila sobrevive con su `revoked_at`, para que la auditoría pueda responder «fue válido hasta cuándo». |
| Un agente revocado **no pierde datos** | Sigue acumulando en su buffer local (hasta 2 h o 256 MB). Al rotarlo, recupera el atraso. |
| `tokens.db` pertenece al usuario `bitacora` | El hub no corre como root. Los comandos locales se ejecutan como ese usuario. |

## Camino recomendado: código de alta de un solo uso

Evita el copia-y-pega del token entre máquinas. Lo que viaja es un código que
**caduca en 15 minutos y vale una sola vez**.

### 1. Pide el código en el hub

Desde la interfaz web («Añadir servidor») o directamente contra la API. La
**única credencial válida es una sesión humana con permiso `operate`**: el token de
dispositivo es de solo lectura y esta llamada (igual que crear hosts, rotar o
revocar credenciales) ya no lo acepta (ADR-0014). Como la sesión va en una cookie,
el hub exige además que la petición declare su origen: sin `Origin` (o `Referer`)
del propio hub responde 403.

```bash
curl -s -X POST https://hub.tu-tailnet.ts.net/v1/enrollments \
  -H "Cookie: $BITACORA_SESSION_COOKIE" \
  -H "Origin: https://hub.tu-tailnet.ts.net" \
  -H 'Content-Type: application/json' \
  -d '{"name":"vps-berlin"}'
```

```json
{
  "code": "k7m2qx4wnb3tdfhj-6s2yw5uopb3raqzx7ke4dcvhnmgt4juf",
  "label": "vps-berlin",
  "expires_at": "2026-11-18T13:25:07Z",
  "enroll_command": "bitacora-agent enroll -hub https://hub.tu-tailnet.ts.net -code -"
}
```

El código es una sola cadena de 49 caracteres: un identificador de 16 (`a-z`
y `2-7`), un guion y un secreto de 32 caracteres del mismo alfabeto. Se copia
y se pega entero. El identificador no es secreto: solo sirve para que el hub
encuentre qué código es y no tenga que probar todos los pendientes; lo que
autoriza el alta es el secreto. Los códigos emitidos antes de este formato
(27 caracteres) siguen valiendo hasta que caducan.

Un código normal **solo da de alta servidores que no existen**. Si la máquina
**ya está dada de alta** (reinstalas el agente, no el sistema), el hub rechaza
un código normal con `409` y el código de error `host_already_enrolled`, sin
tocar el servidor. **El código queda gastado**: hace falta uno nuevo, y debe ser uno
**fijado a ese servidor**, desde su página del panel («Reinstalar este
servidor») o por la API:

```bash
  -d '{"name":"vps-berlin","host_id":"01JEXISTING..."}'
```

Al canjear un código fijado, el hub emite la credencial nueva y **revoca todas
las anteriores** de ese servidor en la misma operación; el histórico se
conserva. También sirve para recuperar un servidor cuyas credenciales se
revocaron. Un código fijado a un servidor no se puede canjear para otro.

### 2. Canjéalo en la máquina nueva

```bash
# Como root, o como un usuario que pueda escribir /etc/bitacora.
read -rs CODE          # lo pegas aquí; no queda en el historial
printf '%s' "$CODE" | sudo bitacora-agent enroll \
  -hub https://hub.tu-tailnet.ts.net -code -
```

```
enrolled as 01JENROLLED...
  host_id: /var/lib/bitacora/host_id
  token:   /etc/bitacora/token (group bitacora, mode 0640)
```

El token **no se imprime**: ya está en disco. El comando escribe
`/etc/bitacora/token` como `root:bitacora` con modo `0640` (ADR-0020, ADR-0032:
el agente corre como `bitacora` y no podría leer un `0600` de `root`) y persiste
el `host_id` que el hub asignó. Si el grupo `bitacora` todavía no existe, lo
deja en `0600` y lo dice.

> **Pasa el código por una tubería, no como argumento.** `-code <CODE>` deja el
> secreto en el historial del shell y en `/proc/<pid>/cmdline`, que cualquier
> usuario de la máquina puede leer mientras el proceso vive. `-code -` (o
> ninguna de las dos, que también lee de la entrada estándar) lo evita. Si
> necesitas una variable, `BITACORA_ENROLL_CODE` sirve, pero el entorno de un
> proceso también es legible por su propietario.

### La orden del panel y la lista de procesos

La orden que genera el panel («Añadir servidor», «Reinstalar este servidor»)
no pasa el código como argumento de ningún proceso: lo envía `printf`, una
orden interna del shell, como primera línea de la tubería que lleva el
instalador hasta `bash`. No aparece en `ps` ni en `/proc/<pid>/cmdline`, y no
depende de lo que conserve `sudo` del entorno. Como root y sin `sudo`, quita
`sudo ` de la orden; necesita un shell POSIX. Si el código no
llega, el instalador se detiene antes de cambiar nada y lo dice. Si la
descarga del instalador falla (hub inaccesible, DNS, TLS, error HTTP) o llega
vacía o cortada antes de la última línea, la orden imprime en stderr «could not
download the installer; nothing was installed» y termina con estado distinto
de cero, sin instalar nada; si el instalador llegó a arrancar y falla, conserva
su propio estado y su propio mensaje. Si la respuesta es otra cosa (por
ejemplo una página HTML de un proxy), `bash` da un error de sintaxis y termina
con estado 2, sin ese mensaje, y tampoco instala nada. Una descarga cortada a
medias nunca ejecuta el instalador. La orden
pegada queda en el historial del shell con el código; es de un solo uso y
caduca en 15 minutos (la entrada del historial permanece; lo que caduca es el
código). Detalle en ADR-0032, enmienda de 2026-12-14.

**Dónde pegarla.** En un shell interactivo del propio servidor. Envuelta en
`ssh host '<orden>'` o en `bash -c '<orden>'`, el código vuelve a la línea de
órdenes de ese proceso. Con la grabación de entrada de sudo (`log_input`)
activada, `sudo` registra el contenido de la tubería, código incluido; el
registro ordinario de `sudo` solo recoge su propia línea de órdenes, que no
lleva el código. No sirve en `fish` ni en `csh`/`tcsh`.


### Varios servidores a la vez y el proxy inverso

Puedes pegar la orden en varios servidores al mismo tiempo (cada uno con su
propio código). Cada cliente tiene un presupuesto de diez intentos de golpe y
uno cada dos segundos en `POST /v1/enroll`, y el hub verifica los códigos con
una compuerta propia de dos cálculos Argon2id simultáneos (19 MiB cada uno): si
una ráfaga la satura, el hub responde `503` con `Retry-After` y el agente
reintenta solo, así que diez altas simultáneas terminan, unos segundos más
tarde las últimas, sin que tengas que hacer nada.

Si el hub está detrás de un proxy inverso (Traefik, Caddy, nginx, Dokploy, un
túnel…), configura **`BITACORA_TRUSTED_PROXY_CIDRS`** con el CIDR desde el que
el proxy llega al hub (por ejemplo la red del contenedor o `127.0.0.1/32`):

```bash
BITACORA_TRUSTED_PROXY_CIDRS=172.18.0.0/16
```

Con eso el hub toma la dirección del cliente de `X-Forwarded-For` (leyéndola
desde la derecha y saltando los saltos de confianza) **solo** si la conexión
directa viene de ese CIDR; de cualquier otro origen se ignora la cabecera.

> **Requisito del proxy: sobrescribir o eliminar `CF-Connecting-IP`.** Desde
> cualquier par de confianza el hub da prioridad a `CF-Connecting-IP` sobre
> `X-Forwarded-For` (es correcto tras Cloudflare, que la fija él mismo). Si tu
> proxy no es Cloudflare y deja pasar esa cabecera tal como la envía el cliente,
> ese cliente puede elegir su propia dirección, cargar el presupuesto a la de
> otro o nombrar una dirección de confianza para quedar sin presupuesto. Tu
> proxy debe además **sobrescribir** (o añadir al final) `X-Forwarded-For`. Solo
> con eso no se puede falsificar una dirección para obtener un presupuesto
> nuevo. Ver [blindaje-origen-cloudflare.md](blindaje-origen-cloudflare.md).

Cada cliente queda entonces con su propio presupuesto, y uno que envía basura
solo agota el suyo. Las direcciones IPv6 comparten presupuesto por /64.

**Sin esa variable**:

- Un cliente que conecta **directamente** (con una dirección pública, o desde la
  LAN o el puente de Docker sin enviar cabeceras de reenvío) conserva su
  presupuesto por dirección.
- Una petición que llega con cabeceras de reenvío (`X-Forwarded-For`, `Forwarded`,
  `X-Real-IP`, `CF-Connecting-IP`) desde una dirección de loopback, privada o de
  enlace local se presume que viene de un proxy compartido por todos: el hub no
  puede distinguir clientes, así que **no aplica presupuesto por cliente al
  alta** (aplicarlo permitiría que un extraño lo agotase para todos). Eso
  significa también que, en una red privada, un cliente directo puede escapar de
  su presupuesto añadiendo una cabecera falsa: ahí el presupuesto solo protege de
  inundaciones accidentales. Los presupuestos de inicio de sesión, emparejamiento
  y descarga del agente se cargan a la dirección del proxy.
- Quedan el tamaño máximo del cuerpo, los 160 bits del código, la compuerta de
  verificación y el reintento del agente. Al llegar la primera petición con
  cabeceras de reenvío el hub escribe **un** aviso en el registro.

> **Proxy que no añade la cabecera de la dirección del cliente.** Un proxy en
> modo TCP o de paso directo (passthrough) y muchos túneles no envían
> `X-Forwarded-For` ni `CF-Connecting-IP`: el hub solo ve la dirección del
> proxy, y el resultado depende de la variable:
>
> - **Sin `BITACORA_TRUSTED_PROXY_CIDRS`** y sin cabecera, todos los clientes
>   comparten el presupuesto de la dirección del proxy (diez intentos de golpe,
>   luego uno cada dos segundos). Un solo cliente que envíe basura puede
>   agotarlo y los demás reciben `429` hasta que se reponga.
> - **Con `BITACORA_TRUSTED_PROXY_CIDRS`** que incluye al proxy, pero un proxy
>   que sigue sin enviar la cabecera, desaparece ese bloqueo compartido, pero
>   **no hay ningún presupuesto por cliente**: la petición no puede atribuirse
>   a nadie y no se limita por cliente.
>
> Para que cada cliente tenga el suyo hacen falta las dos cosas: un proxy que
> **fije** la cabecera con la dirección que ve y `BITACORA_TRUSTED_PROXY_CIDRS`
> con el CIDR de ese proxy. Lo que
> acota el trabajo del hub en cualquier caso no es el presupuesto, sino la
> compuerta de verificación, y como cada petición cuesta como mucho una
> verificación Argon2id (y ninguna si el código no tiene el formato o el
> identificador no existe), una ráfaga de basura ya no la satura (salvo, durante los 15 minutos siguientes
> a actualizar el hub, con códigos antiguos aún pendientes).

### 3. Deja los permisos que pide la unidad y arranca

`bitacora-agent enroll` fija el **modo**; el **propietario** lo fijas tú,
porque el demonio no corre como root (ADR-0005) y no puede hacerlo por sí
mismo:

```bash
sudo chown root:bitacora /etc/bitacora/token
sudo systemctl enable --now bitacora-agent
```

### Flags de `bitacora-agent enroll`

| Flag | Por omisión | Qué hace |
| --- | --- | --- |
| `-hub URL` | `BITACORA_HUB_URL` | URL base del hub. Obligatoria. |
| `-code CODE` | `BITACORA_ENROLL_CODE` | El código. `-`, o vacía, lee de la entrada estándar. |
| `-token-file PATH` | `/etc/bitacora/token` | Dónde escribir el token. |
| `-host-id-path PATH` | `/var/lib/bitacora/host_id` | Dónde vive el `host_id` persistente. |
| `-force` | — | Sobrescribe un token existente. Sin esto, se niega. |

Si el hub responde `429` (demasiados intentos desde tu dirección) o `503`
(verificación ocupada) **con su código estable** (`enroll_rate_limited` o
`enroll_verifier_busy` en el cuerpo JSON), el comando **repite la misma
petición** esperando lo que indica `Retry-After` (como máximo 20 s por espera,
60 s en total). No se gasta el código: el hub contesta antes de consumirlo. Un
`429` o `503` sin ese código (la página de un proxy o de una CDN) puede haberse
emitido después de que el hub confirmara el alta, así que no se reintenta y se
trata como resultado desconocido (estado `4`).

Estados de salida: `0` hecho; `1` no se envió nada al hub; `3` el hub respondió
que no (código rechazado, ya canjeado o caducado, `host_id` ya existente): hace
falta un código nuevo; `4` resultado desconocido (tiempo agotado, red, respuesta
ilegible o fallo al escribir los ficheros): el hub pudo haber confirmado el alta;
`5` hub ocupado: pasó el plazo de reintentos y todas las respuestas fueron las de
«ocupado» del propio hub, así que **no se dio de alta nada**. El código sigue
valiendo hasta que caduque, y basta repetir la misma orden unos segundos
después. Con `4` en modo `--replace`, el instalador restaura los ficheros
anteriores pero avisa de que el hub pudo haber revocado ese token; con `5` el
token anterior sigue vigente. Un hub anterior a esta versión (sin códigos
estables) da `4`, no `5`.

Sin `-force`, un token ya existente **no se sobrescribe**: un comando mal
teclado desconectaría un agente que funciona, y el token que reemplazó no se
puede recuperar. Un `host_id` distinto del que ya hay en disco tampoco se
reemplaza sin `-force`, porque eso desvincula la máquina de su propio
histórico.

## Camino local: `bita agent`

Opera sobre el `tokens.db` del hub, **no sobre su API**. Funciona con el hub
caído y antes de que exista ningún dispositivo emparejado, que es justo cuando
más falta hace mirar o reemplazar una credencial.

El fichero pertenece al usuario sin privilegios del hub, así que se ejecuta
como ese usuario:

```bash
sudo -u bitacora bita agent list
```

| Comando | Qué hace |
| --- | --- |
| `bita agent create <nombre> [-host-id ID]` | Mina una credencial y la imprime una sola vez. |
| `bita agent list` | Qué agentes hay, su estado, desde cuándo y cuándo se les oyó. |
| `bita agent revoke <nombre>` | Corta la credencial. La siguiente petición del agente se rechaza. |
| `bita agent rotate <nombre> [-grace D]` | Mina el reemplazo y retira la anterior. |

Todos aceptan `-data-dir` (por omisión `/var/lib/bitacora`), y las flags pueden
ir antes o después del nombre.

```
$ sudo -u bitacora bita agent list
NAME        HOST_ID                     STATUS    CREATED               LAST SEEN
vps-berlin  01JHZ8...                   active    2026-11-18T09:12:00Z  2026-11-18T13:05:00Z
nas         01JHZA...                   rotating  2026-11-18T09:14:00Z  2026-11-18T13:05:12Z
viejo-vps   01JH9Q...                   revoked   2026-10-02T11:40:00Z  2026-11-01T08:21:00Z

1 enrollment code(s) issued and not yet redeemed
```

- `rotating` — se rotó y la credencial anterior aún está dentro de su ventana
  de gracia.
- `expired` — la ventana se agotó sin que se instalara el reemplazo. El agente
  está callado y sabes por qué.
- `(unnamed)` — credencial creada con `bitacora-hub -add-token` o heredada de
  un `tokens.db` anterior a ADR-0027. Sigue valiendo; rótala para ponerle
  nombre.

### Rotar

```bash
# Por omisión: la credencial anterior sigue valiendo 15 minutos.
sudo -u bitacora bita agent rotate vps-berlin

# Si crees que el token está comprometido: muere ya.
sudo -u bitacora bita agent rotate vps-berlin -grace 0
```

La ventana de gracia existe porque rotar **no reinstala el agente**: hay un
hueco entre minar el reemplazo e instalarlo, y durante ese hueco el agente
tiene que seguir enviando. Instala el token nuevo antes de que se agote:

```bash
printf '%s\n' "$NUEVO_TOKEN" | sudo install -m 0640 -o root -g bitacora /dev/stdin /etc/bitacora/token
sudo systemctl restart bitacora-agent
```

## Desde la API

| Endpoint | Auth | Qué hace |
| --- | --- | --- |
| `POST /v1/enrollments` | sesión humana con `operate` | Emite un código de alta de un solo uso. |
| `POST /v1/enroll` | solo el código | Lo canjea por `host_id` + token. Límite de tasa por cliente (ver «Varios servidores a la vez y el proxy inverso»); `429`/`503` llevan `Retry-After`. |
| `GET /v1/hosts` | token de dispositivo o sesión humana | Incluye `status`, `created_at`, `token_last_seen_at` y `revoked`. |
| `POST /v1/hosts/{id}/revoke` | sesión humana con `operate` | Revoca las credenciales del host. |
| `POST /v1/hosts/{id}/rotate` | sesión humana con `operate` | Mina el reemplazo. `{"grace_seconds":0}` para corte inmediato. |

`POST /v1/hosts` sigue existiendo: emite el token directamente, sin código
intermedio, pero **solo para un host que no existe**. Con un `host_id` que ya
existe (con credenciales, aunque estén todas revocadas, o solo con registro de
host) responde `409` con `host_already_enrolled` y no escribe nada. Para
cambiar la credencial de un servidor existente, rota (`/rotate`) o usa un
código fijado a ese servidor.

Una persona con sesión necesita `operate` **sobre ese host**: ver un servidor
no autoriza a cortarle la telemetría (ADR-0023), y un host que no puede operar
se le responde como inexistente, no como prohibido.

## Modelo de amenaza

**Fuerza bruta del código.** 160 bits de entropía en el secreto (más un
identificador público de 80 bits que no suma), caducidad de 15 minutos, un
solo uso y presupuesto por cliente en `POST /v1/enroll` (diez intentos de
golpe, luego uno cada dos segundos). El presupuesto se cuenta por dirección de
cliente —la que resuelve `BITACORA_TRUSTED_PROXY_CIDRS`—, no por puerto de
origen: abrir una conexión nueva no lo reinicia. La tabla de presupuestos está
acotada y, al llenarse, expulsa al cliente menos reciente en lugar de
reiniciarse.

**Enumeración.** Un código desconocido, uno caducado y uno ya canjeado
responden exactamente lo mismo. No hay forma de distinguirlos, ni de saber si
un `host_id` existe sin tener un código válido. Con un código válido sin fijar,
un `host_id` ya existente se responde con `409 host_already_enrolled`: solo
quien tiene un código vigente puede saberlo, y esa respuesta gasta el código, así que un código no sirve
para sondear varios identificadores.

**Reutilización.** El consumo es atómico en la base de datos: dos peticiones
con el mismo código válido compiten y gana exactamente una. Un código
presentado con un `host_id` que contradice el que tiene fijado se consume
igualmente, para que no sirva como oráculo de identificadores.

**El código en el historial.** Pásalo por una tubería (`-code -`). Un argumento
queda en el historial del shell y en la lista de procesos.

**El token en tránsito.** Con el código de alta, el token en claro solo existe
en la respuesta de `POST /v1/enroll` y en el fichero `root:bitacora 0640` que
el comando escribe. Nunca pasa por un portapapeles ni por un canal de mensajería.

**Red.** Nada de esto sustituye a ADR-0008: el puerto de ingesta no escucha en
`0.0.0.0`, y fuera del tailnet TLS es obligatorio. Un código de alta por HTTP
en claro fuera del tailnet es un código leído por quien esté en medio.

## Qué hacer si

| Situación | Qué hacer |
| --- | --- |
| Perdiste el token de un agente | `bita agent rotate <nombre>`. No se puede recuperar. |
| Crees que un token está comprometido | `bita agent rotate <nombre> -grace 0`, instala el nuevo y reinicia el agente. |
| Retiras una máquina | `bita agent revoke <nombre>`. La fila queda, con su fecha de revocación. |
| Un código caducó sin usarse | Pide otro. El anterior ya no vale para nada. |
| `bitacora-agent enroll` sale con `5` («hub ocupado») | No se dio de alta nada y el código sigue vigente: repite la misma orden unos segundos después. |
| `no token store at ...` | `-data-dir` no apunta al directorio del hub, o el hub no ha arrancado nunca. |
| `cannot read ... permission denied` | Te falta ejecutarlo como el usuario del hub: `sudo -u bitacora`. |
