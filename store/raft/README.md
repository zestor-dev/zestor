# store/raft

An in-memory `store.Store[T]` replicated over a small raft cluster, usually 3
or 5 nodes, with no external service. It is built on
[hashicorp/raft](https://github.com/hashicorp/raft) (MPL-2.0).

```sh
go get github.com/zestor-dev/zestor/store/raft
```

The [documentation](https://docs.zestor.dev/docs/implementations/raft/) covers
configuration, leadership, consistency, and what happens when nodes fail.

Processes that are not members use the store through `raft.Dial`, which finds
the leader and follows it. They can hold locks that expire with them, see
`Client.Session`.

[examples/cluster](examples/cluster/main.go) runs three nodes in one process,
and stops the leader:

```sh
go run ./examples/cluster
```

[examples/processes](examples/processes/main.go) runs three processes that
compete to lead, with a watch in each. It kills the leader, restarts it, and
then stops the next leader, which hands over first:

```sh
go run ./examples/processes
```

[examples/server](examples/server/main.go) is a single node that serves the store
over HTTP. Run each in its own terminal:

```sh
PEERS=a=127.0.0.1:17981,b=127.0.0.1:17982,c=127.0.0.1:17983
go run ./examples/server -id a -peers $PEERS -http 127.0.0.1:18081 -dir /tmp/server/a
go run ./examples/server -id b -peers $PEERS -http 127.0.0.1:18082 -dir /tmp/server/b
go run ./examples/server -id c -peers $PEERS -http 127.0.0.1:18083 -dir /tmp/server/c
```

Then use any of them. Values are in base64:

```sh
API=zestor.store.v1.StoreService
call() { curl -sS "http://127.0.0.1:$1" -H 'Content-Type: application/json' -d "$2"; echo; }
curl http://127.0.0.1:18081/status
call 18082/$API/Set '{"kind":"users","key":"alice","value":"'$(printf '{"age":30}' | base64)'"}'
call 18083/$API/Get '{"kind":"users","key":"alice"}'
call 18081/$API/Keys '{"kind":"users"}'
curl -N http://127.0.0.1:18083/watch/users # until interrupted
```

`-peers` names the members the first time only. Later, each node reads them from
its directory.

## Tests

```sh
go test ./...                                        # about five minutes
go test -run 'Chaos|Kill' -chaos 1m -chaosruns 8 .   # longer random faults
go test -run xxx -fuzz FuzzOperations .              # or another Fuzz function
MEASURE=1 go test -v -run Measure .                  # failover and memory
```

`TestChaos` runs clusters of 3 and 5 nodes over a simulated network that
partitions, loses, delays, and repeats calls. It also restarts, removes, and
adds nodes, wipes their disks, and makes disks fail or hang. A linearizability
checker verifies the history, and watchers on every node check their events.
`TestChaosTCP` does the same with files and sockets, with and without TLS,
through proxies that reset, stall, and corrupt connections, and with clients
that write and watch meanwhile. `TestChaosLocks` has clients compete for locks,
and checks that no two hold one at once. `TestKillAndFreeze` uses real processes with SIGKILL, SIGSTOP, and full disks.

`FuzzOperations` compares random programs with gomap, and with a replica that
follows the log. The other fuzz tests feed the decoder, the state machine, and
the listener arbitrary bytes.

Random faults find what the short run misses: run them for longer after a
change here. `gate.go` works around defects of hashicorp/raft v1.8.0; check
whether they are fixed when you update it.
