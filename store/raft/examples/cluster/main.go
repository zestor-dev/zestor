// Command cluster runs three raft nodes in one process: it writes on the leader,
// reads and watches on a follower, and stops the leader to show another node
// taking over.
//
//	go run ./examples/cluster
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/raft"
)

type Job struct {
	Owner string `json:"owner"`
	Runs  int    `json:"runs"`
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "raft")
	check(err)
	defer os.RemoveAll(dir)

	// Three nodes in one process. Normally each runs on its own machine.
	peers := map[string]string{"a": "127.0.0.1:17961", "b": "127.0.0.1:17962", "c": "127.0.0.1:17963"}
	nodes := map[string]*raft.Store[Job]{}
	for id := range peers {
		s, err := raft.Open(raft.Config{ID: id, Peers: peers, Dir: filepath.Join(dir, id)}, store.StoreOptions[Job]{})
		check(err)
		defer s.Close()
		nodes[id] = s
	}
	for _, s := range nodes {
		check(s.Ready(ctx))
	}

	leaderID := nodes["a"].Leader()
	leader := nodes[leaderID]
	var follower *raft.Store[Job]
	for id, s := range nodes {
		if id != leaderID {
			follower = s
		}
	}

	// Watch on a follower, write on the leader.
	events, err := follower.Watch(ctx, "jobs")
	check(err)
	lead, err := leader.Lead(ctx)
	check(err)
	_, err = leader.Set(lead, "jobs", "backup", Job{Owner: "first"})
	check(err)
	ev := <-events
	fmt.Println("follower saw:", ev.EventType, ev.Name, ev.Object.Owner)

	// Followers refuse writes.
	_, err = follower.Set(ctx, "jobs", "backup", Job{})
	fmt.Println("write on follower refused:", errors.Is(err, raft.ErrNotLeader))

	// Read, change, write in one step, then an up-to-date read on the follower.
	check(leader.Update(lead, func(tx store.Tx[Job]) error {
		j, _, err := tx.Get("jobs", "backup")
		if err != nil {
			return err
		}
		j.Runs++
		_, err = tx.Set("jobs", "backup", j)
		return err
	}))
	check(follower.Sync(ctx))
	j, _, err := follower.Get(ctx, "jobs", "backup")
	check(err)
	fmt.Println("follower reads runs:", j.Runs)

	// Stop the leader: another node takes over with the data.
	start := time.Now()
	check(leader.Close())
	<-lead.Done()
	delete(nodes, leaderID)
	won := make(chan *raft.Store[Job], 2)
	for _, s := range nodes {
		go func() {
			if _, err := s.Lead(ctx); err == nil {
				won <- s
			}
		}()
	}
	next := <-won
	j, _, err = next.Get(ctx, "jobs", "backup")
	check(err)
	fmt.Println("new leader has runs:", j.Runs)
	log.Println("failover took", time.Since(start).Round(100*time.Millisecond))
}
