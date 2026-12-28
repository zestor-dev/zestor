// Command processes runs three raft nodes as separate processes that compete to
// lead. The leader writes a counter, and every node watches it.
//
// Without -id it starts the three processes and drives them: it kills the
// leader, restarts it, and then stops the next leader properly.
//
//	go run ./examples/processes
//
// To drive them yourself, run each node in its own terminal:
//
//	go run ./examples/processes -id a -dir /tmp/processes
//	go run ./examples/processes -id b -dir /tmp/processes
//	go run ./examples/processes -id c -dir /tmp/processes
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/raft"
)

var peers = map[string]string{
	"a": "127.0.0.1:17971",
	"b": "127.0.0.1:17972",
	"c": "127.0.0.1:17973",
}

type Counter struct {
	Value  int    `json:"value"`
	Writer string `json:"writer"`
}

func main() {
	id := flag.String("id", "", "run this node: a, b, or c")
	dir := flag.String("dir", "", "where the nodes keep their files")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch {
	case *id == "":
		err = drive(ctx)
	case peers[*id] == "" || *dir == "":
		err = fmt.Errorf("-id must be a, b, or c, and -dir must be set")
	default:
		err = node(ctx, *id, *dir)
	}
	if err != nil && ctx.Err() == nil {
		stop()
		log.Fatal(err)
	}
}

// ---- one node ----

func node(ctx context.Context, id, dir string) error {
	s, err := raft.Open(raft.Config{
		ID:    id,
		Peers: peers,
		Dir:   filepath.Join(dir, id),
	}, store.StoreOptions[Counter]{})
	if err != nil {
		return err
	}
	defer s.Close()
	if err := s.Ready(ctx); err != nil {
		return err
	}

	// Every node watches, whether it leads or not.
	events, err := s.Watch(ctx, "counters", store.WithInitialReplay[Counter]())
	if err != nil {
		return err
	}
	fmt.Println("watching")
	go func() {
		for ev := range events {
			if ev.Err != nil {
				fmt.Println("watch ended:", ev.Err)
				return
			}
			fmt.Printf("saw %d written by %s\n", ev.Object.Value, ev.Object.Writer)
		}
	}()

	// Every node competes. Lead blocks in all of them but one.
	for {
		lead, err := s.Lead(ctx)
		if err != nil {
			break // ctx ended, or the store stopped
		}
		fmt.Println("leading")
		count(lead, s, id) // lead ends when this node stops leading, or with ctx
		if ctx.Err() != nil {
			break
		}
		fmt.Println("no longer leading")
	}

	// Hand over, so that the others need not notice that this node is gone.
	// It fails on a node that does not lead, which has nothing to hand over.
	handover, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.TransferLeadership(handover)
	return s.Err()
}

// count is the work that only the leader does. It returns when ctx ends.
func count(ctx context.Context, s *raft.Store[Counter], id string) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		err := s.Update(ctx, func(tx store.Tx[Counter]) error {
			c, _, err := tx.Get("counters", "main")
			if err != nil {
				return err
			}
			_, err = tx.Set("counters", "main", Counter{Value: c.Value + 1, Writer: id})
			return err
		})
		if err != nil {
			fmt.Println("write failed:", err) // the next tick reads the value again
		}
	}
}

// ---- starting and stopping the processes ----

type line struct {
	id, text string
	from     *exec.Cmd
}

type cluster struct {
	ctx    context.Context
	dir    string
	lines  chan line
	exits  sync.WaitGroup
	procs  map[string]*exec.Cmd
	leader string // the last node that said it leads
	ready  map[string]bool
	seen   map[string]int // the last value each node's watch delivered
}

func drive(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "processes")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	c := &cluster{
		ctx: ctx, dir: dir, lines: make(chan line),
		procs: map[string]*exec.Cmd{}, ready: map[string]bool{}, seen: map[string]int{},
	}
	defer func() {
		cancel() // kills the processes that still run
		c.exits.Wait()
	}()

	say("starting a, b, and c")
	for id := range peers {
		if err := c.start(id); err != nil {
			return err
		}
	}
	if err := c.until(func() bool { return c.leader != "" && len(c.ready) == 3 }); err != nil {
		return err
	}
	if err := c.allSeeWrites(); err != nil {
		return err
	}

	first := c.leader
	say("killing the leader, " + first)
	if err := c.stop(first, os.Kill); err != nil {
		return err
	}
	if err := c.until(func() bool { return c.leader != "" }); err != nil {
		return err
	}
	if err := c.allSeeWrites(); err != nil {
		return err
	}

	say("restarting " + first)
	if err := c.start(first); err != nil {
		return err
	}
	if err := c.until(func() bool { return c.ready[first] }); err != nil {
		return err
	}
	if err := c.allSeeWrites(); err != nil {
		return err
	}

	second := c.leader
	say("stopping the leader, " + second + ", which hands over first")
	if err := c.stop(second, os.Interrupt); err != nil {
		return err
	}
	if err := c.until(func() bool { return c.leader != "" }); err != nil {
		return err
	}
	if err := c.allSeeWrites(); err != nil {
		return err
	}
	say("done")
	return nil
}

func say(text string) { fmt.Printf("\n== %s\n", text) }

func (c *cluster) start(id string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	p := exec.CommandContext(c.ctx, self, "-id", id, "-dir", c.dir)
	p.Stderr = os.Stderr
	out, err := p.StdoutPipe()
	if err != nil {
		return err
	}
	if err := p.Start(); err != nil {
		return err
	}
	c.procs[id] = p
	c.exits.Go(func() {
		for sc := bufio.NewScanner(out); sc.Scan(); {
			select {
			case c.lines <- line{id, sc.Text(), p}:
			case <-c.ctx.Done():
			}
		}
		_ = p.Wait() // after the last output was read
	})
	return nil
}

// stop signals a node and forgets what it said. Its remaining output is still
// printed.
func (c *cluster) stop(id string, sig os.Signal) error {
	p := c.procs[id]
	delete(c.procs, id)
	delete(c.ready, id)
	delete(c.seen, id)
	c.leader = ""
	return p.Process.Signal(sig)
}

// allSeeWrites waits until the watches of all running nodes delivered two more
// writes.
func (c *cluster) allSeeWrites() error {
	target := 0
	for _, v := range c.seen {
		target = max(target, v)
	}
	target += 2
	return c.until(func() bool {
		for id := range c.procs {
			if c.seen[id] < target {
				return false
			}
		}
		return true
	})
}

// until prints what the nodes say until done returns true.
func (c *cluster) until(done func() bool) error {
	for !done() {
		select {
		case <-c.ctx.Done():
			return fmt.Errorf("gave up waiting: %w", c.ctx.Err())
		case l := <-c.lines:
			fmt.Printf("%s  %s  %s\n", time.Now().Format("15:04:05.000"), l.id, l.text)
			if c.procs[l.id] != l.from {
				continue // from a process that was stopped
			}
			var value int
			switch {
			case l.text == "watching":
				c.ready[l.id] = true
			case l.text == "leading":
				c.leader = l.id
			default:
				if n, _ := fmt.Sscanf(l.text, "saw %d", &value); n == 1 {
					c.seen[l.id] = value
				}
			}
		}
	}
	return nil
}
