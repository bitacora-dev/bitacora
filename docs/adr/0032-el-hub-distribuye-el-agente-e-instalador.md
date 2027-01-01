# ADR-0032: El hub distribuye el agente Linux y su instalador

- **Estado:** Aceptado
- **Fecha:** 2026-12-07
- **Amplía a:** ADR-0020 y ADR-0027 (no los sustituye)

## Contexto

«Añadir servidor» muestra hoy un bloque de órdenes que no funciona en una
máquina nueva: da por hecho que el grupo `bitacora` existe, que
`bitacora-agent` está instalado y que hay una unidad de systemd, y termina
arrancando el agente en primer plano como root, lo que contradice ADR-0005.
Quien lo pega en un VPS recién creado obtiene tres errores y ningún servidor.

Lo que falta no es un guion mejor, sino una decisión que ningún ADR toma:
**de dónde sale el binario**. ADR-0020 decide qué artefacto se instala (Linux
amd64 con `CGO_ENABLED=1` y journald) y que lo construye CI, pero no dónde
queda disponible para una máquina observada. Hoy solo existe como artefacto de
GitHub Actions: caduca, exige una cuenta con acceso y no tiene versión estable
que citar. No hay releases, ni repositorio de paquetes.

Hechos que condicionan la decisión:

- El hub se despliega como imagen de contenedor (`ghcr.io/bitacora-dev/`), de
  base Alpine y compilada sin CGO. El agente con journald necesita glibc y
  `libsystemd`: no puede compilarse en esa misma etapa.
- Toda máquina que va a tener un agente alcanza ya al hub por HTTPS: es la
  condición para que el agente funcione.
- ADR-0027 ya define el alta por código de un solo uso y
  `bitacora-agent enroll`, que canjea el código y escribe `host_id` y token.
  El panel todavía no lo usa: entrega el token permanente en claro.
- ADR-0012 prohíbe que el producto ejecute órdenes. Un instalador que lanza el
  operador como root no es el producto en ejecución, igual que no lo es
  `packaging/scripts/provision-user.sh`.
- El 2026-12-06 se movió un agente ya instalado de un hub a otro a mano. Tres
  cosas fallaron y ninguna estaba escrita: el instalador no puede suponer una
  máquina limpia; los lotes en cola bajo el `host_id` anterior reciben 403 del
  hub nuevo y el agente los reintenta sin fin, bloqueando la cola; y un token
  pegado en un campo oculto se pegó tres veces sin que nada lo detectara.

## Decisión

### El hub sirve el agente que le corresponde

La imagen del hub incluye, como fichero, el artefacto del agente Linux amd64
con journald de ADR-0020, **construido en la misma construcción de imagen y
desde el mismo commit**. Una etapa separada con glibc y `libsystemd-dev` lo
compila y pasa la comprobación de ADR-0020 (ausencia de la cadena
`requires cgo and libsystemd`); la etapa final solo lo copia. El hub **no lo
ejecuta nunca**: lo lee y lo sirve.

El hub expone tres rutas de solo lectura, sin autenticación:

- `GET /v1/agent/install.sh` — el instalador;
- `GET /v1/agent/linux-amd64.tar.gz` — el paquete: el agente, los helpers y
  sus unidades (véase «Los helpers viajan en el mismo paquete»);
- `GET /v1/agent/linux-amd64.tar.gz.sha256` — su huella.

No llevan autenticación porque no entregan ningún secreto: los binarios son
código público y el instalador no contiene credenciales. Si el hub se
ejecuta sin el artefacto (una compilación local, un despliegue que no parte de
la imagen), las tres rutas responden 404 y el panel lo dice en vez de mostrar
una orden que no va a funcionar.

Agente y hub quedan así en la misma versión por construcción. No hay
actualización automática: el agente no se sustituye a sí mismo (ADR-0012).
Actualizarlo es volver a ejecutar el instalador.

### Los helpers viajan en el mismo paquete

Un agente sin sus helpers no ve discos, VPN ni actualizaciones pendientes, y
el 2026-12-07 hubo que montar a mano un paquete con agente, helpers y unidades
para una máquina real. El hub sirve ese paquete, no un binario suelto.

El paquete contiene, construido desde el mismo commit que el hub:

- `bitacora-agent` (con journald, ADR-0020) y `bitacora-run`;
- los helpers `bitacora-smart`, `bitacora-vpn`, `bitacora-dnf` y
  `bitacora-package-executor`, que son Go puro y se compilan sin CGO;
- las unidades de `packaging/systemd/` y `provision-user.sh`, **sin
  modificar**: son los mismos ficheros que CI prueba con
  `check-helper-units.sh` y `check-package-executor.sh`;
- un `SHA256SUMS` de cada fichero y el commit de origen.

El instalador copia todos los binarios y todas las unidades, porque un
fichero instalado y sin habilitar no hace nada. Lo que **habilita** depende
de cada helper:

| Helper | Qué hace | Lo habilita el instalador |
|---|---|---|
| `bitacora-smart` | Lee SMART de los discos (ADR-0005) | Sí, siempre. Sin `smartctl` lo avisa y el helper informa del error. |
| `bitacora-dnf` | Consulta actualizaciones en hosts dnf (ADR-0017) | Solo si la máquina tiene `dnf`. |
| `bitacora-vpn` | Lee el estado de WireGuard (ADR-0016) | Solo si se pide (`--with-vpn`). No aísla la red y lleva `CAP_NET_ADMIN`: es más privilegio del que una máquina sin VPN debe conceder. |
| `bitacora-package-executor` | Ejecuta `apt` a petición confirmada (ADR-0022) | **Nunca.** |

El ejecutor de paquetes es el único helper que cambia la máquina, y ADR-0022
lo quiere deshabilitado por defecto y habilitado por el operador en cada
host. El instalador deja su binario y sus unidades en disco y no activa
`bitacora-package-executor.path`, no crea `/etc/bitacora/actions.json` ni lo
lee. Habilitarlo sigue siendo el procedimiento manual de
`packaging/README.md`. Este ADR no abre ningún camino para que el panel o una
opción del instalador lo enciendan.

Al actualizar una instalación existente, el instalador:

- sustituye binarios y unidades, y conserva el estado de habilitación que
  encuentre: no enciende un helper que el operador apagó ni apaga uno que
  encendió;
- no toca los *drop-ins* locales (`*.service.d/`) ni `actions.json`;
- no actúa si `bitacora-package-executor.service` está en marcha, y si hay
  peticiones de paquetes preparadas y sin ejecutar las aparta junto a la
  copia de seguridad en vez de dejarlas correr con el ejecutor nuevo;
- guarda copia fechada de todo lo que sustituye y escribe junto a ella un
  guion que lo restaura.

### Una sola línea, con un código de un solo uso

El panel muestra una única orden para pegar como root. Descarga el instalador
del hub por HTTPS y le pasa un **código de alta** de ADR-0027, no el token:

- el panel pide el código con `POST /v1/enrollments`; el token de ingesta deja
  de mostrarse y de viajar por el portapapeles;
- el código va dentro de la orden pegada. Queda en el historial del shell,
  pero es de un solo uso, caduca en 15 minutos y se consume segundos después;
  se acepta ese rastro a cambio de que no haya nada que teclear ni que pegar
  por separado (la enmienda de 2026-12-14, al final, cambia por dónde viaja
  el código dentro de esa orden);
- la orden solo se genera para un hub servido por HTTPS.

### Qué hace el instalador, y en qué orden

1. **Comprueba antes de tocar nada:** root, systemd, amd64, glibc suficiente y
   herramientas necesarias. Si algo falta, se detiene con un mensaje que dice
   qué falta y no deja nada a medias.
2. **Detecta una instalación previa.** Si ya hay `host_id` o token, se detiene
   y lo explica, salvo que se le pida expresamente sustituirla. En ese caso
   para el servicio, guarda copia fechada de `host_id`, token y `agent.env`, y
   **aparta la cola de salida**, porque sus lotes pertenecen al `host_id`
   anterior y el hub nuevo los rechazará siempre.
3. Descarga el paquete, verifica su huella y la de cada fichero que contiene,
   y repite la comprobación de ADR-0020 sobre el agente.
4. Crea usuario, grupo y directorios con **el mismo
   `provision-user.sh` del repositorio**, e instala los binarios, las
   unidades y el fichero de entorno de `packaging/systemd/`. Esos ficheros
   llegan en el paquete tal cual están en el repositorio; el instalador no
   lleva una copia reescrita.
5. Escribe `agent.env` con la URL del hub y canjea el código con
   `bitacora-agent enroll`.
6. Deja el token como `root:bitacora 0640` y `/etc/bitacora` como `0750`, que
   es lo que ADR-0020 fija y lo que el agente sin privilegios necesita para
   leerlo.
7. Habilita y arranca `bitacora-agent.service`, que corre como `bitacora`
   (ADR-0005), y los helpers que correspondan según la tabla anterior.
   Termina diciendo qué quedó activo y qué no.

Volver a ejecutarlo sobre una instalación sana del mismo hub, sin código, es
inocuo: actualiza binarios y unidades y no toca identidad ni token.

### Permisos del token: manda ADR-0020

ADR-0027 pedía modo `0600` para el token. Con propietario
`root` eso lo hace ilegible para el agente. Se corrige esa línea de ADR-0027
para que diga `root:bitacora 0640`, y `bitacora-agent enroll` pasa a dejar el
fichero así cuando el grupo existe.

### Alcance

Linux amd64 con systemd y glibc. El panel lo dice antes de mostrar la orden.
Quedan fuera, sin sustituirse: arm64, Unraid (`packaging/unraid`), macOS y los
paquetes `.deb`/`.rpm` que ADR-0020 prevé.

## Alternativas consideradas

- **Publicar el binario en GitHub Releases con su huella.** Se descarta como
  origen por omisión: añade un tercero del que depende cada instalación, exige
  un proceso de releases que no existe, y permite instalar un agente de
  versión distinta a la del hub. Sí ofrece algo que esta decisión no tiene —un
  origen independiente del hub— y por eso la huella se publica también en CI.
- **Repositorio apt/dnf firmado.** Se descarta por ahora: es la respuesta
  correcta a largo plazo, pero requiere firmar, alojar y mantener un
  repositorio, y no quita el paso del alta. Es compatible con esta decisión.
- **Incrustar el binario en el del hub con `go:embed`.** Se descarta: engorda
  todo binario del hub aunque no vaya a servir agentes y obliga a que el
  artefacto exista antes de compilar el hub. Un fichero junto al binario da lo
  mismo con una etapa de construcción más.
- **Mantener las órdenes sueltas y documentar los requisitos.** Se descarta:
  es el estado actual, y traslada al operador una instalación de siete pasos
  con permisos exactos que ya se ha hecho mal a mano.
- **Que el hub instale el agente por SSH.** Se descarta: es el hub ejecutando
  órdenes en otras máquinas, justo lo que ADR-0012 prohíbe, y le daría
  credenciales de root de todo el parque.
- **Distribuir el agente como contenedor.** Se descarta: el agente lee
  journald, sensores y el spool de los helpers del host; ADR-0005 lo define
  como unidad de systemd con un usuario propio.
- **Servir solo el agente y dejar los helpers a la documentación.** Se
  descarta: es lo que había, y obligó a montar el paquete a mano. Un panel
  que da de alta un servidor sin discos ni actualizaciones parece roto.
- **Que el instalador habilite también el ejecutor de paquetes.** Se
  descarta: convertiría en opción por defecto lo único del producto que
  modifica la máquina, contra ADR-0022.
- **Una ruta por binario en vez de un paquete.** Se descarta: multiplica las
  rutas sin autenticar y permite instalar piezas de versiones distintas. Un
  único fichero con una única huella es lo que ya se ha instalado dos veces
  en una máquina real.
- **Pedir el código de alta por teclado en vez de llevarlo en la orden.** Se
  descarta: obliga a un segundo pegado, y el pegado en un campo oculto ya
  produjo un token triplicado. El riesgo de un código caducado en el historial
  es menor que ese.

## Consecuencias

### Positivas

- Lo que muestra el panel basta en una máquina nueva: una orden, sin nada que
  teclear.
- El token permanente deja de pasar por la pantalla y el portapapeles.
- Agente y hub no pueden quedar desparejados de versión.
- El agente nunca corre como root ni en primer plano, y los permisos salen de
  una única fuente.
- Instalar no depende de ningún servicio externo al propio hub.
- El caso de máquina ya instalada queda definido en vez de improvisarse.

### Negativas

- **El hub pasa a ser un origen de código que se ejecuta como root** en las
  máquinas observadas. Hasta ahora un hub comprometido podía leer, no
  instalar. La huella servida por el mismo hub protege de una descarga
  corrupta, no de un hub malicioso. Se acota a los momentos de instalación y
  actualización, que lanza una persona, y a que la huella pueda contrastarse
  con la que CI publica para ese commit; no se elimina.
- Con los helpers, ese código incluye binarios que systemd ejecuta como root
  de forma periódica, no solo un agente sin privilegios. El alcance de un
  hub comprometido en el momento de instalar es mayor que si sirviera solo
  el agente.
- El binario del ejecutor de paquetes queda en disco en todas las máquinas,
  aunque esté deshabilitado. Quien ya es root puede activarlo; no concede
  nada a quien no lo es.
- La orden es un `curl … | sh`. Es el patrón habitual y es también ejecutar
  como root algo que no se ha leído.
- La imagen del hub crece en el tamaño del agente y su construcción gana una
  etapa con glibc y `libsystemd-dev`.
- El binario queda atado a la glibc de la etapa que lo compila: una
  distribución más antigua que esa no puede ejecutarlo.
- Servir binarios AGPL obliga a ofrecer el código fuente correspondiente.
- Un hub que no parte de la imagen no puede dar de alta servidores desde el
  panel.
- Hay tres rutas nuevas sin autenticar. No conceden nada, pero son superficie
  y ancho de banda que cualquiera puede pedir.

## Notas de implementación

- Compila el agente sobre la base glibc más antigua que se quiera soportar y
  declara el mínimo resultante; el instalador lo comprueba en el paso 1.
- El instalador envuelve todo su cuerpo en una función que se invoca en la
  última línea, para que una descarga truncada no ejecute la mitad.
- Sirve el paquete con `Content-Length` y presupuesto por IP, como
  `POST /v1/enroll`.
- El instalador y el panel enlazan el código fuente del commit que sirve el
  hub.
- CI publica la huella del artefacto junto al de ADR-0020, para que exista un
  valor contra el que contrastar la que sirve el hub.
- El panel muestra la instalación primero y las credenciales después, indica
  los sistemas soportados, y tras generar la orden consulta `GET /v1/hosts`
  hasta ver al servidor informar; pasado un plazo acotado, dice qué revisar.
- `scripts/ci/check-no-exec.sh` no cambia: ni el hub ni el agente ganan
  `os/exec`. El instalador es un guion de shell que ejecuta el operador.
- La validación se hace en una máquina real limpia (Ubuntu 24.04, amd64) y en
  una que ya tenga un agente de otro hub.
- El paquete y el instalador parten del que se usó a mano en iCloudServer el
  2026-12-07 y el 2026-12-09 (comprobaciones previas, copia con guion de
  restauración, peticiones de paquetes apartadas). Las diferencias son las
  de este ADR: el alta por código y que el ejecutor de paquetes no se
  habilita.
- Una prueba comprueba que, tras instalar en una máquina limpia,
  `bitacora-package-executor.path` está deshabilitado y `actions.json` no
  existe.
- Desinstalar queda fuera de este ADR.

## Notas de la implementación

Primera parte (servidor, imagen, instalador y CI), 2026-12-10. El panel queda
para una tarea aparte.

- **Mínimo de glibc: 2.28.** El agente se compila en una etapa `almalinux:8`
  (glibc 2.28) con `systemd-devel`; la cadena de herramientas de Go se copia
  de `golang:1.25-bookworm`, que es estática. 2.28 es la glibc más antigua de
  las distribuciones a las que apunta el instalador que siguen con soporte
  (RHEL/AlmaLinux/Rocky 8, mantenidas hasta 2029); Ubuntu 20.04 y Debian 11
  traen 2.31 y Ubuntu 22.04, 2.35. `packaging/scripts/build-agent-kit.sh`
  falla si el agente pide símbolos de una glibc más nueva que 2.28, y el
  instalador rechaza una máquina con una glibc más antigua; una prueba de Go
  comprueba que ambos declaran el mismo número. Medido sobre el binario: la
  versión de símbolo más alta que pide es `GLIBC_2.3.2`, porque `libsystemd`
  se carga con `dlopen`; aun así el mínimo que se declara es el de la base con
  la que se compila, que es el único que se ha probado.
- **Dónde informa el hub de que tiene el paquete:** en el campo
  `agent_kit_available` de la respuesta de `POST /v1/enrollments`, que ya exige
  sesión con `operate` o token de dispositivo. Es la llamada que el panel hace
  justo antes de mostrar la orden. El campo está siempre presente, para
  distinguir «no hay paquete» de «hub anterior a este cambio». El hub también
  lo deja escrito en el log al arrancar.
- **Rutas:** las tres rutas exactas se montan en el binario del hub fuera de la
  frontera humana y también en modo instalación (como los iconos), y se leen de
  `-agent-kit-dir` (por omisión `/usr/share/bitacora/agent-kit`, donde las
  copia la imagen). Si falta cualquiera de los tres ficheros, las tres
  responden 404: un instalador sin paquete solo fallaría más tarde, en la
  máquina del operador. El presupuesto por IP vive en `websecurity` y no en el
  limitador de `POST /v1/enroll`, porque ahí se conoce la IP real detrás de un
  proxy de confianza; con la del proxy, todas las instalaciones compartirían
  presupuesto. Por omisión, 30 peticiones de ráfaga y 30 por minuto
  (`BITACORA_AGENT_KIT_RATE_PER_MINUTE`, `BITACORA_AGENT_KIT_RATE_BURST`).
- **La orden:**
  `curl -fsSL https://HUB/v1/agent/install.sh | sudo bash -s -- --hub https://HUB --code CODE`
  (sustituida por la de la enmienda de 2026-12-14, que no pasa el código como
  argumento). La URL del hub va como argumento porque el instalador es un
  fichero estático: el hub no lo reescribe.
- **`--replace`** guarda y retira también el `host_id`, no solo el token: un
  código sin fijar da al servidor un `host_id` nuevo. Quien quiera conservarlo
  en el mismo hub usa un código fijado a ese `host_id` (ADR-0027, enmienda
  2026-12-14), que además revoca las credenciales anteriores del servidor. Igual que una
  actualización, conserva el estado de habilitación de los helpers que ya
  existían; solo el agente se habilita siempre.
- **Estado de habilitación por modo:** solo la actualización conserva el que
  encuentra en todas las unidades, porque hay una instalación que funciona y
  lo que eligió el operador cuenta. Una instalación nueva (sin `host_id` ni
  token) aplica la tabla de arriba como en una máquina limpia aunque queden
  unidades de un intento fallido —el agente y `bitacora-smart.timer` se
  habilitan siempre—, y solo habilita: no deshabilita nada de lo que encuentra.
- **Reproducible:** miembros ordenados, fechas a cero, propietarios numéricos
  0, `gzip -n` y `-trimpath`. Dos construcciones sin caché del mismo commit
  dieron el mismo fichero byte a byte. CI publica la huella como artefacto
  `agent-kit-linux-amd64-sha256` en cada PR y en la ejecución que publica la
  imagen de desarrollo, sacada de la imagen publicada.
- **Prueba en CI:** el job `agent-install-systemd` construye la imagen, arranca
  el hub, completa el alta inicial por la API, empareja un dispositivo, pide
  códigos y ejecuta el instalador en el runner (Ubuntu 24.04 con systemd) como
  lo haría la orden del panel. Desde la tarea de endurecimiento posterior,
  el mismo job cubre también un primer intento con un código rechazado
  seguido del bueno, `--replace` con código rechazado (vuelta atrás
  automática) y con código válido, el `restore.sh` generado, `--with-vpn` y
  una actualización que conserva el estado de habilitación y los *drop-ins*.
  Lo que sigue sin automatizar es una máquina con un agente de otro hub: el
  `--replace` de CI vuelve a dar de alta contra el mismo hub.


Segunda parte (panel «Añadir servidor»), 2026-12-10.

- El panel ya no llama a `POST /v1/hosts` ni muestra el token: pide un código
  con `POST /v1/enrollments` y muestra la orden de arriba. Si la página no se
  sirve por HTTPS no pide código y explica por qué; si `agent_kit_available`
  es `false` dice que el hub no tiene el paquete, y si falta el campo, que el
  hub es anterior a este ADR. En esos dos casos el código emitido caduca sin
  mostrarse.
- **Cómo reconoce al servidor nuevo:** en `GET /v1/hosts`, un host cuyo
  credencial (`created_at`) es posterior a la emisión del código, calculada
  como `expires_at` menos los 15 minutos. Las dos marcas son del reloj del
  hub, así que un navegador con la hora mal no confunde un host antiguo con el
  nuevo. Si se dio un nombre, gana el host con ese nombre. «Informando» es
  `last_seen_at` o `token_last_seen_at` con valor.
- **Plazos:** consulta a la cadencia de ADR-0024; a los 5 minutos sin informe
  dice qué revisar y ofrece un código nuevo; deja de consultar al minuto de
  caducar un código sin canjear, o 10 minutos después de la caducidad si se
  canjeó y el servidor no llega a informar. La cuenta atrás se mide con el
  reloj del navegador desde que llegó el código.
- Pendiente: el enlace al código fuente del commit que sirve el hub. El hub no
  expone ese commit por la API; hace falta un campo nuevo y queda para otra
  tarea.

## Enmienda 2026-12-14: el código no viaja en la línea de órdenes de ningún proceso

La orden original pasaba el código como `--code CODE`. Un argumento es legible
por cualquier usuario local mientras el proceso vive (`ps`,
`/proc/PID/cmdline`), también el de `bash`, `sudo` y el instalador. El
instalador ya aceptaba `--code-file` y `BITACORA_ENROLL_CODE`, pero la orden
del panel seguía usando el argumento.

La orden que muestra el panel pasa a ser, en una línea (sustituida por la de la
enmienda 2026-12-29, que conserva el modo de pasar el código):

```sh
{ printf 'export BITACORA_ENROLL_CODE=%s\n' CODE; curl -fsSL https://HUB/v1/agent/install.sh; printf '\ns=$?; [ "${BITACORA_INSTALL_STARTED-}" = 1 ] || { echo "bitacora: could not download the installer; nothing was installed" >&2; exit 1; }; exit "$s"\n'; } | sudo bash -s -- --hub https://HUB --require-code
```

`--replace` se añade al final para reinstalar un servidor que ya existe.

- **Por dónde viaja el código:** `printf` es una orden interna del shell, así
  que no se lanza ningún proceso con el código. Su salida es la primera línea
  de la tubería que lleva el instalador hasta `bash`, que lee el guion de su
  entrada estándar: exporta la variable y el instalador, que viene a
  continuación, la lee una vez y la retira del entorno antes de lanzar nada.
  `curl`, `sudo` y `bash` solo ven la URL del hub y las banderas.
- **Alternativas descartadas:**
  - `sudo VAR=valor bash` y `env VAR=valor bash` ponen el valor en los
    argumentos de `sudo` y `env`.
  - `VAR=valor sudo -E bash` o `--preserve-env=VAR` no dejan el valor en
    ningún argumento, pero dependen de sudoers: `-E` solo se permite si
    `setenv` está activo, el comando es `ALL` o la regla lleva `SETENV`; con
    una regla que enumera comandos, `sudo` se niega. No se ha podido
    comprobar en distribuciones reales, y la
    alternativa de arriba no necesita esa condición.
  - `bash <(curl …)` bajo `sudo`: `sudo` cierra los descriptores mayores que 2
    y la ruta `/dev/fd/N` dejaría de existir.
  - `bash -c "$(curl …)"` con el código por la entrada estándar: el guion
    entero (decenas de kilobytes) pasaría a los argumentos y al registro de
    `sudo`.
  - Leer el código de `/dev/tty`: obliga a una segunda pegada y no funciona
    sin terminal.
- **El instalador no depende de la configuración de sudoers**: el código viaja
  en la tubería, no en el entorno que `sudo` entrega. Si el código no llega
  (por ejemplo, la orden se copió a medias o la ejecuta un shell que no
  admite `{ …; }`, como `fish`), `--require-code` hace que el instalador se
  detenga antes de cambiar nada y lo explique; sin esa bandera, en una
  máquina ya instalada habría actualizado sin dar de alta.
- **Como root y sin `sudo`:** se quita `sudo ` de la orden; la tubería es la
  misma.
- **Exposición residual:** la orden pegada queda en el historial del shell del
  operador, con el código; la entrada permanece, lo que caduca es el código,
  de un solo uso y 15 minutos (ADR-0027). No se añade nada para ocultarlo del
  historial. Debe pegarse en un shell interactivo del propio servidor:
  envuelta en `ssh host '<orden>'` o `bash -c '<orden>'`, el código volvería
  a la línea de órdenes de ese proceso. Con la grabación de entrada de sudo
  (`log_input`) activada, `sudo` registra el contenido de la tubería, código
  incluido; su registro ordinario solo recoge su propia línea de órdenes, que
  no lleva el código. `fish` y `csh`/`tcsh` no están soportados por la orden
  pegada. El
  contenido de la tubería solo lo leen los procesos que la tienen abierta. El
  entorno de `bash` (root) contiene la variable hasta que el instalador la
  retira; `/proc/PID/environ` solo lo lee el mismo usuario y root, y el
  servicio del agente no la hereda porque la arranca `systemd`.
- Se mantiene `--code` en el instalador, obsoleto y con su aviso.
- CI ejecuta la orden tal como la genera el panel contra un `curl` y un
  `sudo` de pruebas y comprueba que el código no aparece en la línea de
  órdenes de ningún proceso, y que llega al instalador
  (`packaging/scripts/check-install-command-argv.sh`, lanzado desde la
  prueba `agentInstall.argv.test.ts`).
- **Descarga fallida o sin instalador (enmienda 2026-12-15):** si `curl` falla,
  o responde 200 con un cuerpo vacío o que no es el instalador, `bash` solo
  recibiría la línea `export` (o basura) y terminaría con 0 sin decir nada, y
  el operador creería que el servidor quedó instalado. La orden añade, tras
  `curl`, un segundo `printf` interno, siempre, con un texto constante (sin el
  código ni la URL del hub, sin `%` ni comillas simples). Como guion para
  `bash`: un salto de línea, `s=$?`, y si `BITACORA_INSTALL_STARTED` no vale 1
  imprime `bitacora: could not download the installer; nothing was installed`
  en stderr y hace `exit 1`; si vale 1, termina con `exit "$s"`, el estado del
  propio instalador, sin añadir el mensaje de descarga a un fallo suyo. La
  primera instrucción de `bitacora_install_main` fija esa variable (no
  exportada); se lee con `${VAR-}` porque el instalador deja `set -u` activo.
  El salto de línea inicial evita pegar el texto a una línea cortada a medias.
  El estado de la línea es el de `sudo bash`, el último elemento de la
  tubería, en bash, zsh y dash. Una descarga cortada nunca ejecuta el
  instalador porque `install.sh` es una sola función llamada en su última
  línea: un corte dentro de la función es un error de sintaxis (estado
  distinto de cero, sin el mensaje), un corte antes de la llamada solo define
  la función y el texto añadido informa, y un corte justo tras el nombre de la
  llamada la ejecuta sin argumentos y se detiene en «--hub is required» antes
  de cambiar nada. Si el cuerpo es HTML de un proxy, `bash` da un error de
  sintaxis (estado 2) sin el mensaje; con texto plano, «command not found» y
  después el mensaje. Lo comprueba
  `packaging/scripts/check-install-command-download-failure.sh` (escenarios
  con `curl` simulado en bash, dash y zsh, y un barrido de prefijos del
  `install.sh` real con un PATH que solo contiene programas que registran la
  llamada y fallan), lanzado desde `agentInstall.download.test.ts`.

## Enmienda 2026-12-17: un hub ocupado no es un código rechazado

Cuando `bitacora-agent enroll` agota su plazo de reintentos con las respuestas de
«ocupado» del propio hub (`429`/`503` con su código estable; ver la enmienda de
ADR-0027 de la misma fecha) sale con el estado `5`. Un `429` o `503` sin ese
código (un proxy) da `4`, resultado desconocido. El
instalador lo trata aparte de `3`: el hub respondió antes de consumir el código,
de modo que **no se inscribió nada y el código sigue vigente**. Antes decía que
el hub no había aceptado el código y mandaba generar uno nuevo, lo que no era
cierto.

- **Instalación nueva:** «el hub estaba demasiado ocupado para dar de alta esta
  máquina», con la indicación de repetir la misma orden en unos segundos. Los
  binarios y las unidades ya instaladas no estorban: la repetición termina la
  instalación, como tras cualquier otro fallo en este paso.
- **`--replace`:** igual, y se avisa de que los ficheros anteriores se han
  repuesto (la vuelta atrás es la de siempre).
- El estado `4` (resultado desconocido) y el `3` (el hub dijo que no) no cambian
  de significado. En una instalación nueva, `4` ya no se presenta como «código
  rechazado»: el instalador dice que el hub pudo haberlo aceptado y que, si el
  servidor aparece en el panel sin que el agente informe, hay que emitir un
  código nuevo.

## Enmienda 2026-12-29: nada que no sea el instalador entero llega al shell

La orden de la enmienda 2026-12-14 entregaba a `bash`, como root, todo lo que
devolviera `curl`, y el texto añadido al final solo detectaba el fallo después.
`curl -f` solo se detiene ante errores HTTP. Desde la PR #184 el hub responde 404
a rutas desconocidas, pero cualquier cosa entre la máquina y el hub que responda
200 con su propio cuerpo (portal cautivo, página de bloqueo de un proxy, página
de acceso de una pasarela, página de error de una CDN, otro servicio con ese
nombre) seguía ejecutándose línea a línea en un shell de root antes de que el
texto final dijera «could not download the installer».

La orden que muestra el panel pasa a ser, en una línea:

```sh
{ printf 'export BITACORA_ENROLL_CODE=%s\n' CODE; printf 'IFS= read -rd "" i; case $i in "#!/usr/bin/env bash\n# bitacora-installer:begin\n"*"\n# bitacora-installer:end\n") eval "$i";; *) echo "bitacora: could not download the installer; nothing was installed" >&2; exit 1;; esac; exit\n'; curl -fsSL https://HUB/v1/agent/install.sh || echo x; } | sudo bash -s -- --hub https://HUB --require-code
```

`--replace` se sigue añadiendo al final para un servidor que ya existe.

- **Cómo:** el segundo `printf` (interno, con texto constante, sin el código ni
  la URL, sin `%` ni comillas simples) va ahora *antes* de `curl`, y es una sola
  orden que termina en `exit`. `bash` lee el guion de una tubería byte a byte,
  así que, al ejecutar esa orden, la orden interna `read` recibe intacto el
  resto de la tubería, es decir, la respuesta entera, en una variable; `bash`
  nunca vuelve a leer la tubería como guion. La variable solo se evalúa
  (`eval`) si empieza por las dos primeras líneas de `install.sh` (el shebang y
  `# bitacora-installer:begin`) y termina en su última línea
  (`# bitacora-installer:end`) con su salto de línea. Si no, imprime el mismo
  mensaje de siempre y `exit 1` sin interpretar un solo byte. El marcador final
  detecta el corte; el inicial, otro guion que por azar acabara igual. Un byte
  NUL detiene `read` antes y el marcador final falla. Tras el instalador,
  `exit` conserva su estado: un fallo propio mantiene su estado y su mensaje.
  Si `curl` termina con error, `|| echo x` añade bytes después del cuerpo para
  que el marcador final no coincida, incluso si ya llegó el instalador entero.
- **`install.sh`:** su segunda línea es `# bitacora-installer:begin` y la
  última `# bitacora-installer:end`, tras la llamada a `bitacora_install_main`.
  Sigue siendo una sola función llamada en su penúltima línea, de modo que una
  descarga cortada tampoco ejecuta nada si se canaliza directamente a `bash`
  (`curl … | bash`). `BITACORA_INSTALL_STARTED` se mantiene para que una orden
  copiada de un panel o una página anteriores siga informando con verdad.
- **Se conserva** todo lo de las enmiendas 2026-12-14 y 2026-12-15: el código
  solo viaja por la tubería y no aparece en la línea de órdenes de ningún
  proceso; funciona pegada en bash, dash y zsh, con `sudo` o como root; no se
  crea ningún fichero temporal (ni con el código ni sin él); los mensajes y el
  estado de salida que describen el panel y la documentación siguen siendo
  ciertos. La orden crece unos 75 caracteres.
- **Alternativas descartadas:**
  - Descargar a un fichero temporal, comprobarlo y ejecutarlo: añade
    `mktemp`, su limpieza con `trap` y una orden más larga, sin ventaja sobre
    la variable.
  - Comprobar en el shell del operador (`i=$(curl …)`): la sintaxis tendría que
    servir a la vez en bash, dash y zsh, y la sustitución de órdenes se come
    los saltos de línea finales.
  - Comprobar solo el marcador final: un cuerpo ajeno que terminara igual se
    ejecutaría; con los dos marcadores, también un cuerpo con solo el inicial
    queda fuera.
  - `$(cat)` en lugar de `read`: lanza un proceso y pierde los bytes NUL y los
    saltos de línea finales en silencio.
- **Lo que no protege:** es una protección contra accidentes, no contra quien
  pueda falsificar la respuesta TLS del hub: esa respuesta llevaría los
  marcadores. Contra eso solo está HTTPS; ni el instalador ni el kit están
  firmados (fuera de alcance aquí), y las sumas del kit vienen del mismo hub.
  Tampoco detecta un cuerpo que conserve el principio y el final del instalador
  y pierda bytes en medio.
- **Comprobación:** `packaging/scripts/check-install-command-download-failure.sh`
  (lanzado desde `agentInstall.download.test.ts`) ejecuta la orden en bash, dash
  y zsh con un hub falso que responde 200 con HTML, vacío, JSON, otro guion,
  solo el marcador inicial, solo el final, el instalador cortado por varios
  puntos y el instalador con basura detrás; cada cuerpo ajeno lleva una línea
  con efecto secundario, y se exige estado 1, exactamente el mensaje en stderr
  y ningún efecto. Un barrido de prefijos del `install.sh` real, con un PATH de
  programas que registran la llamada y fallan, exige lo mismo, y el instalador
  real entero debe aceptarse y arrancar. `check-agent-install.sh` (trabajo de
  CI `agent-install-systemd`, como root) apunta la orden a dos respuestas 200
  del hub real que no son el instalador (la página del panel y el `.sha256`) y
  comprueba que no se instala nada.
