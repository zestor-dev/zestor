---
title: "Installation"
linkTitle: "Installation"
weight: 1
description: >
  How to install Zestor in your Go project.
---

## Requirements

- Go 1.26 or later

## Install via Go Modules

Add Zestor to your project:

```bash
go get github.com/zestor-dev/zestor
```

This includes the in-memory store. The other stores and the codecs are separate
modules, so that you only download the dependencies you use. Add the ones you
need:

```bash
go get github.com/zestor-dev/zestor/store/sqlite
go get github.com/zestor-dev/zestor/store/postgres
go get github.com/zestor-dev/zestor/store/raft
go get github.com/zestor-dev/zestor/remote
go get github.com/zestor-dev/zestor/codec
```

### Installing a Specific Version

Name all the modules in one command:

```bash
go get github.com/zestor-dev/zestor@v0.1.1 \
  github.com/zestor-dev/zestor/store/sqlite@v0.1.1
```

If you add them one at a time with a version, `go get` can fail with this error,
even though the module exists:

```
module github.com/zestor-dev/zestor@v0.1.1 found, but does not contain package github.com/zestor-dev/zestor/store/sqlite
```

Go reports this for any project with nested modules when it has already
downloaded the outer one. Use the single command above, or leave out the version.

## Import

Import the packages you need:

```go
import (
    "github.com/zestor-dev/zestor/store"
    "github.com/zestor-dev/zestor/store/gomap"  // In-memory store
)
```

For persistent storage with SQLite:

```go
import (
    "github.com/zestor-dev/zestor/store"
    "github.com/zestor-dev/zestor/store/sqlite"  // SQLite store
    "github.com/zestor-dev/zestor/codec"         // Serialization codecs
)
```

For PostgreSQL (server-backed persistence and cross-process watch):

```go
import (
    "github.com/zestor-dev/zestor/store"
    "github.com/zestor-dev/zestor/store/postgres"
    "github.com/zestor-dev/zestor/codec"
)
```

### Package Overview

| Package | Description |
|---------|-------------|
| `store` | Core interfaces, types, and options |
| `store/gomap` | In-memory implementation |
| `store/sqlite` | SQLite-backed persistent implementation |
| `store/postgres` | PostgreSQL-backed implementation |
| `store/raft` | In-memory implementation replicated over a raft cluster |
| `remote` | Server and client for using a store over the network |
| `codec` | Serialization codecs (JSON, Protobuf, YAML) |

## Verify Installation

Create a simple test file:

```go
package main

import (
    "context"
    "fmt"

    "github.com/zestor-dev/zestor/store"
    "github.com/zestor-dev/zestor/store/gomap"
)

func main() {
    ctx := context.Background()
    s := gomap.NewMemStore[string](store.StoreOptions[string]{})
    defer s.Close()

    s.Set(ctx, "test", "hello", "world")
    val, ok, _ := s.Get(ctx, "test", "hello")

    if ok {
        fmt.Println("Zestor is working:", val)
    }
}
```

Run it:

```bash
go run main.go
# Output: Zestor is working: world
```

You're ready to go! Continue to the [Quick Start](/docs/getting-started/quickstart/) guide.

