---
title: "store package"
linkTitle: "store"
weight: 1
description: >
  API reference for the store package.
---

```go
import "github.com/zestor-dev/zestor/store"
```

The `store` package defines interfaces, types, and options for Zestor stores.

---

## Interfaces

### Reader[T any]

Read-only access to the store.

```go
type Reader[T any] interface {
    Get(ctx context.Context, kind, key string) (val T, ok bool, err error)
    List(ctx context.Context, kind string, filter ...FilterFunc[T]) (map[string]T, error)
    Count(ctx context.Context, kind string) (int, error)
    Keys(ctx context.Context, kind string) ([]string, error)          // unordered
    Values(ctx context.Context, kind string) ([]KeyValue[T], error) // unordered
    GetAll(ctx context.Context) (map[string]map[string]T, error)
}
```

A `List` filter must not call back into the store. `List` may hold a lock or a database connection while filters run, so a nested call can deadlock. On `gomap`, a nested write always does.

### Writer[T any]

Write access to the store.

```go
type Writer[T any] interface {
    Set(ctx context.Context, kind, key string, value T) (SetResult, error)
    SetFn(ctx context.Context, kind, key string, fn func(v T) (T, error)) (changed bool, err error)
    SetMany(ctx context.Context, kind string, values map[string]T) error
    Delete(ctx context.Context, kind, key string) (existed bool, prev T, err error)
}
```

`SetFn` must leave its argument and every value reachable from it unchanged. Copy nested slices, maps, and pointers before editing them. A struct assignment copies a slice header and still shares the backing array. On `gomap`, the callback receives the stored value itself, so an in-place edit mutates the store even when the callback returns an error or validation rejects the result.

If the context has ended by the time the `SetFn` callback returns, nothing is written and `SetFn` returns the context's error.

`SetFn`, `ValidateFunc`, and `CompareFunc` run during a write. They must not call back into the store.

`Set` and `SetMany` reject a kind longer than `MaxKindLen` or a key longer than `MaxKeyLen` with `ErrNameTooLong`. Both limits are 1024 bytes, on every backend. They count bytes, so non-ASCII text reaches them in fewer characters. One long key rejects a whole `SetMany`. Reads, `SetFn`, and `Delete` do not check, so an entry stored by an older version can still be read, updated with `SetFn`, and removed.

### Watcher[T any]

Watch access to the store.

```go
type Watcher[T any] interface {
    Watch(ctx context.Context, kind string, opts ...WatchOption[T]) (<-chan *Event[T], error)
}
```

### ReadWriter[T any]

Combined read and write access.

```go
type ReadWriter[T any] interface {
    Reader[T]
    Writer[T]
}
```

### Store[T any]

Full store interface with all capabilities.

```go
type Store[T any] interface {
    Reader[T]
    Writer[T]
    Watcher[T]
    Close() error
}
```

### Pager[T any]

Optional. Reads one kind, or the whole store, in ascending bytewise key order, a page at a time. `Store` does not include it. `limit` must be positive, and a shorter page is the last one. `after` nil starts at the first key; a non-nil `after` returns keys strictly greater than that key, including when the key is empty.

The pages of one walk are separate calls, so a bulk write can land between them. `List`, `Keys`, and `GetAll` stay the single-call reads.

```go
type Pager[T any] interface {
    ListPage(ctx context.Context, kind string, after *string, limit int) ([]KeyValue[T], error)
    KeysPage(ctx context.Context, kind string, after *string, limit int) ([]string, error)
    GetAllPage(ctx context.Context, after *PageCursor, limit int) ([]KindValue[T], error)
}
```

### Updater[T any]

Optional. Runs several reads and writes, on any keys and kinds, as one step. `Store` does not include it. `gomap`, `sqlite`, and `postgres` implement it. The remote client does not, because `fn` cannot run on the server.

```go
type Updater[T any] interface {
    Update(ctx context.Context, fn func(tx Tx[T]) error) error
}

type Tx[T any] interface {
    Get(kind, key string) (val T, ok bool, err error)
    List(kind string, filter ...FilterFunc[T]) (map[string]T, error)
    Set(kind, key string, value T) (SetResult, error)
    Delete(kind, key string) (existed bool, prev T, err error)
}
```

For example, move a user to another kind:

```go
u, ok := s.(store.Updater[User])
if !ok {
    return errors.New("this store does not support Update")
}
err := u.Update(ctx, func(tx store.Tx[User]) error {
    existed, user, err := tx.Delete("users", "alice")
    if err != nil {
        return err
    }
    if !existed {
        return errors.New("no such user")
    }
    _, err = tx.Set("archive", "alice", user)
    return err
})
```

- If `fn` returns an error or panics, nothing is written and no event is sent. `Update` returns the error as is.
- No other write runs between the reads in `fn` and the commit. Readers see all of the writes or none.
- `tx` sees its own writes. Names, validation, and `CompareFn` work as they do for `Set`, and values must not be modified, as with `SetFn`.
- On `sqlite` and `postgres`, `tx.Set` can replace a stored value that no longer decodes, as `Set` can, unless the store has a `CompareFn`. `tx.Get`, `tx.List`, and `tx.Delete` fail on such a value. `tx.List` keeps failing until the replacement is committed.
- `fn` runs once, while other writers wait. Keep it short, and use only `tx` inside it: calling the store can deadlock.
- Watchers get one event per key that changed overall, after the commit. A key that is created and then deleted, or set back to its old value, sends nothing.
- `tx` is not safe for concurrent use, and fails with `ErrTxDone` after `Update` returns.

For one key, prefer `Set` and `SetFn`. On `sqlite` and `postgres`, each key `fn` uses is read from the database on its own. Calling `tx.List` first replaces those reads with one, but it reads and decodes the whole kind, so it helps only when `fn` uses a large share of the keys. In a benchmark on a kind of 10,000 keys with a local database, listing first made an `Update` of 100 keys slower on both. At 1,000 keys it was faster on `postgres` and still slower on `sqlite`. A slower network to the database favours `tx.List`.

---

## Types

### Event[T any]

Represents a change event.

```go
type Event[T any] struct {
    Kind      string    // The kind (e.g., "users")
    Name      string    // The key (e.g., "alice")
    EventType EventType // create, update, delete, or error
    Object    T         // Value the writer passed in (previous value for delete)
    Err       error     // Set only on the terminal error event
    Replay    bool      // True for the creates of WithInitialReplay
}
```

The event is read-only. Subscribers of the same write share it, so changing `Name`, `EventType`, `Replay`, or `Object` is visible to the others. `gomap` and `sqlite` deliver the writer's value, which aliases the caller's data when `T` contains a slice, map, or pointer. Don't mutate it. `postgres` delivers the value decoded from storage.

### EventType

```go
type EventType string

const (
    EventTypeCreate EventType = "create"
    EventTypeUpdate EventType = "update"
    EventTypeDelete EventType = "delete"
)
```

### KeyValue[T any]

Key-value pair returned by `Values()`.

```go
type KeyValue[T any] struct {
    Key   string
    Value T
}
```

### FilterFunc[T any]

Filter function for `List()`. It must not call back into the store: `List` may hold a lock or a database connection while filters run, so a nested call can deadlock. On `gomap`, a nested write always does.

```go
type FilterFunc[T any] func(key string, val T) bool
```

### StoreOptions[T any]

Configuration options for creating a store.

```go
type StoreOptions[T any] struct {
    CompareFn   CompareFunc[T]
    ValidateFns map[string]ValidateFunc[T]
}
```

### CompareFunc[T any]

Compares two values for equality. Returns `true` if equal. It runs during a write and must not call back into the store.

```go
type CompareFunc[T any] func(prev, new T) bool
```

### ValidateFunc[T any]

Validates a value before write. Returns error to reject. It runs during a write and must not call back into the store.

```go
type ValidateFunc[T any] func(v T) error
```

### WatchCfg[T any]

Configuration for watchers.

```go
type WatchCfg[T any] struct {
    Initial    bool                    // Replay existing data
    EventTypes map[EventType]struct{} // Filter event types
    BufferSize int                     // Live events outstanding before overflow; 0 uses the default
    Coalesce   bool                    // Merge waiting events per key instead of overflowing
}
```

---

## Functions

### DefaultCompareFunc

Default comparison using `reflect.DeepEqual`. Do not use it for protobuf messages; use [`codec.ProtoEqual`](/docs/concepts/codec/#protocol-buffers).

```go
func DefaultCompareFunc[T any](prev, new T) bool
```

---

## Watch Options

### WithInitialReplay

Replay existing data as Create events when subscribing.

```go
func WithInitialReplay[T any]() WatchOption[T]
```

### WithEventTypes

Filter to specific event types, including in the initial replay. Without this option every type is delivered. With no arguments no data event is delivered, only the terminal `EventTypeError`, which is never filtered.

```go
func WithEventTypes[T any](eventTypes ...EventType) WatchOption[T]
```

### WithBufferSize

How many live events may be outstanding before the watch overflows (default: 128). The initial replay does not count. Live events that arrive during replay do count.

```go
func WithBufferSize[T any](size int) WatchOption[T]
```

### WithCoalescing

Merge waiting events per key once more than `BufferSize` of them wait, instead of ending the watch with `ErrWatchOverflow`. The consumer still reaches the state the store holds, but may not see intermediate values. See [Coalescing](../../concepts/watching/#coalescing). Remote watches need a server that supports it too.

```go
func WithCoalescing[T any]() WatchOption[T]
```

---

## Constants

```go
const DefaultWatchBufferSize = 128
```

---

## Errors

Sentinel errors for error checking with `errors.Is()`:

```go
var (
    ErrClosed       = errors.New("store closed")
    ErrKeyNotFound  = errors.New("key not found")
    ErrKindRequired = errors.New("kind required")
    ErrNameTooLong  = errors.New("name too long")
)
```

**Usage:**

```go
_, _, err := s.Get(ctx, "users", "alice")
if errors.Is(err, store.ErrClosed) {
    // Handle closed store
}
```

