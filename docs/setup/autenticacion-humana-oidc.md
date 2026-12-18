# Autenticación humana del hub con OIDC

Implementa [ADR-0019](../adr/0019-autenticacion-humana.md). OIDC es **opcional**, pero el hub ya no funciona sin ninguna fuente de acceso: desde [ADR-0025](../adr/0025-instalacion-y-recuperacion-local-de-credencial.md), un hub sin OIDC y sin credencial local **no sirve el panel ni los datos** y solo muestra la pantalla de instalación. Ver [autenticación local](autenticacion-local.md#cambio-incompatible-el-hub-ya-no-arranca-abierto).

> ADR-0023 añade una segunda fuente de identidad humana que convive con esta: la [autenticación local con contraseña y TOTP](autenticacion-local.md). Activar una no desactiva la otra.

## Por qué existe

Los tokens de ingesta de ADR-0008 autentican máquinas y el emparejamiento de ADR-0014 identifica dispositivos lectores. Ninguno responde a la pregunta de quién es la persona que abre la interfaz.

Poner un proxy de identidad delante —Cloudflare Access, por ejemplo— protege el borde, pero solo el borde. Si el origen escucha en una IP pública, conocerla basta para recibir la interfaz sin pasar por él. Esta autenticación cierra ese hueco desde dentro del hub.

> **Blindar el origen no sustituye a autenticar.** Sigue aplicando la [guía de blindaje del origen](blindaje-origen-cloudflare.md): son medidas complementarias, no alternativas.

## Lo que el hub NO hace

No guarda contraseñas, ni hashes, ni flujos de recuperación, ni MFA propio. La identidad vive en un proveedor que tú controlas, con su ciclo de vida de cuentas y su segundo factor. El hub solo comprueba que quien llama trae una sesión válida.

## Configuración

Variables de entorno. Con cualquiera de las tres primeras vacía, la autenticación OIDC queda desactivada. **Con OIDC activo, al menos una de las dos listas de permitidos es obligatoria** (ver [Quién puede entrar](#quién-puede-entrar)):

| Variable | Obligatoria | Qué es |
| --- | --- | --- |
| `BITACORA_OIDC_ISSUER` | sí | URL del emisor, la que publica `/.well-known/openid-configuration` |
| `BITACORA_OIDC_CLIENT_ID` | sí | Identificador de cliente que te da el proveedor |
| `BITACORA_OIDC_REDIRECT_URL` | sí | `https://tu-hub/auth/callback` |
| `BITACORA_OIDC_CLIENT_SECRET` | según proveedor | Secreto de cliente |
| `BITACORA_OIDC_ALLOWED_SUBJECTS` | una de las dos | Lista separada por comas de `sub` (identificador estable del proveedor) autorizados a entrar |
| `BITACORA_OIDC_ALLOWED_EMAILS` | una de las dos | Lista separada por comas de correos autorizados; solo cuentan si el proveedor los marca como verificados |
| `BITACORA_OIDC_SESSION_TTL` | no | Duración de sesión, formato de Go (`12h` por defecto) |
| `BITACORA_OIDC_INSECURE_COOKIES` | no | Quita el flag `Secure` de las cookies. **Solo para desarrollo local sobre HTTP.** |

Son variables de entorno y no flags a propósito: un secreto pasado como flag es visible para cualquiera que pueda ejecutar `ps` en la máquina.

Con systemd, van en el `EnvironmentFile` de la unit del hub, con permisos `0640` y grupo del servicio.

## Ejemplo con Authentik

1. Crea un proveedor OAuth2/OpenID en Authentik.
2. Tipo de concesión: **Authorization Code**. El hub usa PKCE (S256) siempre.
3. URI de redirección: `https://tu-hub/auth/callback`, exacta.
4. Ámbitos: `openid`, `profile`, `email`.
5. Copia el *client id* y el *client secret* al `EnvironmentFile`.

```
BITACORA_OIDC_ISSUER=https://auth.tu-dominio/application/o/bitacora/
BITACORA_OIDC_CLIENT_ID=...
BITACORA_OIDC_CLIENT_SECRET=...
BITACORA_OIDC_REDIRECT_URL=https://tu-hub/auth/callback
BITACORA_OIDC_ALLOWED_SUBJECTS=3f6c1a52-...
```

## Quién puede entrar

OIDC prueba quién es una persona **ante el proveedor**, no si debe entrar en este hub. Con un proveedor abierto (cualquier cuenta de Google o GitHub, un directorio multiinquilino) cualquiera se autentica. Por eso el hub **se niega a arrancar** con OIDC activo si no hay ningún identificador permitido, y no existe ningún modo «dejar entrar a todos». El error nombra las dos variables.

- **`BITACORA_OIDC_ALLOWED_SUBJECTS`** es el identificador recomendado: el `sub` del id_token es estable, no se reasigna y es único dentro del emisor configurado. Coincidencia exacta, sensible a mayúsculas.
- **`BITACORA_OIDC_ALLOWED_EMAILS`** es más cómodo, pero su fiabilidad **depende del proveedor**: solo coincide si el id_token trae `email_verified: true` (booleano; la cadena `"true"` o la ausencia del claim no valen). Se compara solo en ASCII: mayúsculas/minúsculas ASCII se igualan, pero un correo del claim con caracteres no ASCII, de control o con espacios al principio o al final **nunca coincide** (no se normaliza). Las entradas de la lista con caracteres no ASCII se rechazan al arrancar: las direcciones internacionalizadas deben permitirse por `sub`. Úsalo solo si tu proveedor verifica de verdad los correos y no deja a los usuarios cambiarlos sin reverificar.
- **No hay dominios ni comodines** (`@empresa.com`, `*`): en un proveedor multiinquilino o que no verifica correos equivalen a abrir la puerta. Tampoco grupos ni roles, que son claims propios de cada proveedor.

Sintaxis: valores separados por comas, con espacios alrededor tolerados. Una entrada vacía (`a,,b`), un comodín o un correo mal formado hacen que el hub no arranque, con el motivo en el error.

```
BITACORA_OIDC_ALLOWED_SUBJECTS=3f6c1a52-9d1e-4c0b-8a77-0d2f5b9e1a10,auth0|65f0c2
BITACORA_OIDC_ALLOWED_EMAILS=ana@empresa.com,luis@empresa.com
```

### Cómo encontrar tu `sub`

Inicia sesión una vez con una lista que no te incluya (por ejemplo, con un correo cualquiera en `BITACORA_OIDC_ALLOWED_EMAILS`). El hub responde `403` y registra, sin tokens:

```
WARN authentication event event=auth_login_denied method=oidc issuer=https://auth.tu-dominio/... subject=3f6c1a52-... reason=not_allowlisted
```

Copia el `subject` a `BITACORA_OIDC_ALLOWED_SUBJECTS` y reinicia. También puedes leerlo en el claim `sub` del id_token de tu proveedor.

### Dónde se comprueba

- **Al volver del proveedor** (`/auth/callback`): `sub` es obligatorio (vacío o en blanco se rechaza). Los claims opcionales se leen por separado: un `email`/`email_verified` mal formado (p. ej. `"true"` como cadena) solo desactiva la coincidencia por correo y no impide entrar por `sub`; un `name` mal formado se ignora. Una identidad que no está en la lista recibe un `403` genérico, sin cookie de sesión y sin revelar la lista ni sus valores.
- **En cada petición con sesión**: la identidad se vuelve a comprobar contra la lista vigente, de modo que quitar a alguien le corta el acceso sin esperar al TTL. Como la lista se lee del entorno y las sesiones viven en memoria, en la práctica quitar a alguien y reiniciar el hub cierra su sesión.
- **En el cálculo de alcance** (`ScopeFor`): una identidad OIDC que no haya pasado la comprobación no obtiene ningún permiso, aunque otro código la construya.

Los intentos de entrada denegados quedan en el log con emisor y `sub` (nunca tokens). La autenticación local no cambia.

## Qué cambia al activarlo

La columna «Sin OIDC» supone que existe una credencial local; sin ninguna de las dos fuentes, todo lo que no sea `/v1/ingest` queda cerrado tras la pantalla de instalación.

| Ruta | Sin OIDC | Con OIDC |
| --- | --- | --- |
| `/` (interfaz web) | exige sesión local | exige sesión; redirige al proveedor |
| `/v1/summary`, `/v1/events`, `/v1/logs`, `/v1/inventory` | token de dispositivo | token de dispositivo **o** sesión humana |
| `/v1/ingest` | token de máquina (ADR-0008) | **sin cambios**, token de máquina |
| `/v1/devices/pair`, `/v1/devices/claim`, `/v1/devices`, `/v1/devices/{id}/revoke` | sesión humana | sesión humana |

**`/v1/ingest` no pasa por la autenticación humana, ni puede.** Está registrada como ruta exacta en el mux del hub, por delante del resto, y hay un test de regresión que falla si alguien lo cambia. Si esa frontera se moviera, todos los agentes dejarían de reportar a la vez y el hub seguiría pareciendo sano.

Una persona con sesión no necesita además un token de dispositivo: preguntarle dos veces por lo mismo no añade seguridad.

## Endpoints nuevos

- `GET /auth/login` — inicia el flujo. Admite `?return_to=`, restringido a rutas de este mismo hub.
- `GET /auth/callback` — retorno del proveedor.
- `GET /auth/logout` — cierra la sesión en el servidor, no solo en el navegador.
- `GET /auth/me` — devuelve la identidad activa en JSON.
- `GET /v1/auth/session` — estado de la frontera humana del hub; responde `200` con o sin sesión. Ver la [guía de autenticación local](autenticacion-local.md#comprobar-en-qué-estado-está-un-hub).

## Límites conocidos

- **Las sesiones viven en memoria.** Reiniciar el hub cierra la sesión de todo el mundo y obliga a volver a entrar. Es coherente con ADR-0003, que mantiene todas las capas embebidas y sin servicio externo obligatorio.
- **Si configuras un emisor y el hub no puede alcanzarlo al arrancar, no arranca.** Es deliberado: arrancar con la autenticación silenciosamente desactivada serviría la interfaz a cualquiera, que es justo el agujero que esto viene a cerrar.
- **La autorización es una lista de permitidos, no roles.** Todo el que está en la lista tiene los mismos permisos (ver y operar todos los hosts). Restringir por grupo, rol o host sigue siendo una decisión aparte.
- **Los logins en curso están acotados por origen.** Cada origen (la dirección que resuelve `BITACORA_TRUSTED_PROXY_CIDRS`; las direcciones IPv6 se agrupan por /64, las IPv4 van por dirección) puede tener como máximo 10 logins pendientes de `/auth/oidc/login`; el siguiente recibe `429` con `Retry-After`, de modo que un origen no puede agotar el cupo de los demás. Un login pendiente caduca a los 5 minutos. Existe además un tope global de 16384 solo para proteger la memoria: al alcanzarlo se expulsa el login pendiente más antiguo **del origen que más tiene**, no del más antiguo en general, de modo que una inundación expulsa sobre todo sus propias entradas. `/auth/callback` no crea estado nuevo (consume un `state` de un solo uso), así que no necesita límite propio.
- **Sin `BITACORA_TRUSTED_PROXY_CIDRS`, detrás de un proxy privado o de loopback, todos los clientes comparten un único cupo y el límite por origen no actúa.** Limitar por esa dirección compartida dejaría fuera a todo el mundo, así que esas peticiones se admiten siempre (`ClientThrottleKey` devuelve vacío) y solo las cubre el tope global: una inundación puede expulsar logins legítimos en curso. Configura `BITACORA_TRUSTED_PROXY_CIDRS` cuando haya un proxy delante.
- **Riesgo residual:** un atacante distribuido (miles de direcciones) o sostenido puede seguir expulsando logins pendientes por el tope global y hacer fallar a quien tarde en completarlo. La solución estructural es dejar de guardar estado en el servidor (nonce y verificador PKCE firmados o cifrados en la cookie de estado); quedan como mejoras futuras, junto con un limitador de peticiones por dirección para `/auth/oidc/login` en `websecurity` (hoy se acota el estado retenido, no la tasa).

## Cambio incompatible: actualizar con OIDC ya activo

Las versiones anteriores dejaban entrar a cualquier cuenta que el proveedor autenticara. Ahora, **un hub con OIDC configurado y sin `BITACORA_OIDC_ALLOWED_SUBJECTS` ni `BITACORA_OIDC_ALLOWED_EMAILS` no arranca** y deja de servir hasta que los definas. Antes de actualizar, añade al `EnvironmentFile` al menos tu propio `sub` (o correo verificado). Si ya actualizaste y el hub no arranca, define la variable y reinícialo: no hay otra vía mientras OIDC siga configurado.
