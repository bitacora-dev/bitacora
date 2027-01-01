# ADR-0038: Ejecución confirmada de scripts definidos en cada servidor

- **Estado:** Propuesto
- **Fecha:** 2026-12-30
- **Sustituye a:** parcialmente ADR-0012, exclusivamente para las acciones aquí definidas, si se acepta.

## Resumen para el propietario

- Cada servidor guarda sus propios scripts: pequeñas tareas preparadas por su administrador.
- En Linux compatible, el panel permite pedir la ejecución de un script preparado.
- En Unraid se propone aplazar ese botón: hoy el agente arranca como administrador.
- Cada petición exige que una persona confirme su identidad en ese momento.
- El panel muestra si terminó bien o mal, su duración y su código de salida.
- Los resultados programados se tratan por separado en ADR-0037.
- El contenido de los scripts nunca sale del servidor ni se edita desde la web.
- La función empieza apagada y cada ejecución necesita habilitarse también en el servidor.
- Hoy quien consiga entrar indebidamente en el panel puede mirar; con esto podría ejecutar los scripts preparados en todos los servidores.
- Si alguien controla el servidor central del panel, puede ejecutar los scripts autorizados sin intervención humana.

Pospuesto por el propietario el 2026-12-31: se decidirá con calma, y no antes de que el inicio de sesión con passkeys (ADR-0035) esté en uso, para que cada lanzamiento se confirme con verificación del usuario.

Depende de ADR-0037 para los resultados de las ejecuciones programadas. Este documento no solicita su aceptación ahora.

## Contexto

ADR-0012 prohíbe acciones salvo las excepciones expresas de ADR-0022. ADR-0034
recoge que el propietario desea el resultado real y ejecución desde el panel,
pero no las autoriza (docs/adr/0034-scripts-de-usuario-de-unraid-como-trabajos-programados.md:623-641).
Este documento propone la excepción; **Propuesto no autoriza implementación**.
No se ha accedido a los servidores del propietario.

### Precedente comprobado en el árbol

- El agente inicia la ingesta y recibe la orden pendiente en la respuesta
  (internal/transport/client.go:48-85; internal/transport/server.go:224-226).
  Reclama la orden mediante POST autenticado; el hub rechaza la ya reclamada o
  caducada (internal/transport/packageclaim.go:19-51,54-80).
- El agente comprueba capacidad, reclama, valida lista y vencimiento, promociona
  el intento y registra un Job; comprueba el host al recuperar intentos
  (cmd/bitacora-agent/package_orders.go:101-145,148-163). El helper reclama
  archivos por renombrado y comprueba vencimiento y lista propia
  (internal/packageexecutor/executor.go:164-185,248-263). systemd observa el
  directorio y arranca un servicio root efímero, no el agente
  (packaging/systemd/bitacora-package-executor.path:1-9;
  packaging/systemd/bitacora-package-executor.service:14-20,40-53).
- El almacén de confirmación usa un token de acción separado y de un solo uso
  (internal/actionconfirm/store.go:1-3,19-23,110-120,178-223).
  Se reutilizan el patrón de confirmación, ingesta, reclamación, promoción,
  resultado y Job; no se afirma que la orden existente lleve una firma
  verificable por el helper. Operaciones de paquetes, su lista cerrada y sus
  argumentos fijos no sirven para ejecutar scripts locales; requieren un tipo
  y un helper nuevos, con validación y autorización propias.
- `bitacora-run` ejecuta y propaga el código, pero instrumenta tras terminar y
  la entrega es de mejor esfuerzo (cmd/bitacora-run/main.go:3-14,58-85). Por
  sí solo no garantiza un resultado si la máquina se apaga o la entrega falla.
- Unraid se empaqueta hoy con un esqueleto de plugin y un script rc para el
  agente, sin systemd (packaging/unraid/README.md:1-11;
  packaging/unraid/bitacora-agent.plg:7-18;
  packaging/unraid/rc.bitacora-agent:3-19). No incluye `bitacora-run` ni un
  ejecutor de scripts. ADR-0034 documenta que el plugin no guarda el código de
  salida (docs/adr/0034-scripts-de-usuario-de-unraid-como-trabajos-programados.md:170).

## Decisión

### Alcance y condiciones de ADR-0012

ADR-0022 figura como «Propuesto» en su cabecera (docs/adr/0022-actualizaciones-con-confirmacion-humana.md:3), aunque el índice lo llama «Aceptado» (docs/adr/README.md:45). Aquí se utiliza como precedente técnico, sin resolver esa discrepancia.

Al aceptarse, añadir a la cabecera de ADR-0012: «Sustituido parcialmente por
ADR-0038, solo para ejecutar scripts nombrados y habilitados localmente con
confirmación humana y las salvaguardas de ADR-0038». Añadir después de «El
sistema es de solo lectura» en su decisión: «Salvo las excepciones concretas de
ADR-0022 y ADR-0038, sujetas a sus condiciones». Añadir a la prohibición de
modificar ficheros fuera de `/var/lib/bitacora` y `/etc/bitacora`: «salvo los
efectos de las dos acciones de ADR-0022 y de los scripts autorizados por
ADR-0038». La prohibición de comandos arbitrarios, terminal remota y acciones
basadas en observaciones, la ejecución desatendida y la programada por el hub siguen prohibidas para el producto. Un script autorizado
puede tener efectos externos, incluso reiniciar servicios o el servidor: no se
promete una restricción que el producto no puede garantizar.

| Condición de ADR-0012 | Cumplimiento obligatorio |
|---|---|
| Lista corta en configuración del agente | Lista explícita local de hasta 32 nombres en `/etc/bitacora/agent.yaml`, modificable solo por root; el hub no la amplía. |
| Operación nombrada sin parámetros libres | Solo `run-local-script` y un nombre de esa lista, sin argumentos, ruta ni variables enviadas por la petición. |
| Confirmación humana | Cada lanzamiento se confirma individualmente en el momento; ninguna alerta, observación ni programación del hub crea una orden. |
| Auditoría inmutable | Registro de solo anexado, protegido y sin edición desde el panel, con identidad, origen, host, nombre, tiempos y resultado. |
| Segundo factor o token separado | Reautenticación fuerte y token de acción separado, ligado a sesión, host, nombre e ID, de un solo uso y corta vida. |
| Apagado por defecto | Interruptores independientes del hub y de cada agente, ambos apagados inicialmente. |

### Lista y publicación

Cada entrada local fija nombre único, descripción, ruta absoluta, usuario local,
tiempo máximo (1 segundo a 24 horas) y concurrencia siempre deshabilitada. Root configura
scripts y lista en el servidor; nunca se crean ni editan desde el panel. El
helper exige archivo regular ejecutable, propiedad de root, sin escritura para
grupo u otros, y directorios ancestrales propiedad de root sin escritura para
otros usuarios; rechaza enlaces simbólicos en cada componente, rutas relativas,
usuarios inexistentes y configuraciones inválidas. Resuelve y abre de forma
segura mediante descriptores y ejecuta el objeto validado, sin ventana entre
validación y ejecución; si no puede hacerlo de forma segura, rechaza. Los
intérpretes y dependencias que use el script son responsabilidad del
administrador. No hay argumentos ni entorno procedentes de la solicitud; el
helper usa entorno mínimo fijo y entrada estándar cerrada.

El agente publica exclusivamente nombre, descripción, usuario, límite,
concurrencia y disponibilidad; nunca ruta, contenido ni salida del script.
El hub trata estos campos como datos no confiables y no los convierte en
órdenes. Los cambios locales invalidados se rechazan al ejecutar aunque el
panel conserve una lista antigua.

### Autorización, transporte y ejecución

Solo una sesión humana local `operate` puede iniciar la acción; sesiones OIDC,
tokens de dispositivo, ingesta y API no pueden. Cada clic muestra servidor,
nombre, usuario y consecuencias, y exige una passkey con verificación de
usuario o contraseña más código TOTP actual, en ese momento. Se amplía el
mecanismo de reautenticación de ADR-0035 (docs/adr/0035-inicio-de-sesion-con-passkeys.md:87,115,157);
la confirmación de acción con passkey es trabajo nuevo, no una capacidad ya
existente. La passkey exige un desafío WebAuthn nuevo, con verificación de usuario y ligado a host, nombre e ID de petición; nunca se reutiliza una aserción de inicio de sesión. Sin passkeys habilitadas se exige contraseña y TOTP. El código TOTP se consume globalmente al confirmar y no puede reutilizarse para otra acción ni para iniciar sesión. Se conserva el token separado de ADR-0022, ligado además al
nombre; vence en 120 segundos, se consume una vez y no autoriza otra acción.
CSRF, Origin exacto, JSON, SameSite y límites por sesión, IP y servidor son
obligatorios. Se rechazan códigos de recuperación y confirmaciones antiguas.

La respuesta de ingesta lleva ID aleatorio, host, operación, nombre y vencimiento;
el agente conectado hacia fuera reclama una sola vez antes de promover la
petición local. Sin confirmación o si se pierde el estado de consumo se falla
cerrado. El helper vuelve a verificar host, vencimiento, lista, disponibilidad,
identidad y permisos, límite y concurrencia. Para impedir que una cuenta de
agente comprometida fabrique órdenes, el hub firma cada autorización sobre
ID, host, nombre y vencimiento; el helper verifica la firma con clave pública
local fijada por root y mantiene un registro durable de IDs consumidos antes
de iniciar. La firma y este registro son extensiones nuevas, no propiedades
atribuidas al ejecutor de paquetes. Una clave del hub comprometida permite
solicitar cualquier nombre habilitado sin humano: el host no puede comprobar la presencia humana. El hub guarda la clave privada en un archivo dedicado, legible solo por la identidad del proceso firmante y administradores del host; se rota instalando primero la nueva clave pública localmente en cada servidor y retirando la antigua después de vencer las órdenes pendientes. Si se sospecha compromiso, root revoca la clave antigua en cada host antes de reactivar; el proceso del hub comprometido puede leerla o usarla.

En Linux, un servicio systemd root efímero activado por `.path` consume la cola; el agente no ejecuta comandos ni es root. **Unraid queda excluido del botón**: su rc inicia el agente sin cambiar de usuario (packaging/unraid/rc.bitacora-agent:8-18), y ADR-0005 reconoce que el modelo de helpers no se traslada directamente (docs/adr/0005-modelo-de-privilegios.md:150-151). Un agente Unraid comprometido ya es root: firma y registro de IDs no lo limitan. Habilitar el botón requerirá otro ADR, agente sin privilegios, aislamiento verificable, supervisor y helper separados y pruebas reales. Se recomienda esta exclusión al propietario. Desactivar un interruptor impide nuevos inicios y descarta pendientes; no mata silenciosamente procesos ya iniciados.

| Contrato obligatorio del helper Linux | Decisión |
|---|---|
| Lista y nombre | Solo `/etc/bitacora/agent.yaml`, propiedad de root, padres root sin escritura ajena; nombre ASCII `[A-Za-z0-9_-]`, 1–64 caracteres; solo la lista resuelve nombre a ruta. |
| Objeto ejecutado | Abrir cada componente sin seguir enlaces, comprobar permisos y ejecutar el descriptor del archivo verificado. Un intérprete `#!` que reabre una ruta puede introducir una carrera: rechazar scripts interpretados si no puede garantizarse que el intérprete lea ese mismo descriptor, y validar también el intérprete y sus padres. |
| Proceso | Usuario declarado, grupos suplementarios vacíos; sesión nueva, directorio `/`, `umask 077`, `PATH=/usr/bin:/bin`, `HOME=/`, entorno vacío salvo esos dos valores, entrada cerrada; límites de CPU, memoria, procesos y descriptores definidos localmente. |
| Duración y concurrencia | Temporizador mata todo el cgroup de la ejecución, incluso descendientes; cerrojo atómico por nombre antes de iniciar, una ejecución máxima por script. |

Se exige **armado local** por host: root crea una habilitación con caducidad máxima de 15 minutos, verificada y consumida atómicamente por el helper para una sola ejecución. El hub no puede crearla ni prolongarla; sin ella se rechaza. Si root o el helper están comprometidos no protege. El reloj del host y del hub debe estar sincronizado: tolerancia máxima de 30 segundos, rechazar si se detecta desfase mayor y nunca ampliar la vigencia por ese desfase.

En Unraid no hay lista de ejecución remota, clave pública fijada ni registro de IDs consumidos porque no hay botón. Los resultados programados en Unraid siguen ADR-0037 (binario copiado del pendrive a la raíz en memoria en cada arranque y spool en memoria). Se asume que `/boot` es flash FAT y que la raíz se reconstruye en RAM: hay que verificarlo en un host real. No se confía en propiedad, permisos ni anexado protegido de `/boot`; los resultados locales en Unraid no son auditoría inmutable. El historial del hub es separado y no demuestra integridad del host root.

### Resultados y ejecuciones programadas

Cada ejecución desde el panel crea un Job ligado al ID: inicio, fin, duración,
código real y estado acotado `success`, `failed`, `timeout`, `killed` o
`unknown`. El helper reutiliza `bitacora-run` como envoltorio con el contrato
que decide ADR-0037: registro de inicio antes de lanzar y final con el mismo
`id`, salida heredada sin copia en memoria ni extracción de estadísticas,
duración con reloj monotónico, pasos de informe con tiempo acotado y motivos
cerrados de `unknown`. Hoy `internal/execwrap` captura la salida y solo señala
al proceso principal (internal/execwrap/execwrap.go:75-79,119-135) y
`bitacora-run` extrae estadísticas de esa salida (cmd/bitacora-run/job.go:16-23);
además de lo que cambia ADR-0037, este ADR exige terminar el cgroup completo al
vencer el tiempo. Si se pierde el resultado por reinicio, caída o fallo de
escritura se muestra `unknown`, nunca éxito inventado; no se promete obtener un
código cuando físicamente no se registró. No se envían logs ni fragmentos de
salida, tampoco de forma optativa: pueden contener secretos. Bitácora nunca
relanza por su cuenta una ejecución interrumpida (regla de ADR-0037).

Los resultados de las tareas programadas, incluida su correlación en Unraid, los
decide ADR-0037. Este ADR no los cambia.

### Auditoría, disponibilidad y promesa

Hub y host guardan eventos de solo anexado: confirmación, rechazo, entrega,
inicio y resultado con ID, identidad humana, origen de red verificado, host,
nombre y fecha; el host conserva también eventos locales programados sin
inventar una identidad humana. Retención mínima de 365 días, rotación y copia
fuera del servicio; permisos separados impiden editar o borrar desde el panel o
la cuenta del agente. Root local o un administrador del almacén pueden alterar
la evidencia: inmutable significa sin API de edición y con protección frente a
esas cuentas menos privilegiadas, no resistencia mágica a root. El origen de red verificado es el par de conexión salvo que sea un proxy configurado como confiable; entonces se usa la cadena reenviada según la regla existente, y el proxy debe eliminar o sobrescribir CF-Connecting-IP (internal/websecurity/websecurity.go:130-164). Si no se puede
registrar la autorización o consumo, se rechaza el inicio.

El panel muestra «desactivado» si falla cualquiera de los interruptores, «sin
scripts autorizados» si la lista está vacía y «ejecutor no disponible» si falta
el helper; en todos los casos no ofrece ejecución. Root revoca nombres o apaga
el agente; el administrador apaga la función del hub. El README, en una tarea
posterior a la aceptación, pasará a prometer: «Observación de solo lectura por
defecto; acciones limitadas opcionales, habilitadas localmente y confirmadas por
una persona». Siguen prohibidos terminal remota, comandos libres, edición web y
acciones derivadas de datos observados.

## Alternativas consideradas

- **Guardar o editar scripts desde la web.** Se descarta: una sesión o hub
  comprometido podría introducir código nuevo en todos los servidores, no solo
  invocar lo que cada administrador preparó; exige además guardar contenido y
  secretos, ampliar permisos y revisar una superficie mucho mayor.
- **Solo lectura y SSH:** menor superficie, pero no ofrece la acción solicitada
  en el panel; sigue siendo la alternativa más segura.
- **Enlazar a un ejecutor externo:** aprovecha herramientas existentes, pero
  añade otro servicio y no integra confirmación y resultados en el flujo pedido.
- **Solo envolver programaciones:** proporciona resultados sin botón remoto,
  con menos riesgo, pero no satisface la ejecución manual solicitada.

## Consecuencias

### Positivas

- Una vista común reúne acciones autorizadas y resultados con trazabilidad.
- En Linux compatible, la máquina conserva la decisión de qué nombres admite y el agente no es root.

### Negativas

- El hub se convierte en un objetivo de control remoto; scripts permitidos pueden
  destruir datos, revelar secretos o reiniciar el servidor.
- Confirmaciones, distribución del helper, auditoría y revisión añaden coste;
  una caída puede impedir conocer el resultado real.
- La cuenta comprometida del usuario configurado puede alterar recursos que el
  script usa; controlar el archivo principal no garantiza sus dependencias.

### Amenazas

| Amenaza | Tratamiento y límite |
|---|---|
| Sesión robada | Reautenticación por acción; si también roban factores, pueden ejecutar. |
| Token de dispositivo robado | No autoriza acciones ni confirmaciones. |
| Hub comprometido | Puede firmar órdenes para todos los nombres permitidos en todos los hosts habilitados, sin intervención humana: el host no verifica la confirmación. El armado local consumible limita cuándo puede iniciarlos, no protege si root está comprometido. |
| Cuenta del agente comprometida | En Linux no root, firma, host y consumo verificados por helper; no puede cambiar lista o scripts protegidos. En Unraid ya es root y esas defensas no sirven: botón excluido. |
| Repetición | ID durable de un solo uso y vencimiento verificados también localmente. |
| Sustitución del archivo | Propiedad, permisos, ausencia de enlaces y descriptor validado; root comprometido queda fuera de esta defensa. |
| Bloqueo o proceso largo | Tiempo límite y terminación del grupo; caída del host puede dejar resultado desconocido. |
| Lanzamientos concurrentes | Bloqueo atómico por nombre; concurrencia siempre prohibida. |
| Denegación de servicio | Límites de cola, frecuencia y duración; no garantizan disponibilidad bajo un hub hostil. |
| Script reinicia el host | Advertencia y autorización local; el resultado puede quedar desconocido. |
| Secretos en salida | Ninguna salida se transmite; los logs locales del plugin tienen su propio riesgo. |
| CSRF | Token CSRF, Origin exacto, JSON y cookie SameSite junto a reautenticación. |
| Orden de otro host | Credencial y firma ligadas al ID del host; helper rechaza discrepancias. |

## Notas de implementación

Primero pruebas, luego implementación por etapas: contrato y confirmación;
ejecutor aislado Linux; resultados y auditoría; empaquetado Unraid; panel y
activación explícita. CI mantiene la barrera de `os/exec`
(scripts/ci/check-no-exec.sh:12-20,33-37) y solo añade el helper nuevo a su
lista tras aceptar este ADR. Respetar ADR-0008, ADR-0005 y el presupuesto de
ADR-0024; medir RSS y CPU también con cola llena.

| Pruebas que deben escribirse antes del código | Cobertura |
|---|---|
| Autorización | Factores incorrectos, vencidos o repetidos; OIDC y tokens rechazados; CSRF, Origin y límites; sin activación doble. |
| Transporte y helper | Firma falsa, otro host, expiración, replay y reinicio; lista cambiada; enlaces, permisos, cambio de archivo, usuario, argumentos y entorno; carrera de concurrencia y timeout. |
| Auditoría y Job | Fallos de escritura, recuperación, duración, código, señal, desconocido, deduplicación y ausencia de salida o contenido; SQLite y PostgreSQL. |
| Plataformas | systemd, exclusión del botón en Unraid, helper ausente, reinicio, límites de recursos, apagado y cola saturada. |

Revisión de seguridad independiente antes del merge. Los tests no prueban la
seguridad de scripts o dependencias elegidos por el administrador, una caída eléctrica real, ni que el sistema de archivos de un Unraid real conserve permisos, montaje y datos tras reiniciar. Guion manual del propietario en un servidor de pruebas: instalar,
comprobar apagado, preparar una tarea inocua, activar ambos lados, confirmar y
ver éxito y fallo, comprobar resultado, apagar, e intentar
una orden rechazada. Repetir tras reiniciar y documentar cualquier resultado
perdido antes de decidir producción.

## Preguntas abiertas para el propietario

1. ¿Aceptas que un script preparado pueda borrar datos o reiniciar un servidor si alguien controla el panel?
2. ¿Cuánto tiempo necesitas conservar el historial de estas acciones, por encima del mínimo de un año?
3. ¿Aceptas dejar el botón apagado en Unraid hasta separar los permisos del agente?
4. ¿Aceptas tener que habilitar brevemente cada ejecución desde el propio servidor?
5. ¿Aceptas depender de la propuesta separada para conocer los resultados de las tareas programadas?
6. ¿En qué servidor de pruebas quieres comprobar primero la función antes de activarla en producción?
