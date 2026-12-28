---
title: "PostgreSQL Store"
linkTitle: "postgres"
weight: 3
description: >
  Persistent store backed by PostgreSQL with cross-process watch.
---

```go
import "github.com/zestor-dev/zestor/store/postgres"
```

The `postgres` package provides a PostgreSQL-backed implementation of `store.Store` using [jackc/pgx/v5](https://pkg.go.dev/github.com/jackc/pgx/v5) with connection pooling. Writes go to a KV table and an **outbox**; a trigger sends `NOTIFY` so a background listener can drain the outbox and fan out `Watch` events—so watchers on different application instances can observe the same kinds.

## Features

- **Persistent storage** with ACID transactions
- **Cross-process watch** via `LISTEN` / `NOTIFY` and an outbox (ordered by outbox id)
- **Namespace / tenant id** (`Namespace` option maps to `ns_id`)
- **Version and `updated_at`** maintained on the KV row
- **No-op `Set`**: skipped when serialized bytes are unchanged (no outbox row)

## Quick start

```go
import (
    "log"
    "time"

    "github.com/zestor-dev/zestor/codec"
    "github.com/zestor-dev/zestor/store"
    "github.com/zestor-dev/zestor/store/postgres"
)

type User struct {
    Name  string `json:"name"`
    Email string `json:"email"`
}

func main() {
    s, err := postgres.New[User](ctx, postgres.Options{
        ConnString: "postgresql://user:pass@localhost:5432/mydb?sslmode=disable",
        Codec:      &codec.JSON{},
        Timeout:    10 * time.Second,
    })
    if err != nil {
        log.Fatal(err)
    }
    defer s.Close()

    watchCtx, stopWatching := context.WithCancel(ctx)
    defer stopWatching()

    ch, err := s.Watch(watchCtx, "users", store.WithInitialReplay[User]())
    if err != nil {
        log.Fatal(err)
    }
    defer stopWatching()

    go func() {
        for ev := range ch {
            log.Printf("%s %s\n", ev.EventType, ev.Name)
        }
    }()

    _, _ = s.Set(ctx, "users", "alice", User{Name: "Alice", Email: "alice@example.com"})
}
```

## Configuration

### Options

```go
type Options struct {
    ConnString string        // PostgreSQL URL (required), e.g. postgres://...
    Codec      codec.Codec   // Required
    Namespace  int64         // Optional; default 0 — isolates rows per tenant
    Timeout         time.Duration // Per-operation cap; 0 means 10s, negative means no cap
    OutboxRetention time.Duration // Delete consumed outbox rows older than this; 0 keeps them
}
```

`NewWithStoreOptions` accepts the same `store.StoreOptions` as `gomap` and `sqlite`: per-kind `ValidateFns` and a `CompareFn`. Validators run on `Set`, on every value of a `SetMany` before anything is written, and on the result of a `SetFn`. Without a `CompareFn`, a write is unchanged when its encoding matches the stored bytes. With one, the stored value is decoded and `CompareFn` decides.

### Connection strings

Use any DSN accepted by pgx, for example:

- `postgresql://user:password@host:5432/dbname?sslmode=require`
- `postgresql:///dbname?host=/var/run/postgresql` (Unix socket)

## Database schema

The store creates (if missing):

- **`zestor_kv`**: `(ns_id, kind, key)` primary key, `value BYTEA`, `version`, `updated_at`
- **`zestor_outbox`**: append-only rows with `etype` in `create` / `update` / `delete`
- **`zestor_outbox_pruned`**: the highest deleted outbox `id` per kind, kept by triggers on `zestor_outbox`. A database role that does not own the tables needs `SELECT` on it
- **Trigger** on `zestor_outbox` → `pg_notify('zestor_events_v2', '<ns_id>|<kind>')`. The payload deliberately omits the key. Kinds and keys are limited to 1024 bytes each, which keeps the payload under PostgreSQL's NOTIFY limit and the index entries under its B-tree limit

Exact DDL is applied inside `New`. Once the tables and the notify trigger exist, opening another store does not rebuild them, so it does not lock writers. Set `OutboxRetention` to delete consumed rows older than that age. Rows this store has not read yet are kept. If another process has not read the deleted rows yet, its watches of that kind end with `ErrWatchOverflow` and must be [rebuilt](/docs/concepts/watching/#no-silent-gaps), so choose an age longer than any consumer's lag. You can also delete old rows yourself, with the same result. Use `DELETE`: a gap left by `TRUNCATE` is not detected.

The first store opened after an upgrade can add tables or triggers, which blocks writers for a moment. Processes still running an older version keep working, but do not detect deleted rows.

## Watch

`Watch` supports the same options as other implementations:

- `store.WithInitialReplay[T]()`
- `store.WithEventTypes[T](...)`
- `store.WithBufferSize[T](n)`

{{% alert title="Delivery model" color="info" %}}
Events are delivered after the transaction commits and the listener drains the outbox. Latency is usually low but not synchronous with the `Set` return in the same goroutine. The listener keeps its own connection. After every `LISTEN`, including a reconnect, it reads the outbox for kinds that already have a watcher, so a write made while it was disconnected is not lost. A notification for a kind nobody is watching is ignored. The next `Watch` of that kind jumps the cursor forward, so the new watcher does not receive those writes. An outbox row that cannot be decoded is skipped, and every current watcher of that kind receives a final `ErrDecode` and must re-list. A later watch is not stuck on that row.
{{% /alert %}}

## Codecs

Same as SQLite: pass any `codec.Codec` ([Codecs](/docs/concepts/codec/) — JSON, Protobuf, YAML, etc.).

## Limitations

| Topic | Notes |
|-------|--------|
| Outbox growth | Set `OutboxRetention`, or delete aged rows yourself |
| Write concurrency | Writes to one namespace are serialised (a transaction-level advisory lock, across all processes) so that watchers see every committed write in order. Reads are unaffected; use separate namespaces to scale independent write traffic. A `SetFn` transform runs while that lock is held, so keep it short |
| `Update` | The callback holds the same lock, and `Timeout` covers the whole call, callback included. Each key it uses costs a round trip unless `tx.List` read the kind first |
| `SetFn` | Requires existing key (`ErrKeyNotFound` otherwise), like `sqlite` / `gomap` |
| Validation / compare hooks | `NewWithStoreOptions`, same as `sqlite` and `gomap` |

## Testing

```bash
export POSTGRES_CONN='postgresql://postgres:postgres@localhost:5432/postgres?sslmode=disable'
go test ./...
```

If PostgreSQL is not reachable, tests skip.

## See also

- [SQLite store](sqlite/) — embedded file, in-process watch only
- [Implementations overview](/docs/implementations/)
