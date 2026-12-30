# ADR-0035: Inicio de sesión con passkeys (WebAuthn) para el operador local

- **Estado:** Aceptado
- **Fecha:** 2026-12-30
- **Aceptado por el propietario:** 2026-12-30
- **Enmienda parcialmente:** ADR-0023 y ADR-0025, exclusivamente en las cláusulas citadas en «Enmiendas».

## Resumen para el propietario

1. Podrás entrar al panel con Face ID o Touch ID (iPhone, iPad, Mac), sin contraseña ni código, usando una *passkey*: una llave digital del dispositivo que solo se abre con tu cara, tu huella o su código de bloqueo.
2. La contraseña con el código de 6 dígitos y los códigos de recuperación siguen funcionando igual, siempre, como alternativa.
3. Una pantalla nueva, «Seguridad», lista tus passkeys. Añadir, renombrar o quitar una pide tu contraseña y un código en ese mismo momento.
4. Viene apagado. Solo se enciende configurándolo en el servidor; sin esa configuración todo se comporta como hoy.
5. Una passkey queda atada al nombre exacto del panel (por ejemplo `bitacora.example.net`): no funciona con otro nombre. Pruebas y producción usan passkeys distintas. Sin conexión segura HTTPS no aparece el botón.
6. Las passkeys de Apple se copian a tus otros dispositivos por el llavero de iCloud: son tan seguras como tu cuenta de Apple.
7. Desactivar la cuenta, cambiar el código desde la consola o recuperar la cuenta borra las passkeys. Otras purgas quedan pendientes de tu decisión.
8. No hay correos de cuenta: los avisos de passkeys salen por tus canales de alertas actuales y siempre quedan en el registro del servidor.
9. De paso se corrigen dos puntos débiles de hoy: un código de 6 dígitos ya usado no se podrá reutilizar, y todas las sesiones se crearán en un único sitio del código.

## Contexto

Hechos verificados en `development` (47e2e18):

| Hecho | Evidencia |
|---|---|
| El propio hub autentica a las personas; hay OIDC opcional (ADR-0019) y un único sujeto local `local:operator` en un JSON más un fichero de clave. No hay tabla de usuarios. | `internal/hubauth/local.go:28-29`, `:93-111` |
| Contraseña Argon2id; 10 códigos de recuperación de un solo uso con el mismo hash. | `local.go:565-581`, `:583-607` |
| TOTP RFC 6238 propio, ventana ±1, **sin estado**: el mismo código vale de nuevo durante ~90 s. | `local.go:663-683` |
| El fichero exige `version == 1`; uno ilegible es un error (ADR-0025). | `local.go:697` |
| Bloqueo 5 fallos / 15 min persistido; los fallos desde una IP distinta de `LastSuccessIP` no avanzan el bloqueo; retraso global por fallos distribuidos que nunca impide un acierto. | `local.go:35-40`, `:396-492` (regla IP en `:462`), `:494-496` |
| `Disabled` solo lo lee la ruta local. | `local.go:406`, `:530-536` |
| Sesiones en memoria, cookie `bitacora_session` (HttpOnly, SameSite=Lax, Secure salvo `BITACORA_OIDC_INSECURE_COOKIES`), 12 h para local; OIDC usa `BITACORA_OIDC_SESSION_TTL`. | `internal/hubauth/hubauth.go:44`, `:69`, `:197`, `:223-237`, `:815-826`, `env.go:18-19` |
| Las sesiones se crean en línea en **tres** sitios; solo los locales llevan la generación que las revoca. | `hubauth.go:472-476` (login local), `:738-742` (OIDC), `setuphttp.go:222-226` (instalación); comprobación en `hubauth.go:303` |
| Errores y bloqueo visibles: el login local devuelve 429 con `locked_until`, que el panel muestra. | `hubauth.go:416-461`, `web/src/components/LoginPanel.tsx:70` |
| Límite por IP sobre una lista fija de rutas (5/min, ráfaga 5). | `internal/websecurity/websecurity.go:25-26`, `:422` |
| CSRF = Origin/Referer contra `r.Host` o `X-Forwarded-Host` de un proxy de confianza, y solo si hay sesión. | `websecurity.go:447`, `:480-499` |
| No existe origen público configurado para el login: `-hub-url` solo sirve para enlaces de notificaciones. | `cmd/bitacora-hub/main.go:63` |
| Auditoría = líneas `slog` «authentication event». No hay reautenticación; `VerifyPassword` solo la usa la CLI. No hay pantalla de cuenta. | `hubauth.go:478`, `local.go:354`, `cmd/bitacora-hub/auth_local.go:179-188` |
| Cambios de credencial solo por CLI o token local: `disable`, `rotate-totp`, `recover`; canjear un token escribe un estado nuevo completo. | `auth_local.go:103-153`, `local.go:291-315`, `:338-348`, `internal/hubauth/setup.go:206`, `:254-262` |
| El hub no envía correo de cuenta; solo alertas por rutas de `-notifications` (ntfy, webhook, Telegram, SMTP) más una ruta `log` fija. | `internal/hubpipeline/notifications.go:44-46`, `internal/notify/notify.go:19-27`, `internal/notify/router.go:25-44` |
| ADR-0023 prohíbe alta web «y no se ampliará sin otro ADR»; ADR-0025 solo abre el canje de un token local. | `0023-…md:78-82`, `0025-…md:17-25` |
| No hay biblioteca WebAuthn en `go.mod`; sí `go-oidc`, `x/crypto`, `go-jose`. Go 1.27.5. | `go.mod:3`, `:6`, `:14`, `:55` |

## Decisión

### 1. Alcance

La corrección de repetición de TOTP y la emisión única de sesiones se incluyen aquí como condiciones previas para no debilitar lo existente.
Ambas sustentan directamente la seguridad del nuevo inicio de sesión y su revocación.

Las passkeys pertenecen **solo** a `local:operator`. Hay una única cuenta: «la passkey de otra persona» significa «una credencial no registrada en este hub», y se rechaza igual que una firma falsa. OIDC queda fuera porque su segundo factor y su ciclo de vida son del IdP; si un IdP ofrece passkeys, ya llegan por OIDC. Añadirlas a identidades OIDC exigiría un almacén por sujeto y una decisión de revocación cuando el IdP retira la identidad: otro ADR.

Una passkey cuenta como los dos factores: posesión de la clave privada más verificación de usuario (biometría o código del dispositivo) exigida y comprobada por el servidor. No se pide contraseña ni código.

### 2. Biblioteca

Se usa `github.com/go-webauthn/webauthn` **v0.18.2** (2026-09-19; fuente: código del módulo en esa versión y `pkg.go.dev/github.com/go-webauthn/webauthn@v0.18.2`). No se escribe criptografía, CBOR ni COSE propios.

| Criterio | Resultado |
|---|---|
| Licencia | BSD-3-Clause (`LICENSE`), compatible con AGPL-3.0. |
| Mantenimiento | v0.16.0 (2026-03-01), v0.17.0 (2026-04-21), v0.18.0 (2026-08-27), v0.18.2 (2026-09-19); política de divulgación coordinada (`SECURITY.md`). |
| Go | `go 1.26.0` en su `go.mod`; compatible con 1.27.5. |
| Módulos nuevos medidos (`go mod tidy` con un import mínimo) | `fxamacker/cbor/v2` v2.9.4, `x448/float16`, `go-viper/mapstructure/v2`, `go-webauthn/x` v0.3.1, `google/go-tpm` v0.9.8, `tinylib/msgp`, `philhofer/fwd`. `golang-jwt/jwt/v5` y `google/uuid` ya estaban. |
| CGO (ADR-0001) | Sin `import "C"` en la biblioteca ni en `go-tpm`; el hub compila con `CGO_ENABLED=0`. |
| Binario del hub | 46,5 MB → 49,1 MB (+2,6 MB, +5,5 %), medido con `CGO_ENABLED=0`. |
| `govulncheck` | `-mode=binary` (v1.10.0, BD 2026-12-16): sin vulnerabilidades. El modo fuente lo decide `vulnerability-scan.yml` en la PR de implementación. |

Opciones de la biblioteca que este ADR fija, con su ubicación en v0.18.2: `Config.RPID`, `RPOrigins`, `Timeouts` (`webauthn/types.go:37`, `:49`, `:126`); `TimeoutConfig.Enforce` (`types.go:189`), sin el cual la sesión no caduca (`login.go:153-155`, comprobación en `:241`, `:282`; `registration.go:196`); `BeginDiscoverableLogin` / `FinishPasskeyLogin` (`login.go:53`, `:217`); UV exigido si la sesión lo pide y UP siempre en login (`login.go:381-382`, `:394`); en registro UP se omite solo con mediación condicional (`registration.go:203-204`), que no se usa; coherencia de BE (`login.go:402-405`); contador (`authenticator.go:59-67`); `WithCredentialParameters`, `WithExclusions`, `WithAuthenticatorSelection`, `WithResidentKeyRequirement`, `WithConveyancePreference` (`registration_opt.go:8`, `:19`, `:33-35`, `:46-55`, `:78`); `WithUserVerification` (`login_opt.go:86`). `RPAllowCrossOrigin` queda en `false`, y `RPTopOrigins` y `RPOpaqueOrigins` sin configurar (valores iniciales; `types.go:51-72`, `:74-81`, `:91-93`). La biblioteca **no** guarda retos: devuelve `SessionData` (`webauthn/types_session.go:66-80`) y el hub lo custodia.

### 3. Configuración, RP y orígenes

| Variable | Contenido |
|---|---|
| `BITACORA_PASSKEY_RP_ID` | Nombre de host exacto del panel, p. ej. `bitacora.example.net`. Nunca un dominio padre ni una IP. |
| `BITACORA_PASSKEY_ORIGINS` | Lista separada por comas de orígenes `https://<RP_ID>` o `https://<RP_ID>:<puerto>`. Cada host debe ser igual al RP ID. |

El nombre mostrado es fijo («Bitácora»). RP ID y orígenes salen **solo** de esa configuración, nunca de `r.Host`, `X-Forwarded-Host` ni de la cabecera Origin. La función está apagada si falta cualquiera de las dos, si alguna es inválida, si `BITACORA_OIDC_INSECURE_COOKIES` está activo o si la fuente local no está configurada. Apagada: toda ruta `/auth/passkey/*` responde 404, el panel no muestra el botón y nada más cambia; una configuración inválida deja además una línea `slog` de error `passkey_config_invalid` al arrancar, para que la errata se vea. Ejemplo: desarrollo con `dev-bitacora.example.net` y producción con `bitacora.example.net` tienen passkeys separadas.

### 4. Ceremonias

| Aspecto | Decisión |
|---|---|
| Rutas | `POST /auth/passkey/login/begin`, `POST /auth/passkey/login/finish` (anónimas); `GET /auth/passkey/list`, `POST /auth/passkey/register/begin`, `POST /auth/passkey/register/finish`, `POST /auth/passkey/rename`, `POST /auth/passkey/remove` (con sesión). |
| Verificación de usuario | Registro: `WithAuthenticatorSelection` con `UserVerification: protocol.VerificationRequired` y clave residente requerida; aserción: `WithUserVerification(protocol.VerificationRequired)`. La biblioteca toma UV de la sesión (`registration.go:124-129`, `:203-208`; `login.go:147`, `:381-394`). Tras su retorno, el servidor comprueba también el bit UV de los datos de autenticador de la respuesta en ambas ceremonias (sin confiar en un indicador histórico de la credencial) y rechaza si falta. |
| Comprobaciones | Origen ∈ lista configurada, hash del RP ID, reto, firma y presencia (UP). |
| Retos | 32 bytes aleatorios (los genera la biblioteca), un solo uso (se borran al leerlos, haya éxito o no), caducan a los **120 s** (`Timeouts.Login.Timeout = 120s`, `Timeouts.Registration.Timeout = 120s` y ambos `Enforce = true`, más caducidad propia del almacén). Sin fijarlos, el valor por defecto es 300000 ms; `TimeoutUVD` no interviene porque UV nunca es `discouraged` (v0.18.2 `types.go:178-196`, `:211-227`, `const.go:20-22`, `registration.go:113-118`, `login.go:127-133`). Aserción: atada a un identificador de ceremonia en la cookie `bitacora_passkey` (HttpOnly, Secure, SameSite=Strict, `Path=/auth/passkey`, 120 s). Registro: además atada al identificador de sesión y a la confirmación del punto 8. |
| Almacén de retos | En memoria. Límite de 10 por IP de cliente y techo global de 1024 con la misma política que los logins OIDC pendientes (`hubauth.go:46-65`, `:592-629`): lleno, se expulsa el reto más antiguo de la IP que más acumula, en lugar de rechazar el nuevo. Se acepta que muchas IP puedan expulsar un reto legítimo; la contraseña y el código siguen funcionando. |
| Credenciales descubribles | `residentKey: "required"`; el login no pide usuario y envía `allowCredentials` vacío. |
| Modo del botón | Ceremonia modal al pulsar. Sin autorrelleno (conditional UI) en esta entrega: obligaría a emitir un reto a cada visitante anónimo al cargar la página. |
| Atestación | `none`: ninguna decisión depende del modelo de dispositivo y no se guarda el AAGUID. |
| Algoritmos | ES256 (−7) y RS256 (−257). |
| Registro | `excludeCredentials` con todas las registradas; máximo **10** passkeys; nombre de 1 a 64 caracteres imprimibles. |

### 5. Contador y copias

- Contador 0 (las passkeys de Apple lo envían siempre) se acepta siempre.
- Contador guardado > 0 y recibido ≤ guardado (`CloneWarning`): la biblioteca solo marca el indicador y no devuelve error por ello; el servidor debe comprobarlo explícitamente (`authenticator.go:59-66`, `login.go:412-424`) y, si está marcado, rechaza esa aserción, no se actualiza, se audita `passkey_counter_regression` y se avisa (punto 11). La passkey sigue registrada para que el operador decida quitarla.
- Se aceptan passkeys sincronizables (BE/BS). Se guarda BE al registrar; la biblioteca rechaza que cambie. BS se guarda y se muestra como «sincronizada». Consecuencia: una passkey del llavero de iCloud es tan segura como la cuenta de Apple que la sincroniza.

### 6. Una sola función para crear sesiones

Se crea una única función de emisión de sesión usada por login con contraseña, OIDC, instalación y passkey. Recibe fuente, sujeto, nombre, método (`password`, `oidc`, `setup`, `passkey`), alcance y generación; aplica la duración por fuente (local 12 h, OIDC la configurada), escribe la cookie y la línea de auditoría. Una sesión por passkey es una sesión local idéntica: misma cookie, mismas 12 h absolutas, mismo alcance `view`+`operate` y revocada por los mismos cambios de generación.

Antes de emitirla, la aserción válida pasa por una función del almacén local equivalente a `AuthenticateUserFromIP`, dentro de su mutex: `Disabled` ⇒ fallo; bloqueo activo ⇒ fallo; acierto ⇒ reinicia contadores y fija `LastSuccessIP`, como hoy. Una aserción fallida suma al contador global (retraso solo para respuestas fallidas) y al límite por IP, pero **nunca** al bloqueo de 5 intentos: sin usuario ni secreto que adivinar, cualquiera puede enviar aserciones inválidas, y contarlas haría el bloqueo más fácil de provocar que hoy. Todas las rutas nuevas entran en el presupuesto de login de `websecurity.go:422`, en cualquier método.

### 7. Errores uniformes

- `login/begin` responde siempre 200 con reto, `rpId`, `userVerification` y `allowCredentials` vacío, haya o no passkeys, esté o no bloqueada o desactivada la cuenta.
- `login/finish` responde un único 401 `{"error":"passkey sign-in failed"}` para reto ausente, caducado o repetido, credencial desconocida, firma inválida, sin UV/UP, contador regresivo, cuenta desactivada o bloqueada. Una credencial desconocida ejecuta una verificación contra una clave ficticia para igualar el trabajo.
- Incluso con aserción válida, cuenta bloqueada y cuenta desactivada reciben exactamente 401 `{"error":"passkey sign-in failed"}`; nunca se comunica `locked_until` por esta vía. El login existente conserva su comportamiento.

### 8. Reautenticación

Mecanismo nuevo y único: `register/begin`, `rename` y `remove` exigen sesión local válida **y**, en el mismo cuerpo, contraseña y un código TOTP actual. No se aceptan códigos de recuperación: sirven para recuperar acceso, no para crear credenciales; quien perdió el TOTP usa `rotate-totp`, que además purga. En registro, el reto emitido por `register/begin` es la confirmación de un solo uso: atado a la sesión y al propósito, caduca a los 120 s y se consume en `register/finish`. Por paridad se acepta la regla vigente: fallos desde una IP distinta de `LastSuccessIP` no avanzan el bloqueo (`local.go:462`); se aplica el límite por IP. Los demás fallos cuentan para el bloqueo; alcanzar el bloqueo por reautenticación además incrementa la generación (revoca toda sesión local) y avisa. CSRF: además de la comprobación existente, toda `POST /auth/passkey/*` exige `Content-Type: application/json` y una cabecera Origin exactamente igual a uno de los orígenes configurados. Quitar la última passkey no exige nada más (contraseña y código siguen valiendo); el panel lo advierte. Quitar cualquier passkey incrementa la generación y emite una sesión nueva para quien acaba de confirmar.

### 9. Almacenamiento

Las passkeys viven en el **mismo fichero de credencial** (`local-auth.json`, 0600), campo opcional `passkeys` y `passkey_user_handle` (32 bytes aleatorios, nuevo en cada purga). Cada registro: identificador interno corto, ID de credencial, clave pública COSE, algoritmo, contador, BE, BS, transportes, nombre, `created_at`, `last_used_at`. Sin AAGUID.

| Criterio | Fichero de credencial | Tabla SQLite + PostgreSQL |
|---|---|---|
| Purga atómica con la credencial | Sí: mismo `writeState` y mutex; un canje de token escribe estado nuevo y las borra por construcción (`setup.go:254-262`). | No: dos almacenes, sin transacción común. |
| Copia de seguridad | Viaja con la credencial. | Separada; restaurar una sola parte desincroniza. |
| Ilegible ⇒ error de arranque (ADR-0025) | Aplica sin regla nueva. | Exige otra regla. |
| Exposición | 0600, propietario `bitacora`. Clave pública no secreta; el ID es identificador. | Accesible a quien lea la base. |

Se mantiene `version: 1`; más de 10 passkeys o un registro malformado hacen el estado inválido. Un binario anterior ignora el campo y lo pierde en su siguiente escritura: falla hacia menos acceso, nunca hacia más.

### 10. Purgas y CLI

Borran **todas** las passkeys, regeneran `passkey_user_handle` e incrementan la generación: `auth local disable`, `rotate-totp` y canjear un token de instalación o de recuperación (`recover`). Equivalencia con lo pedido: «si se desactiva el doble factor» no existe por separado aquí; sus equivalentes reales son `disable` y `rotate-totp`. Se propone extender la purga a `rotate-password`, `regenerate-recovery-codes` e `init`, pendiente de la respuesta 4: si se acepta, los tres purgan y aumentan la generación; si se rechaza, conservan las passkeys y mantienen su comportamiento de generación existente. CLI nueva, con contraseña por TTY como las demás:

```text
bitacora-hub auth local passkeys list
bitacora-hub auth local passkeys remove <id>|--all
```

### 11. Avisos

No hay correo de cuenta y **no es un correo dedicado**. «Passkey añadida», «quitada», «todas borradas» y «contador regresivo» se envían como `notify.Notification` por el enrutador existente: `RuleID` `security.passkey_<evento>`, `Severity` `warn`, etiquetas `category: security`, `event`, `name` (nombre de la passkey), `ip`, `reason` en purgas; enlace a «Seguridad» si hay `-hub-url`. Nunca ID de credencial, clave ni secretos. Las rutas filtran por severidad y etiquetas como hoy; sin ruta configurada solo queda la ruta `log`. La línea de auditoría se escribe siempre; un fallo de envío nunca bloquea la operación.

### 12. Auditoría

Líneas «authentication event» con `method`, `subject` (`local:operator`), `ip` y, si aplica, `passkey_ref` (8 hex del SHA-256 del ID de credencial):

| `event` | Cuándo |
|---|---|
| `auth_login_success` (`method=passkey`) | Aserción válida, sesión emitida. |
| `auth_login_failure` (`method=passkey`, `reason`) | `passkey_challenge_invalid`, `passkey_unknown_credential`, `passkey_assertion_invalid`, `passkey_counter_regression`, `local_account_locked`, `local_authentication_disabled`. |
| `auth_passkey_registered` / `auth_passkey_renamed` / `auth_passkey_removed` | Gestión web o CLI. |
| `auth_passkey_purged` (`reason`, `count`) | Purgas del punto 10. |
| `auth_reauth_failure` | Contraseña o código incorrectos al confirmar. |

### 13. Debilidades actuales que se corrigen

- **Repetición de TOTP:** el estado guarda `last_totp_step`; se acepta un código solo si su período es posterior al último aceptado, en login y en confirmación. Efecto visible: tras entrar con un código hay que esperar al siguiente para confirmar. Enmienda ADR-0023 (abajo).
- **Tres sitios de emisión de sesión:** se sustituyen por la función del punto 6, con pruebas que fijan duración, generación y auditoría por fuente.

### 14. Panel

- Inicio de sesión: botón «Entrar con Face ID, Touch ID o una passkey» encima del formulario, solo si `/v1/auth/session` informa `passkey.enabled`, existe `PublicKeyCredential` y `location.hostname` es igual al `passkey.rp_id` informado. Fuera del origen configurado se muestra una nota con la dirección correcta; sin WebAuthn, nada. Un fallo muestra un mensaje genérico.
- «Seguridad»: tras `requireHuman`; lista nombre, alta, último uso y «sincronizada»; añadir, renombrar y quitar abren un diálogo con contraseña y código. Apagada: «Las passkeys no están activadas en este hub». Sin WebAuthn o fuera de origen: lista visible y alta deshabilitada con el motivo.
- Móvil primero (ADR-0014), accesible (etiquetas, foco, `role="alert"`), textos en inglés y español. Ninguna decisión depende del User-Agent ni de «ser un iPhone/iPad».

### 15. Amenazas

| Amenaza | Mitigación |
|---|---|
| Phishing / otro origen | El navegador firma el origen; el servidor lo compara con la lista configurada y el hash del RP ID. |
| Reto repetido o caducado | Un solo uso, 120 s, borrado al leer. |
| Firma falsa | Verificación con la clave registrada (biblioteca). |
| Respuesta sin UV / sin UP | Rechazo en servidor. |
| Sesión robada añade una passkey | Exige contraseña + TOTP actual; fallos bloquean y revocan; aviso. |
| CSRF en gestión | JSON + Origin exacto configurado + comprobación existente + SameSite. |
| Suplantación de tipo de dispositivo | Ninguna decisión usa User-Agent ni AAGUID; atestación `none`. |
| Degradación a contraseña | La contraseña + código sigue igual de fuerte que hoy; las passkeys no la debilitan (ver Consecuencias). |
| Dispositivo perdido | Quitar la passkey desde otro dispositivo o por CLI; UV impide usarlo sin desbloquear. |
| Cuenta de Apple comprometida | Riesgo aceptado y declarado; mitigación: quitar passkeys, aviso al añadir. |
| Proxy mal configurado | RP ID y orígenes no dependen de cabeceras; las CIDR de confianza solo afectan a la IP para límites y auditoría. |
| Saturar el almacén de retos | Límite por IP de cliente, techo global con expulsión, límite de peticiones por IP. |
| Reinicio del hub a mitad | Retos y sesiones en memoria se pierden; la ceremonia falla de forma genérica y se repite. |

### 16. Plan de pruebas (escritas antes del código)

Las aserciones se construyen en los tests con un autenticador software sobre `crypto/ecdsa` (solo en `_test.go`).

| Grupo | Casos |
|---|---|
| Login | éxito; opciones de aserción enviadas al navegador con UV `required`; reto repetido; reto caducado; origen ajeno; RP ID ajeno; firma falsa; sin UV; sin UP; credencial desconocida; cuenta bloqueada; cuenta desactivada; contador 0 aceptado; contador regresivo rechazado; respuestas idénticas en todos los fallos. |
| Gestión | opciones de registro enviadas al navegador con UV `required`; registro sin confirmación; confirmación reutilizada; código de recuperación rechazado; máximo 10; `excludeCredentials`; quitar revoca sesiones. |
| Purgas | `disable`, `rotate-totp`, canje de instalación y de `recover`; si se acepta la extensión, también `rotate-password`, `regenerate-recovery-codes` e `init`; sesiones revocadas por generación. |
| Transversal | límite por IP en cada ruta nueva; función apagada sin configuración o con configuración inválida (404, sin botón); contraseña + código y códigos de recuperación funcionando con la función encendida y apagada; repetición de TOTP rechazada; la función única de sesión fija 12 h local y la TTL de OIDC. |

Lo que no prueban: autenticadores de plataforma reales (Face ID, Touch ID, llavero de iCloud, Safari). Se cubre con un guion manual en el hub de desarrollo con iPhone, iPad y Mac (alta, login, sincronización, quitar, purga por CLI, origen equivocado) cuyo resultado se adjunta a la PR, y con una revisión de seguridad independiente antes del merge.

### 17. Despliegue

Apagado por defecto. Primero en el hub de desarrollo; producción solo por decisión explícita del propietario. Apagar = quitar las dos variables y reiniciar: las rutas responden 404 y las passkeys guardadas quedan inertes en el fichero hasta volver a encender o purgar con la CLI.

### Enmiendas (se aplican al aceptar este ADR, como nota de cabecera en cada uno)

| ADR | Texto exacto |
|---|---|
| 0023, `:56` | Tras «Solo la CLI local del servidor puede establecer o rotar la credencial» se añade: «, salvo el registro de passkeys de ADR-0035 con sesión local y confirmación de contraseña y TOTP». |
| 0023, `:78-82` | Tras «ni restablecimiento remoto.» se añade: «Única excepción: el registro de passkeys de `local:operator` definido en ADR-0035, desde una sesión local y confirmando contraseña y TOTP en el momento.» |
| 0023, `:49-51` | Tras «un período anterior o posterior» se añade: «, y nunca un período igual o anterior al último aceptado (ADR-0035)». |
| 0023, `:40-45` | Tras «generación de sesión» se añade: «y los registros públicos de passkeys de ADR-0035». |
| 0023, `:67-70` | Tras la frase que termina en «revoca todas sus sesiones.» se añade una frase aparte: «Deshabilitar la fuente local, rotar el TOTP y canjear un token de instalación o de recuperación borran además todas las passkeys (ADR-0035).» Según la pregunta 4, se añade a continuación: si se acepta, «Rotar la contraseña, regenerar los códigos de recuperación y la orden `init` también borran todas las passkeys (ADR-0035).»; si se rechaza, «Rotar la contraseña, regenerar los códigos de recuperación y la orden `init` conservan las passkeys (ADR-0035).» |
| 0025, `:25` | Tras «consume el token de forma atómica» se añade: «; si ya existía una credencial, sus passkeys se borran (ADR-0035)». |
| 0025, `:31` | Tras «revoca todas sus sesiones» se añade: «y borra todas las passkeys (ADR-0035)». |
| 0025, `:17` | Tras «permanece vigente» se añade: «; ADR-0035 añade como único otro alta web el registro de passkeys con sesión y confirmación». |

ADR-0014 no se enmienda: el emparejamiento exige una sesión humana y una sesión por passkey lo es; el token de dispositivo no cambia.

## Alternativas consideradas

- **Passkey solo como segundo factor (se sigue pidiendo contraseña).** Se descarta: el propietario pidió entrar sin contraseña, y la UV ya aporta el segundo factor.
- **Delegar en un IdP externo con passkeys por OIDC.** Se descarta como camino principal: vuelve a depender de un tercero, justo lo que ADR-0023 evitó; sigue disponible para quien ya use OIDC.
- **Solo llaves físicas.** Se descarta: no cubre Face ID / Touch ID, que es lo pedido; una llave física sigue siendo una passkey válida.
- **No hacer nada.** Se descarta: se pierde la mejora contra phishing en el uso diario y las dos correcciones del punto 13; sigue siendo la opción si este ADR se rechaza.
- **Guardar en tablas SQLite/PostgreSQL.** Se descarta (tabla del punto 9).
- **Escribir la verificación WebAuthn a mano.** Se descarta: CBOR, COSE y firmas son terreno de errores sutiles.

## Consecuencias

### Positivas

- Inicio de sesión resistente a phishing y sin teclear secretos en el móvil.
- Se cierra la repetición de TOTP y se unifica la emisión de sesiones.
- Las purgas obligatorias expulsan también passkeys ajenas; la extensión a otros cambios depende de la respuesta 4.

### Negativas

- Mientras exista la alternativa de contraseña + código, un atacante puede elegirla: las passkeys no elevan el suelo de seguridad, solo lo igualan.
- Siete módulos nuevos, +2,6 MB de binario y una biblioteca cuyas vulnerabilidades pasan a ser nuestras.
- Una passkey sincronizada depende de la seguridad de la cuenta de Apple.
- Las rotaciones que purgan obligan a volver a registrar las passkeys.
- Tras entrar con un código hay que esperar al siguiente para confirmar una gestión.
- Primera pantalla web que crea credenciales: más superficie, más pruebas, revisión de seguridad obligatoria.
- Cambiar el nombre del panel invalida todas las passkeys.

## Notas de implementación

- Orden: (1) función única de sesión y corrección de TOTP con sus pruebas; (2) almacén y CLI; (3) ceremonias; (4) panel. Cada paso en su PR.
- Las pruebas del punto 16 llegan antes del código en cada PR; los tests de `internal/hubauth` no necesitan PostgreSQL.
- El guion manual y la revisión de seguridad se enlazan desde la PR del paso 3.

## Preguntas abiertas para el propietario

1. ¿Aceptas que una passkey del llavero de iCloud sea tan segura como tu cuenta de Apple? Si no, habría que prohibir las passkeys sincronizables, y en iPhone y Mac la función dejaría de ser útil.
2. ¿Con qué dirección exacta se abrirá el panel en producción? Cambiarla después deja inservibles todas las passkeys.
3. ¿Qué canales de notificación ya configurados deben recibir los avisos de seguridad?
4. ¿Te parece bien que cambiar la contraseña, regenerar los códigos de recuperación o inicializar de nuevo la cuenta también borre las passkeys?
5. ¿Te sirven 10 passkeys como máximo?
6. ¿Cuándo, y con qué prueba previa en el panel de pruebas, quieres activarlo en producción?

## Decisiones del propietario al aceptar (2026-12-30)

El propietario aceptó este ADR con las enmiendas propuestas a ADR-0023 y
ADR-0025. Respuestas a las preguntas abiertas:

1. **Passkeys sincronizadas por el llavero de iCloud:** aceptadas, con la
   consecuencia declarada (son tan seguras como la cuenta de Apple).
2. **Dirección del panel en producción:** la que ya usa hoy. No se publica en
   este documento; se fija en la configuración al activar la función.
3. **Canales para los avisos de seguridad:** sin canal designado todavía. Se
   decide al activar la función; mientras no haya ruta configurada, el aviso
   queda solo en el registro del servidor, como prevé el punto 11.
4. **Ampliación de la purga:** aceptada. `rotate-password`,
   `regenerate-recovery-codes` e `init` también borran todas las passkeys e
   incrementan la generación. Donde este ADR dice «pendiente de la respuesta
   4», rige la variante «si se acepta», incluida la enmienda de ADR-0023
   `:67-70` y la fila de purgas del plan de pruebas.
5. **Máximo de 10 passkeys:** aceptado.
6. **Activación en producción:** solo por decisión expresa del propietario y
   después de probarlo él mismo en el panel de pruebas con sus dispositivos.
