package raft_test

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/raft"
)

type Job struct {
	Owner string `json:"owner"`
}

func Example() {
	dir, err := os.MkdirTemp("", "raft")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)

	// The same Peers on every node. This cluster has only one.
	s, err := raft.Open(raft.Config{
		ID:    "a",
		Peers: map[string]string{"a": "127.0.0.1:17946"},
		Dir:   dir,
	}, store.StoreOptions[Job]{})
	if err != nil {
		log.Fatal(err)
	}
	defer s.Close()

	ctx := context.Background()
	lead, err := s.Lead(ctx) // blocks until this node leads
	if err != nil {
		log.Fatal(err)
	}
	if _, err := s.Set(lead, "jobs", "backup", Job{Owner: "a"}); err != nil {
		log.Fatal(err)
	}
	job, _, _ := s.Get(ctx, "jobs", "backup")
	fmt.Println(job.Owner)
	// Output: a
}
