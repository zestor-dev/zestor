// Command server is one node of a raft cluster that serves the store over HTTP,
// with the API of the remote package. Values are any JSON.
//
// Run each node in its own terminal:
//
//	PEERS=a=127.0.0.1:17981,b=127.0.0.1:17982,c=127.0.0.1:17983
//	go run ./examples/server -id a -peers $PEERS -http 127.0.0.1:18081 -dir /tmp/server/a
//	go run ./examples/server -id b -peers $PEERS -http 127.0.0.1:18082 -dir /tmp/server/b
//	go run ./examples/server -id c -peers $PEERS -http 127.0.0.1:18083 -dir /tmp/server/c
//
// The README has requests to try. There is no TLS and no authentication: do not
// let others reach these ports.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/remote"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/raft"
)

type Value = json.RawMessage

func main() {
	id := flag.String("id", "", "the name of this node in -peers")
	peersList := flag.String("peers", "", "the raft address of every node, as id=host:port,...")
	addr := flag.String("http", "127.0.0.1:18081", "where to serve the HTTP API")
	dir := flag.String("dir", "", "where this node keeps its files")
	flag.Parse()

	if id == nil || len(*id) == 0 {
		log.Fatal("-id: is required")
	}
	if len(*peersList) == 0 {
		log.Fatal("-peers: is required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	peers, err := parsePeers(*peersList)
	if err != nil {
		log.Fatal(err)
	}
	err = run(ctx, *id, *dir, *addr, peers)
	if err != nil {
		log.Fatal(err)
	}
}

func parsePeers(list string) (map[string]string, error) {
	peers := map[string]string{}
	for p := range strings.SplitSeq(list, ",") {
		id, addr, ok := strings.Cut(p, "=")
		if !ok || id == "" || addr == "" {
			return nil, fmt.Errorf("-peers: %q is not id=host:port", p)
		}
		if _, ok := peers[id]; ok {
			return nil, fmt.Errorf("-peers: %q is there twice", id)
		}
		peers[id] = addr
	}
	return peers, nil
}

func run(ctx context.Context, id, dir, addr string, peers map[string]string) error {
	s, err := raft.Open(raft.Config{ID: id, Peers: peers, Dir: dir}, store.StoreOptions[Value]{})
	if err != nil {
		return err
	}
	defer s.Close()

	// The client finds the leader, so that every node takes reads and writes.
	c, err := raft.Dial[Value](raft.ClientConfig{Peers: slices.Collect(maps.Values(peers))})
	if err != nil {
		return err
	}
	defer c.Close()

	srv := &http.Server{Addr: addr, Handler: routes(id, s, c)}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Printf("node %s serves http://%s", id, addr)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	_ = srv.Close()

	// Hand over, so that the others need not notice that this node is gone.
	handover, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.TransferLeadership(handover); err != nil && !errors.Is(err, raft.ErrNotLeader) {
		log.Print("handing over: ", err)
	}
	return nil
}

func routes(id string, s *raft.Store[Value], c *raft.Client[Value]) http.Handler {
	errs := remote.WithErrors(raft.ErrNotLeader, raft.ErrUncertain, raft.ErrTooLarge)
	m := http.NewServeMux()
	path, h := remote.NewHandler(c, &codec.JSON{}, errs)
	m.Handle(path, h)
	// The copy that this node has: what it reads can be out of date, and only the
	// leader takes writes.
	path, h = remote.NewHandler(s, &codec.JSON{}, errs)
	m.Handle("/local"+path, http.StripPrefix("/local", h))

	m.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "leader": s.Leader()})
	})
	// One line of JSON for each event. The watch of the remote API is a binary
	// stream, which curl does not show.
	m.HandleFunc("GET /watch/{kind}", func(w http.ResponseWriter, r *http.Request) {
		events, err := s.Watch(r.Context(), r.PathValue("kind"), store.WithInitialReplay[Value]())
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		out := http.NewResponseController(w)
		_ = out.Flush()
		for ev := range events {
			line := map[string]any{"type": ev.EventType, "key": ev.Name, "value": ev.Object}
			if ev.Err != nil {
				line = map[string]any{"error": ev.Err.Error()}
			}
			if json.NewEncoder(w).Encode(line) != nil || out.Flush() != nil {
				return
			}
		}
	})
	return m
}
