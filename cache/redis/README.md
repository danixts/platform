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

### Conexión diferida

Con `LazyConnect: true`, `New` no abre conexiones ni hace ping: solo falla si la URL es inválida. La primera operación conecta, y si el servidor está caído o mudo devuelve error como cualquier corte; el cliente se recupera solo. `PingTimeout` no se usa. Una clave incorrecta aparece recién en la primera operación. No funciona con URLs `master_set` (Sentinel): `New` devuelve error.

`Close` también corta las conexiones que todavía se están abriendo.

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

- **Cualquier error de `SetNX`, incluido `ErrClosed`, deja el lock en estado desconocido**: pudo quedar tomado, o tomarse después de que la llamada volvió, hasta que venza su TTL. No sigas como si no existiera ni como si fuera tuyo.
- Usa un token único por intento. `CompareAndDelete` solo borra si la clave todavía guarda ese token, así que no libera el lock de otro dueño.

## Vencimientos

- `Set` con `ttl` 0 guarda sin vencimiento; con `redis.KeepTTL` cambia el valor y conserva el vencimiento que tenía.
- `TTL` devuelve `found == false` si la clave no existe y `redis.NoExpiry` si no vence.

## Otras operaciones

```go
n, err := client.Eval(ctx, script, []string{key}, arg) // solo scripts que devuelven entero
n, err := client.Incr(ctx, "counter")
ttl, found, err := client.TTL(ctx, key) // ttl == redis.NoExpiry: sin expiración
keys, err := client.Scan(ctx, "prefix:*", 100) // todas, sin repetir; 100 es el tamaño sugerido por viaje
n, err := client.HIncrBy(ctx, key, field, 1)
fields, err := client.HGetAll(ctx, key)
found, err := client.Rename(ctx, key, newKey)
```

## Contadores y ventanas

```go
n, err := client.IncrBy(ctx, key, 5)
n, err = client.IncrWithTTL(ctx, key, 1, time.Minute)    // ventana fija
n, err = client.IncrRefreshTTL(ctx, key, 1, time.Minute) // renueva el TTL en cada llamada
n, err = client.SlidingWindowAdd(ctx, key, time.Minute)  // eventos en el último minuto, incluido este
```

- Son atómicos (Lua). `IncrWithTTL` pone el TTL solo si la clave no tiene: también repara un contador que quedó sin vencimiento. `ttl` y `window` deben ser positivos.
- `SlidingWindowAdd` usa la hora del servidor (`TIME` dentro del script, permitido por Dragonfly 2.2.1 y Valkey 9.2), así que los relojes de los pods no influyen. Si cambia el reloj del servidor, la ventana se mueve con él. El miembro es aleatorio: dos eventos en el mismo instante cuentan como dos.
- Cada evento ocupa un miembro del conjunto: la memoria crece con el límite que controles.

## Escrituras compuestas

```go
updated, err := client.SetIfExists(ctx, key, value, redis.KeepTTL)   // SET XX
err = client.SetAndDelete(ctx, key, value, time.Hour, oldA, oldB)     // todo o nada
err = client.SetMany(ctx, map[string]string{"a": "1", "b": "2"}, 0)
err = client.HSetWithTTL(ctx, key, map[string]string{"f": "v"}, time.Hour)
```

- `SetIfExists`, `SetAndDelete` y `SetMany` interpretan `ttl` como `Set`: 0 sin vencimiento, `KeepTTL` conserva el actual.
- Si `key` aparece también entre las claves a borrar, se conserva con el valor nuevo.
- `HSetWithTTL` agrega o pisa campos sin borrar los demás y siempre renueva el TTL, que debe ser positivo. Un mapa vacío es un error.

## Listas

```go
err := client.ListPush(ctx, key, time.Hour, "a", "b")  // al final, renueva el TTL
removed, err := client.ListRemove(ctx, key, "a")       // todas las apariciones
values, err := client.ListPop(ctx, key, 100)           // desde el principio; vacío si no hay
```

- `ListPush` es atómico y exige un TTL positivo; sin valores no hace nada.
- `ListPop` saca los elementos del servidor: si la respuesta se pierde, se pierden.

### Esperar un elemento

```go
value, found, err := client.ListPopWait(ctx, "jobs", 30*time.Second)
```

- El usuario de la caché necesita permiso para `CLIENT ID`.
- Usa `BLPOP` en una conexión propia: no frena a los demás comandos ni tiene el límite de 3s. `found == false` sin error significa que pasó `wait` sin elementos. `wait` debe ser positivo, se redondea hacia arriba a milisegundos y tiene un tope de 24h.
- Si el servidor no responde, vuelve a los `wait` más 500ms (más hasta 1s para soltar la conexión) con un error de plazo.
- Si `ctx` termina o el cliente se cierra, vuelve enseguida. Cuando el servidor ya había entregado el elemento, lo devuelve con `found == true` y sin error, aunque `ctx` haya terminado: revisa `found` antes que `ctx.Err()`.
- Con Valkey se cancela con `CLIENT UNBLOCK`, que da una respuesta definitiva. Dragonfly 2.2.1 no lo tiene y se cierra la conexión.
- **Se puede perder un elemento** si el servidor ya lo sacó y la respuesta no llega: corte de red o caída del servidor o del proceso, plazo vencido con el servidor colgado y, en Dragonfly, una cancelación o un `Close` que coinciden con la llegada del elemento. En Valkey esos dos casos no pierden nada. Un error nunca asegura que la lista quedó intacta. Si no puedes perder trabajo, no uses esto como cola.
- Cada espera ocupa una conexión mientras dura; el máximo es 1024 entre esperas y suscripciones. Las que sobran aguardan turno sin avisar, y una espera que vence así devuelve error de plazo, no `found == false`. Las conexiones usadas quedan abiertas hasta `Close`. Las conexiones de una espera cancelada se descartan.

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

- Cada comando tiene un máximo de 3s, o menos si `ctx` vence antes; `ListPopWait` es la excepción.
- Las escrituras no se reintentan. Las lecturas, hasta 3 veces (ninguna con `max_retries=0`).
- Un comando que con certeza no se ejecutó (no hubo conexión, o el servidor respondió `LOADING`; esto último no aplica a `Eval`) se repite durante los primeros 2s de la caída, sea lectura o escritura. Si la caída dura más, las llamadas fallan de inmediato hasta que el servidor vuelva.
- Si la conexión se corta con el comando en vuelo, una escritura devuelve error y no se repite: no la trates como "no se ejecutó".
- El saludo inicial de cada conexión tiene 1s fijo, que `dial_timeout` no cambia: un servidor que tarda más en responderlo se trata como caído.
- Después de `Close`, toda llamada y toda suscripción devuelve `redis.ErrClosed`.
- Cada llamada vuelve al vencer su plazo, incluso con el servidor colgado y la cola de envío llena.
- Cancelar `ctx` devuelve el control de inmediato. Un error por plazo o cancelación deja el resultado desconocido: el comando pudo ejecutarse o ejecutarse después de que la llamada volvió.

## Tests

Requieren un servidor real; sin las variables se omiten. La del contenedor activa las pruebas que lo pausan y reinician.

```sh
docker run -d --name df-test -p 127.0.0.1:6399:6379 ghcr.io/dragonflydb/dragonfly:v2.2.1 --maxmemory=512mb --proactor_threads=2 --dbnum=16
PLATFORM_REDIS_TEST_URL=redis://127.0.0.1:6399 PLATFORM_REDIS_TEST_CONTAINER=df-test go test ./cache/redis
```

## Decisiones internas

- `AlwaysPipelining` mantiene un lector en cada conexión: el plazo de una llamada no corta el socket compartido y una conexión caída se nota enseguida. También deja el saludo inicial como único intercambio síncrono, y por eso un error de contexto con el plazo propio vigente significa "nunca se envió".
- Cada comando corre en su goroutine porque la librería ignora `ctx` con la cola llena o mientras conecta.
- El saludo ignora el plazo de quien abre la conexión: los demás esperan esa misma conexión.
- La respuesta `LOADING` de un script no prueba que no se ejecutó, y por eso `Eval` no se repite en ese caso.
- Son 4 conexiones fijas: el valor por defecto baja con `GOMAXPROCS`, y 8 rindió peor en las pruebas.
- Cada suscripción usa su propia conexión.
- `ListPopWait` no le pasa `ctx` al `BLPOP`: la librería podría descartar una respuesta ya recibida. Se interrumpe desde afuera y se lee lo que contestó el servidor. Un fallo antes de enviar el `BLPOP` se reintenta como cualquier comando no enviado.
- `Close` espera a que terminen los `ListPopWait` en curso antes de cerrar las conexiones; con el servidor colgado puede tardar 1,5s.
