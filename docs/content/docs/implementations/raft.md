---
title: "Raft Store"
linkTitle: "raft"
weight: 5
description: >
  In-memory store replicated over a raft cluster, with leader election.
---

```go
import "github.com/zestor-dev/zestor/store/raft"
```

The `raft` package keeps an in-memory store the same on a few nodes, usually 3 or 5, without a database or any other service. It also elects a leader that your application can use for its own work.

## When to use it

- Several instances of a service share a small amount of state, and you do not want to run a database for it.
- Exactly one instance at a time should do some work, and another should take over when it fails.

Every node holds all the data in memory, and every write is stored on a majority of the nodes. Use [postgres](../postgres/) for large data or many writes.

## Quick Start

Run this on each node, with its own `ID`. `Peers` is the same everywhere:

```go
s, err := raft.Open(raft.Config{
    ID: "a",
    Peers: map[string]string{
        "a": "a.example:7946",
        "b": "b.example:7946",
        "c": "c.example:7946",
    },
    Dir: "/var/lib/myapp/raft",
    TLS: tlsConfig, // see Security
}, store.StoreOptions[Job]{})
if err != nil {
    log.Fatal(err)
}
defer s.Close()

if err := s.Ready(ctx); err != nil { // up to date, and usable
    log.Fatal(err)
}
```

The first start needs every node in `Peers` to be running. After that, a majority is enough.

`Dir` must be on a disk that survives a restart. It is small: a log, snapshots, and the votes of the node.

## Reading and writing

Only the leader accepts writes. Another node returns `ErrNotLeader`, and `Leader` tells which one to ask. A [client](#clients) finds the leader by itself.

| Error | Meaning |
|-------|---------|
| `ErrNotLeader` | Nothing was written. Try the leader. |
| `ErrUncertain` | The write may have been applied, or may still be. Read the value back before trying again. |
| `ErrTooLarge` | Nothing was written. The write exceeds `MaxEntry`, 8 MiB by default. |

A write with a cancelled `ctx` also returns `ErrUncertain` if it was already on its way. `AddPeer` and `RemovePeer` return these two errors as well, and are safe to call again. If `ctx` ends before the change has started, they return only its error, and nothing changed.

Reads and watches are served from memory on every node, and may be slightly behind. Call `Sync` first when that matters. It works on every node, and returns once the node has applied every write acknowledged before the call:

```go
if err := s.Sync(ctx); err != nil {
    return err
}
job, ok, err := s.Get(ctx, "jobs", "backup")
```

`Update` and `SetFn` run your function on the leader only, and one at a time. The other nodes receive the resulting values. If your function returns an error or changes nothing, the leader first confirms with a majority that it still leads, and returns `ErrNotLeader` if it does not: what your function read may be out of date.

## Leading

`Lead` blocks until this node is the leader and has applied every acknowledged write. The context it returns is derived from yours, and also ends when the node stops leading. Run the leader's work with it:

```go
for {
    lead, err := s.Lead(ctx)
    if err != nil {
        return err // ctx ended, or the store was closed
    }
    runScheduler(lead) // returns when lead ends
}
```

A timeout on the context you pass to `Lead` limits the work too, not only the wait.

`TransferLeadership` hands over to another node without waiting for a timeout. Call it before `Close` for a quick restart.

> A process that was suspended, for example by a paused virtual machine, or whose network is slower than `Heartbeat`, can believe for up to a second or so that it still leads. Its writes to the store fail, but what it sends elsewhere does not. If that matters, give the receiver something to compare, such as a counter you increase in the store when you start to lead.

## Clients

A process that is not a member can use the store too. Keep the cluster at 3 or 5 members, and let everything else connect as a client:

```go
c, err := raft.Dial[Job](raft.ClientConfig{
    Peers: []string{"a.example:7946", "b.example:7946", "c.example:7946"},
    TLS:   tlsConfig,
})
if err != nil {
    log.Fatal(err)
}
defer c.Close()

_, err = c.Set(ctx, "jobs", "backup", job)
```

It is a `store.Store`, without `Update` and paging. It needs no disk and no address of its own, and connects to the port that the members use already. A member can use one as well, to write while it does not lead.

- **Every call goes to the leader.** The client finds it, and looks again when it changes. Reads return the latest state.
- **Without a leader, calls wait** until there is one or `ctx` ends. Give them a context with a timeout.
- **A write whose connection breaks returns `ErrUncertain`**, and is not repeated. The client repeats only what certainly had no effect.
- **`SetFn` may run your function more than once.** It runs in your process, and starts over if the value has changed meanwhile.
- **A watch survives a change of the leader.** It then sends what changed in between, deletes included. Several changes of a key may arrive as one: a key deleted and created again arrives as an update, or not at all if `WithEventTypes` leaves updates out. For this, the client fetches the whole kind each time it connects, and keeps a copy of it. It can hold two events more than `WithBufferSize` says.

A node that disappears without closing its connections is noticed after about 5 seconds.

For errors of your validators to reach the client in a form that `errors.Is` recognizes, set `Errors` to the same list in `Config` and `ClientConfig`.

## Locks

A client can hold locks that disappear by themselves when its process does. They belong to a session, and one session is enough for all locks of a process:

```go
ses, err := c.Session(ctx, 10*time.Second)
if err != nil {
    return err
}
defer ses.Close(context.Background())

ok, err := ses.TryLock(ctx, "locks", "backup", job)
if err != nil {
    return err
}
if ok {
    runBackup(ses.Context()) // ends when the session, and so the lock, is lost
}
```

A lock is an ordinary key with a value, so every node and client can `Get`, `List`, and `Watch` it. Until it is unlocked, or its session ends, nobody else can change it: other writes return `ErrLocked`.

- **`TryLock` does not wait.** It returns `false` if another session holds the lock, or if the key exists already. To wait, watch the kind and try again when the key is deleted.
- **Stop when `ses.Context()` ends.** Nobody else gets the locks until at least a quarter of the TTL later. Then start a new session and lock again.
- **If a process dies**, its locks are deleted once the TTL has passed, or up to twice that if the leader changes at the same time. `Close` deletes them at once.
- **A change of the leader keeps all locks**, if the TTL is well above the time it takes. Use 10 seconds or more with the default `Heartbeat`.
- **Locks are cheap to keep.** A session sends one small message every quarter of the TTL, however many locks it has, and the nodes write nothing to disk for it. Many calls of `TryLock` at once share a log entry.

The same works for a list of running instances: each locks a key with its name and address as the value, and the others watch the kind. Use `WithCoalescing` there, as all keys of a session are deleted at once.

Members can use locks through a client of their own cluster.

> As with `Lead`, a process that was suspended can believe for a moment that it still holds its locks. Locks also rely on clocks running at about the same speed, but not on them showing the same time.

## When nodes fail

| Failure | 3 nodes | 5 nodes |
|---------|---------|---------|
| Still works with | 1 down | 2 down |
| Without a majority | Local reads work. Writes and `Sync` fail. | Same |

A leader that fails is usually replaced within 1 to 3 seconds. `Heartbeat`, 1 second by default, sets the pace: a shorter one reacts faster, and mistakes a slow network for a failure sooner.

The nodes need a link of at least 2 Mbit/s between them. On a slower one, a node that has to receive a large write may never catch up.

If the network drops open connections without a sign, as a restarted firewall can, writes or some nodes can stall for a few seconds before new connections are used.

A node that lost its `Dir` comes back by itself: it has no vote until the leader has replaced its old entry, and then receives the data. This needs a majority of nodes that still have theirs. If a majority lost their data, the cluster stops instead of starting again empty, because acknowledged writes may be missing. To start over, stop all nodes and delete every `Dir`.

If the leader fails within moments of replacing a node, before the remaining nodes heard of the replacement, there may be no leader until it is back. Nothing is lost. When you replace nodes by hand, wait a few seconds between them.

A node also stops, and `Err` tells why, when it cannot apply a write that the others applied, for example because it runs an older version that cannot decode the value. Upgrade every node before you write values that the old version cannot read. It also stops if its disk fails while it replaces log entries, and works again after a restart. If it cannot save its vote, for example on a full disk, the process exits with a panic, so have your service manager restart it. In all these cases, nothing acknowledged is lost.

## Security

Anything that can connect to the port can take part in the cluster. Unless the network is private, set `TLS` to a configuration that verifies both sides:

```go
&tls.Config{
    Certificates: []tls.Certificate{cert},
    RootCAs:      pool,
    ClientCAs:    pool,
    ClientAuth:   tls.RequireAndVerifyClientCert,
}
```

This also lets a [client](#clients) act as a member. To prevent that, give the members certificates you can tell apart, and check them:

```go
Allow: func(r raft.Role, cs tls.ConnectionState) error {
    if r == raft.RoleMember && !slices.Contains(cs.PeerCertificates[0].DNSNames, "raft-member") {
        return errors.New("not a member")
    }
    return nil
},
```

A client that is allowed can read and write everything.

## Differences from other stores

- A write is unchanged when its encoding equals the stored one, as with [sqlite](../sqlite/). With a `CompareFn`, the leader decides.
- Validators run on the leader only.
- Values pass through `Codec`, JSON by default. The other nodes hold the decoded value. A value that `Codec` can encode but not decode again, such as a non-nil interface in JSON, is refused.
- A node that was away and receives a snapshot sends its watchers the difference as one batch. Use `WithCoalescing` or a large buffer if they must not overflow.
