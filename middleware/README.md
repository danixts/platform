# middleware

Fiber middlewares y helpers de identidad para microservicios.

## Setup

```go
app := fiber.New()
app.Use(middleware.RequestID())
app.Use(middleware.AccessLog())
app.Use(middleware.Recover())
app.Use(middleware.Tenant()) // extrae identity de headers X-*
```

### Opciones de Tenant

```go
app.Use(middleware.Tenant(middleware.Options{
    RequireValid:   true,
    RequireAccount: true,
    OnReject: func(c fiber.Ctx, reason string) error {
        return c.Status(401).JSON(fiber.Map{"error": reason})
    },
}))
```

## Leer identidad en handlers

Un campo:

```go
uid := middleware.GetUserUID(c)
org := middleware.GetOrgUID(c)
```

Múltiples campos (un solo lookup):

```go
id := middleware.GetIdentity(c)
uid := id.UserUID
org := id.OrgUID
role := id.Role
```

Todos los getters disponibles:

| Getter | Tipo | Header |
|--------|------|--------|
| `GetIsValid` | `bool` | `X-Is-Valid` |
| `GetAuthType` | `string` | `X-Auth-Type` |
| `GetUserUID` | `string` | `X-User-Uid` |
| `GetUsername` | `string` | `X-Username` |
| `GetEmail` | `string` | `X-Email` |
| `GetRole` | `string` | `X-Role` |
| `GetIsSuperAdmin` | `bool` | `X-Is-Super-Admin` |
| `GetIsInternal` | `bool` | `X-Is-Internal` |
| `GetUserStatus` | `string` | `X-User-Status` |
| `GetTimezone` | `string` | `X-Timezone` |
| `GetTimezoneOffset` | `string` | `X-Timezone-Offset` |
| `GetAccountUID` | `string` | `X-Account-Uid` |
| `GetOrgUID` | `string` | `X-Org-Uid` |
| `GetProductSlugs` | `[]string` | `X-Product-Slugs` |
| `GetRequestID` | `string` | `X-Request-Id` |

## Métodos de Identity

```go
id.IsAuthenticated()      // IsValid && UserUID != ""
id.HasProduct("billing")  // verifica slug en ProductSlugs
```

## Servicios con headers custom (gateway propio)

Si el gateway inyecta headers distintos a los X-* estándar, usá `SetIdentity` en tu middleware propio para poblar el contexto y poder usar todos los getters del SDK:

```go
// middleware propio del servicio
func Tenant() fiber.Handler {
    return func(c fiber.Ctx) error {
        uid := c.Get("x-user-id")
        accountUID := c.Get("x-account-id")
        // validaciones...

        middleware.SetIdentity(c, &middleware.Identity{
            IsValid:    true,
            UserUID:    uid,
            AccountUID: accountUID,
            Role:       c.Get("x-role"),
            Timezone:   c.Get("x-timezone"),
        })
        return c.Next()
    }
}

// en handlers, los getters del SDK funcionan igual
uid := middleware.GetUserUID(c)
org := middleware.GetAccountUID(c)
```

## Request ID standalone

Si no usás `Tenant`, el request ID está disponible por separado:

```go
app.Use(middleware.RequestID())

rid := middleware.RequestIDFromContext(c)
```

## Access log

- No registra las rutas de salud ni `/metrics`.
- `WithAccessLogFields` agrega campos propios; omite los vacíos y corre después del handler, así que ve lo que guardaron otros middlewares.
- El status sale del error cuando todavía no se escribió la respuesta. Un error de dominio con `HTTPStatus() int` se registra con su propio status, no como 500.
- No mide el cuerpo de `text/event-stream`: leerlo bloquearía la respuesta.
- La ruta registrada es la plantilla, sin ids.
- El request ID sale de `RequestID()`; sin ese middleware, del header.
