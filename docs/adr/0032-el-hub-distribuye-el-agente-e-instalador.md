# ADR-0032: El hub distribuye el agente Linux y su instalador

- **Estado:** Propuesto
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
- `GET /v1/agent/linux-amd64` — el binario;
- `GET /v1/agent/linux-amd64.sha256` — su huella.

No llevan autenticación porque no entregan ningún secreto: el binario es
código AGPL público y el instalador no contiene credenciales. Si el hub se
ejecuta sin el artefacto (una compilación local, un despliegue que no parte de
la imagen), las tres rutas responden 404 y el panel lo dice en vez de mostrar
una orden que no va a funcionar.

Agente y hub quedan así en la misma versión por construcción. No hay
actualización automática: el agente no se sustituye a sí mismo (ADR-0012).
Actualizarlo es volver a ejecutar el instalador.

### Una sola línea, con un código de un solo uso

El panel muestra una única orden para pegar como root. Descarga el instalador
del hub por HTTPS y le pasa un **código de alta** de ADR-0027, no el token:

- el panel pide el código con `POST /v1/enrollments`; el token de ingesta deja
  de mostrarse y de viajar por el portapapeles;
- el código va dentro de la orden pegada. Queda en el historial del shell,
  pero es de un solo uso, caduca en 15 minutos y se consume segundos después;
  se acepta ese rastro a cambio de que no haya nada que teclear ni que pegar
  por separado;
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
3. Descarga el binario, verifica su huella y repite la comprobación de
   ADR-0020.
4. Crea usuario, grupo y directorios con **el mismo
   `provision-user.sh` del repositorio**, y la unidad y el fichero de entorno
   de `packaging/systemd/`. El instalador que sirve el hub se compone de esos
   ficheros en tiempo de construcción; no es una copia reescrita.
5. Escribe `agent.env` con la URL del hub y canjea el código con
   `bitacora-agent enroll`.
6. Deja el token como `root:bitacora 0640` y `/etc/bitacora` como `0750`, que
   es lo que ADR-0020 fija y lo que el agente sin privilegios necesita para
   leerlo.
7. Habilita y arranca `bitacora-agent.service`, que corre como `bitacora`
   (ADR-0005), y termina diciendo si el servicio quedó activo.

Volver a ejecutarlo sobre una instalación sana del mismo hub, sin código, es
inocuo: actualiza binario y unidad y no toca identidad ni token.

### Permisos del token: manda ADR-0020

ADR-0027, aún propuesto, pedía modo `0600` para el token. Con propietario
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
- Sirve el binario con `Content-Length` y presupuesto por IP, como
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
