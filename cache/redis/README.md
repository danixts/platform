# cache/redis

Cliente Redis y Dragonfly con API simplificada sobre valkey-go. La API no expone tipos de la librería.

## Conexión

```go
client, err := redis.New(redis.Config{
    URL:         "redis://localhost:6379",
    PingTimeout: 3 * time.Second, // default: 3s
})
```

`New` insiste si el servidor todavía no acepta conexiones y no tarda más que `PingTimeout`, aunque el servidor acepte la conexión y no responda. La marcación usa 3s salvo que la URL traiga `dial_timeout`. El cliente usa 4 conexiones, sin importar `GOMAXPROCS`.

La URL admite `redis://[usuario:clave@]host:puerto[/base]` y `rediss://` para TLS; la clave va codificada (percent encoding). Parámetros: `?skip_verify=true`, `?dial_timeout=2s` y `?max_retries=0`, que desactiva los reintentos de lectura.

## Operaciones básicas

```go
// set con TTL
client.Set(ctx, "session:abc", token, 24*time.Hour)

// get
value, found, err := client.Get(ctx, "session:abc")
if !found { /* cache miss */ }

// varias claves en un solo viaje, en el mismo orden
lookups, err := client.MGet(ctx, "cfg:a", "cfg:b")
if lookups[0].Found { use(lookups[0].Value) }

// delete
client.Delete(ctx, "session:abc", "session:xyz")

// existe
ok, err := client.Exists(ctx, "session:abc")

// extender TTL
client.Expire(ctx, "session:abc", 1*time.Hour)
```

## Sets

```go
client.SAdd(ctx, "org:123:members", "user:a", "user:b")
client.SRem(ctx, "org:123:members", "user:a")

members, err := client.SMembers(ctx, "org:123:members")
ok, err := client.SIsMember(ctx, "org:123:members", "user:b")
```

## Locks

```go
ok, err := client.SetNX(ctx, "lock:invoice:1", token, 30*time.Second)
if err != nil { /* resultado desconocido: el lock pudo quedar tomado */ }

released, err := client.CompareAndDelete(ctx, "lock:invoice:1", token)
```

## Otras operaciones

```go
n, err := client.Eval(ctx, script, []string{key}, arg) // solo scripts que devuelven entero
n, err := client.Incr(ctx, "counter")
ttl, found, err := client.TTL(ctx, key) // ttl == redis.NoExpiry: sin expiración
keys, err := client.Scan(ctx, "prefix:*", 100)
n, err := client.HIncrBy(ctx, key, field, 1)
fields, err := client.HGetAll(ctx, key)
found, err := client.Rename(ctx, key, newKey)
```

## Pub/Sub

```go
err := client.Publish(ctx, "events", payload)

// Bloquea hasta que ctx termine o el cliente se cierre; se resuscribe solo.
err = client.Subscribe(ctx, "events", redis.Listener{
    OnMessage:   func(payload string) {},
    OnSubscribe: func() {},
    OnError:     func(err error) {},
})
err = client.PSubscribe(ctx, "events:*", redis.Listener{OnMessage: handle})
```

- `OnSubscribe` y `OnMessage` corren de a uno y en orden. Un handler lento no corta la conexión: hasta 4096 eventos quedan en espera.
- Con la cola llena los mensajes nuevos se descartan y `OnError` recibe `redis.ErrSlowListener`, una vez hasta que la cola se vacíe. Ese aviso puede llegar mientras `OnMessage` sigue ejecutándose.
- Al perderse la conexión se entrega lo encolado antes de resuscribirse. Al cancelar `ctx` o cerrar el cliente se descarta.
- Ningún callback corre después de que `Subscribe` vuelve; si hay un `OnMessage` en curso, `Subscribe` espera a que termine.

## Timeouts y reintentos

- Cada comando tiene un máximo de 3s, o menos si `ctx` vence antes.
- Las escrituras no se reintentan. Las lecturas, hasta 3 veces (ninguna con `max_retries=0`).
- Un comando que con certeza no se ejecutó (no hubo conexión, o el servidor respondió `LOADING`; esto último no aplica a `Eval`) se repite durante los primeros 2s de la caída, sea lectura o escritura. Si la caída dura más, las llamadas fallan de inmediato hasta que el servidor vuelva.
- Si la conexión se corta con el comando en vuelo, una escritura devuelve error y no se repite: no la trates como "no se ejecutó".
- El saludo inicial de cada conexión tiene 1s fijo, que `dial_timeout` no cambia: un servidor que tarda más en responderlo se trata como caído.
- Después de `Close`, toda llamada devuelve `redis.ErrClosed`.
- Cada llamada vuelve al vencer su plazo, incluso con el servidor colgado y la cola de envío llena.
- Cancelar `ctx` devuelve el control de inmediato. Un error por plazo o cancelación deja el resultado desconocido: el comando pudo ejecutarse o ejecutarse después de que la llamada volvió.

## Tests

Requieren un Dragonfly real; sin las variables se omiten. Ver `redis_test.go`.
