---
title: "SQLite Store"
linkTitle: "sqlite"
weight: 2
description: >
  Persistent store backed by SQLite database.
---

```go
import "github.com/zestor-dev/zestor/store/sqlite"
```

The `sqlite` package provides a persistent SQLite-backed implementation of `store.Store` using [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite) — a pure Go SQLite driver (no CGo required).

## Features

- **Persistent Storage**: Data survives application restarts
- **ACID Transactions**: Full transactional support
- **Single File**: All data in one `.db` file
- **WAL Mode**: Write-Ahead Logging for better concurrency
- **Version Tracking**: Automatic version incrementing
- **No-op Detection**: Byte-level comparison prevents unnecessary updates
- **Pure Go**: No CGo, cross-platform compatible

## Quick Start

```go
import (
    "github.com/zestor-dev/zestor/codec"
    "github.com/zestor-dev/zestor/store/sqlite"
)

type User struct {
    Name  string `json:"name"`
    Email string `json:"email"`
}

func main() {
    s, err := sqlite.New[User](ctx, sqlite.Options{
        DSN:   "file:app.db",
        Codec: &codec.JSON{},
    })
    if err != nil {
        log.Fatal(err)
    }
    defer s.Close()

    // Same API as gomap
    s.Set(ctx, "users", "alice", User{Name: "Alice", Email: "alice@example.com"})
    
    user, ok, _ := s.Get(ctx, "users", "alice")
    if ok {
        fmt.Println(user.Name) // Alice
    }
}
```

## Configuration

### Options

```go
type Options struct {
    DSN         string        // SQLite connection string (required)
    Codec       codec.Codec   // Serialization codec (required)
    BusyTimeout time.Duration // Lock wait timeout, applied to every connection (optional; don't also set busy_timeout in DSN)
    DisableWAL  bool          // Disable WAL mode (optional)
}
```

### Validation and Change Detection

`NewWithStoreOptions` accepts the same `store.StoreOptions` as `gomap`:

```go
s, err := sqlite.NewWithStoreOptions(ctx, sqlite.Options{
    DSN:   "file:app.db",
    Codec: &codec.JSON{},
}, store.StoreOptions[User]{
    ValidateFns: map[string]store.ValidateFunc[User]{
        "users": func(u User) error {
            if u.Email == "" {
                return errors.New("email required")
            }
            return nil
        },
    },
    CompareFn: func(prev, next User) bool { return prev.Email == next.Email },
})
```

Validators run on `Set`, on every value of a `SetMany` before anything is
written (one invalid value rejects the whole batch), and on the result of a
`SetFn` transform.

Without a `CompareFn`, a write is unchanged when its encoding is byte-for-byte
equal to what is stored. With one, the stored value is decoded and `CompareFn`
decides, which costs a decode per write to an existing key.

### Several Keys at Once

The store implements [`store.Updater`](/docs/api/store/). `Update` runs in one
SQLite transaction. Other writers wait until it is done, in this process and in
others that have the file open.

### Several Processes on One File

Every write takes SQLite's write lock before it reads anything. A writer in
another process waits for the lock up to `BusyTimeout`, then fails with a
"database is locked" error and writes nothing. Without a `BusyTimeout` it fails
at once, so set one if more than one process writes. `Watch` reports only the
writes made through the same store.

### DSN Examples

| DSN | Description |
|-----|-------------|
| `file:app.db` | Simple file database (recommended) |
| `file:app.db?mode=rwc` | Read-write-create |
| `:memory:` | In-memory, private to this store (testing) |

An in-memory database exists only inside the connection that opened it, so for
any in-memory DSN (`:memory:`, `file::memory:`, `mode=memory`) the store holds
a single connection and every operation takes turns on it. A `List` filter
must therefore not call back into the store: the connection is still busy
reading the rows being filtered.

Avoid `file::memory:?cache=shared`: every store in the process opened with it
shares one database. SQLite itself
[discourages shared-cache mode](https://www.sqlite.org/sharedcache.html).

### Full Configuration

```go
s, _ := sqlite.New[Config](ctx, sqlite.Options{
    DSN:         "file:config.db",
    Codec:       &codec.JSON{},
    BusyTimeout: 5 * time.Second,  // Wait up to 5s for locks
    DisableWAL:  false,            // Keep WAL enabled (default)
})
```

## Database Schema

The store automatically creates this schema on first use:

```sql
CREATE TABLE zestor_kv (
    kind       TEXT NOT NULL,
    key        TEXT NOT NULL,
    value      BLOB NOT NULL,
    version    INTEGER NOT NULL DEFAULT 1,
    updated_at TEXT NOT NULL,
    PRIMARY KEY(kind, key)
);

CREATE INDEX idx_kv_kind ON zestor_kv(kind);
```

## Codecs

SQLite stores require a codec for serialization. See [Codecs](/docs/concepts/codec/) for details.

```go
// JSON (recommended for most cases)
Codec: &codec.JSON{}

// Protobuf (for performance)
Codec: &codec.Protobuf{}

// YAML (for human-readable storage)
Codec: &codec.YAML{}
```

## Watch & Subscribe

Watch works via in-process pub/sub:

```go
watchCtx, stopWatching := context.WithCancel(ctx)
defer stopWatching()

ch, _ := s.Watch(watchCtx, "users",
    store.WithInitialReplay[User](),
    store.WithEventTypes[User](store.EventTypeCreate),
)
defer stopWatching()

for event := range ch {
    fmt.Printf("New user: %s\n", event.Object.Name)
}
```

{{% alert title="Note" color="info" %}}
Watch events are only delivered within the same process. Changes made by other processes or direct SQL won't trigger events.
{{% /alert %}}

## WAL Mode

Write-Ahead Logging is enabled by default:

- Readers don't block writers
- Writers don't block readers  
- Better concurrent performance
- Slightly more disk space (`.db-wal`, `.db-shm` files)

Disable only if you have specific requirements:

```go
DisableWAL: true  // Not recommended
```

## Version Tracking

Each record has an auto-incrementing version:

```go
// First write: version = 1
s.Set(ctx, "config", "app", Config{Debug: false})

// Update: version = 2
s.Set(ctx, "config", "app", Config{Debug: true})

// No-op (same bytes): version stays 2
s.Set(ctx, "config", "app", Config{Debug: true})
```

## Performance Characteristics

| Operation | Notes |
|-----------|-------|
| Get | Fast (indexed lookup) |
| Set | Good (single row upsert) |
| List | Good (indexed by kind) |
| SetMany | Batched in transaction |
| Watch | In-memory pub/sub |

### Optimizing Performance

1. **Keep WAL enabled**: Default setting
2. **Set busy timeout**: Prevents lock errors
3. **Batch writes**: Use `SetMany` for bulk operations, or `Update` when they span kinds or include deletes

## Limitations

| Limitation | Impact |
|------------|--------|
| Single writer | Only one write at a time (WAL helps) |
| In-process watch | No cross-process notifications |
| File-based | Can't share across network easily |

## Use Cases

**Good for:**
- Desktop applications
- CLI tools  
- Development/testing with persistence
- Configuration storage
- Single-user applications
- Embedded systems
- Local caching with durability

**Not ideal for:**
- High-write workloads
- Multi-process shared access needing watch
- Distributed systems
- Web applications with many concurrent users

## Troubleshooting

### Database Locked

Increase busy timeout:

```go
BusyTimeout: 10 * time.Second
```

### Slow Writes

Ensure WAL is enabled and batch operations:

```go
// Instead of multiple Sets
s.SetMany(ctx, "items", map[string]Item{
    "a": itemA,
    "b": itemB,
    "c": itemC,
})
```

### Watch Not Receiving Events

Events are in-process only. If another process modifies the database, you won't see events.

## Complete Example

```go
package main

import (
    "fmt"
    "log"
    "time"

    "github.com/zestor-dev/zestor/codec"
    "github.com/zestor-dev/zestor/store"
    "github.com/zestor-dev/zestor/store/sqlite"
)

type Note struct {
    Title   string    `json:"title"`
    Content string    `json:"content"`
    Updated time.Time `json:"updated"`
}

func main() {
    s, err := sqlite.New[Note](ctx, sqlite.Options{
        DSN:         "file:notes.db",
        Codec:       &codec.JSON{},
        BusyTimeout: 5 * time.Second,
    })
    if err != nil {
        log.Fatal(err)
    }
    defer s.Close()

    // Watch for changes
    watchCtx, stopWatching := context.WithCancel(ctx)
    defer stopWatching()

    ch, _ := s.Watch(watchCtx, "notes", store.WithInitialReplay[Note]())
    defer stopWatching()

    go func() {
        for ev := range ch {
            fmt.Printf("[%s] %s\n", ev.EventType, ev.Object.Title)
        }
    }()

    // Create notes
    s.Set(ctx, "notes", "note-1", Note{
        Title:   "Meeting Notes",
        Content: "Discussed Q4 planning...",
        Updated: time.Now(),
    })

    s.Set(ctx, "notes", "note-2", Note{
        Title:   "Ideas",
        Content: "New feature brainstorm...",
        Updated: time.Now(),
    })

    // List all notes
    notes, _ := s.List(ctx, "notes")
    fmt.Printf("\nTotal notes: %d\n", len(notes))

    // Data persists! Restart the app and notes are still there.
    time.Sleep(100 * time.Millisecond)
}
```


