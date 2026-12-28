# ADR-0019: Autenticación humana del hub

- **Estado:** Sustituido parcialmente por ADR-0023
- **Fecha:** 2026-09-06

## Contexto

Los tokens de ingesta de ADR-0008 autentican máquinas y el emparejamiento por QR de ADR-0014 identifica dispositivos lectores. Ninguno resuelve la identidad de una persona que abre la interfaz web del hub.

Cloudflare Access protege el borde con Google, GitHub, OTP por correo y 2FA, pero solo se aplica en Cloudflare. Si el origen escucha en una IP pública, conocerla permite eludir Access y recibir la interfaz sin autenticación. Los endpoints de datos siguen exigiendo un bearer token, pero exponer la interfaz sigue siendo una frontera incorrecta.

Hacer de Cloudflare un requisito contradice el principio de no depender de terceros que ADR-0014 aplica a APNs. Una instalación autoalojada sin Cloudflare no puede quedar con un hub desprotegido. La restricción decisiva es la misma de ADR-0014: un único mantenedor, por afición y sin ingresos. La autenticación exige correcciones de seguridad, recuperación de cuentas, rotación de secretos y soporte permanente.

## Decisión

Se integra **OIDC nativo opcional** en el hub y el operador puede conectarlo a un proveedor que controle (por ejemplo, Authentik) o a Google o GitHub cuando acepte esa dependencia. El hub mantiene una frontera de autenticación propia, pero no administra el ciclo de vida de las cuentas OIDC.

El despliegue debe blindar siempre el origen por separado. Para instalaciones con Cloudflare, [la guía de blindaje](../setup/blindaje-origen-cloudflare.md) describe firewall limitado a rangos oficiales o Cloudflare Tunnel. Sin Cloudflare, el operador debe usar su propio proxy de identidad, VPN y firewall restrictivo; ocultar el origen no sustituye la autenticación humana.

Este ADR autorizó e introdujo OIDC nativo opcional. La decisión de descartar una
credencial local propia queda sustituida por [ADR-0023](0023-autenticacion-local-y-alcance-por-servidor.md): conserva OIDC como fuente de identidad y añade una fuente local deliberadamente limitada para conservar disponibilidad durante una caída del IdP o de Cloudflare.

## Alternativas consideradas

- **OIDC nativo contra un proveedor externo.** Recomendado: reutiliza MFA, recuperación y ciclo de vida de cuentas del proveedor, y permite que cada instalación elija uno. A cambio, incorpora OIDC al hub y el operador debe mantener un proveedor disponible; Google o GitHub añaden dependencia de terceros.
- **Usuario y contraseña propios con TOTP.** Esta alternativa queda reconsiderada y decidida en ADR-0023 con un alcance mucho menor: una sola credencial creada y rotada por CLI, sin registro ni recuperación por correo, sobre las sesiones existentes. El hub asume explícitamente la custodia y la superficie de ataque restante.
- **Delegar toda la identidad a un proxy.** Válido como patrón de despliegue y útil para Cloudflare Access, Authelia o un proxy corporativo. Se descarta como única garantía: es fácil dejar el origen expuesto, no ofrece un camino uniforme sin terceros y traslada seguridad crítica a una configuración que el hub no puede verificar.

## Consecuencias

### Positivas

- Las instalaciones pueden conservar control de identidad y MFA mediante un IdP autoalojado.
- Se evita construir un almacén de credenciales y flujo de recuperación propios.
- Cloudflare permanece opcional y el blindaje de origen queda documentado.

### Negativas

- OIDC añade configuración, claves de cliente, redirecciones y compatibilidad que el único mantenedor tendrá que mantener.
- No usar Cloudflare no elimina el trabajo del operador: deberá proteger la red y disponer de un IdP o proxy bajo su control.
- OIDC requiere un proveedor disponible; las instalaciones que dependan solo de él deben seguir planificando esa dependencia.

## Notas de implementación

- OIDC ya separa tokens de agentes y dispositivos de sesiones humanas; ADR-0023 extiende esa misma separación a la identidad local y al alcance por host.
- No aceptar tráfico público directo al origen cuando se use un proxy de identidad: aplicar firewall por rangos de Cloudflare o Cloudflare Tunnel, o el equivalente operado por la instalación.
- Documentar una ruta autoalojada sin Cloudflare antes de aceptar el ADR.

## Enmienda 2026-12-13: lista de identidades permitidas

OIDC autentica a una persona ante el proveedor, pero este ADR no decía quién puede entrar en el hub: `ScopeFor` daba ver y operar todos los hosts a cualquier `sub` no vacío. Con un proveedor abierto (cuentas de Google o GitHub, directorios multiinquilino) eso convertía a cualquiera en operador completo.

Decisión:

- Con OIDC activo es **obligatoria** una lista de identidades permitidas: `BITACORA_OIDC_ALLOWED_SUBJECTS` y/o `BITACORA_OIDC_ALLOWED_EMAILS` (separadas por comas). Si ambas están vacías el hub no arranca; no hay modo «permitir a todos». La sintaxis se valida al arrancar y rechaza entradas vacías, comodines y valores mal formados.
- El identificador de referencia es el `sub`, estable y único dentro del emisor configurado. El correo se admite solo con `email_verified == true` (booleano), sin distinguir mayúsculas y tras recortar espacios; su fiabilidad depende del proveedor. Se excluyen dominios y comodines (equivalen a abrir el acceso en proveedores multiinquilino o que no verifican correos) y los grupos o roles (claims específicos de cada proveedor).
- Se aplica en dos puntos del `Authenticator`: en el callback, antes de crear la sesión (`403` genérico, sin cookie, sin revelar la lista), y en cada resolución de identidad, de modo que una identidad retirada pierde la sesión sin esperar al TTL. Cualquier claim ausente o malformado deniega.
- `ScopeFor` solo concede alcance a una identidad OIDC marcada por el `Authenticator` tras esa comprobación (campo no exportado), por lo que ninguna otra ruta de código puede fabricar un operador OIDC.
- Los accesos denegados se registran con emisor y `sub`, nunca tokens. La autenticación local (ADR-0023) no cambia.

Esto sustituye la afirmación de que el hub no guarda autorización por sujeto para OIDC; el modelo sigue siendo de un único nivel (todo identificado y permitido ve y opera todos los hosts).

