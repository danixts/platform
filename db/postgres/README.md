# db/postgres

Conexión Postgres con GORM y BaseRepo genérico.

## Conexión

```go
db, err := postgres.New(postgres.Config{
    DSN:      "postgres://user:pass@localhost:5432/mydb?sslmode=disable",
    LogLevel: postgres.LogWarn, // Silent | Error | Warn | Info
})
defer postgres.Close(db)
```

## BaseRepo

Embedding en repositorios propios:

```go
type UserRepo struct {
    postgres.BaseRepo[User]
}

func NewUserRepo(db *gorm.DB) *UserRepo {
    return &UserRepo{BaseRepo: postgres.NewBaseRepo[User](db)}
}
```

Métodos disponibles:

```go
repo.Create(ctx, &user)
repo.Save(ctx, &user)
repo.First(ctx, postgres.Where("uid = ?", uid))
repo.Find(ctx, postgres.Where("org_uid = ?", orgUID), postgres.Order("created_at DESC"))
repo.Count(ctx, postgres.Where("active = ?", true))
repo.UpdateWhere(ctx, map[string]any{"status": "inactive"}, postgres.Where("org_uid = ?", orgUID))
repo.DeleteWhere(ctx, postgres.Where("uid = ?", uid))
```

## Scopes disponibles

```go
postgres.Where(query, args...)
postgres.Order(order)
postgres.Limit(n)
postgres.Offset(n)
postgres.Preload(relation, args...)
```

Se pueden combinar:

```go
repo.Find(ctx,
    postgres.Where("org_uid = ?", orgUID),
    postgres.Where("active = ?", true),
    postgres.Order("created_at DESC"),
    postgres.Limit(20),
    postgres.Offset((page-1)*20),
)
```

## Acceso directo a GORM

Para queries complejas:

```go
repo.DB.WithContext(ctx).Raw("SELECT ...").Scan(&result)
```

## Notas

- `PrepareStmt` viene apagado: los prepared statements del servidor fallan con PgBouncer en modo transacción. Actívalo solo en modo sesión.
- El logger respeta el umbral de consulta lenta configurado y no registra `ErrRecordNotFound`.

## Paginación por cursor

```go
page, err := postgres.PaginateCursor(
    db.Where("account_uid = ?", accountUID),
    postgres.CursorSort{
        Column: "created_at", Kind: postgres.CursorTime,
        IDColumn: "uid", IDKind: postgres.CursorUUID, Desc: true,
    },
    cursor, limit,
    func(c Charge) postgres.CursorKey { return postgres.TimeKey(c.CreatedAt, c.UID) },
)
```

- Responde `items`, `limit`, `next_cursor` y `has_more`. No trae total.
- Las dos columnas deben ser `NOT NULL`, el id único, y salir de constantes, nunca del usuario.
- El orden necesita un índice con el filtro de la cuenta primero: `(account_uid, created_at DESC, uid DESC)`.
- `ErrInvalidCursor` se responde como 400.
