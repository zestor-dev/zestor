package raft

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/store"
)

// What the documentation promises, each tried where it is hardest to keep.

// calls are all the methods that take a ctx and can wait for something.
func calls(s *Store[V], member string) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"Set":     func(ctx context.Context) error { _, err := s.Set(ctx, "k", "x", V{N: 1}); return err },
		"SetMany": func(ctx context.Context) error { return s.SetMany(ctx, "k", map[string]V{"x": {N: 2}, "y": {N: 2}}) },
		"Delete":  func(ctx context.Context) error { _, _, err := s.Delete(ctx, "k", "x"); return err },
		"SetFn": func(ctx context.Context) error {
			_, err := s.SetFn(ctx, "k", "a", func(v V) (V, error) { v.N++; return v, nil })
			return err
		},
		"Update": func(ctx context.Context) error {
			return s.Update(ctx, func(tx store.Tx[V]) error { _, err := tx.Set("k", "z", V{}); return err })
		},
		"Update of nothing": func(ctx context.Context) error { return s.Update(ctx, func(store.Tx[V]) error { return nil }) },
		"Sync":              s.Sync,
		"Ready":             s.Ready,
		"Lead":              func(ctx context.Context) error { _, err := s.Lead(ctx); return err },
		"AddPeer":           func(ctx context.Context) error { return s.AddPeer(ctx, member, member) },
		"RemovePeer":        func(ctx context.Context) error { return s.RemovePeer(ctx, member) },
	}
}

// Whatever goes wrong, a call returns when its ctx ends.
func TestCallsEndWithTheirContext(t *testing.T) {
	// The leader does not find out for a while, which is when calls wait.
	slow := Config{Heartbeat: 6 * time.Second}
	hang := func(c *simCluster[V], i int, yes bool) { c.disks[i].logs.(*flaky).hang.Store(yes) }
	for name, breakIt := range map[string]func(c *simCluster[V], li int) (victim int, undo func()){
		"healthy": func(_ *simCluster[V], li int) (int, func()) { return li, func() {} },
		"leader without a majority": func(c *simCluster[V], li int) (int, func()) {
			c.net.isolate(raft.ServerAddress(addr(li)))
			return li, func() {}
		},
		"follower alone": func(c *simCluster[V], li int) (int, func()) {
			i := (li + 1) % 3
			c.net.isolate(raft.ServerAddress(addr(i)))
			return i, func() {}
		},
		"leader's disk hangs": func(c *simCluster[V], li int) (int, func()) {
			hang(c, li, true)
			return li, func() { hang(c, li, false) }
		},
		"all disks hang": func(c *simCluster[V], li int) (int, func()) {
			for i := range 3 {
				hang(c, i, true)
			}
			return li, func() {
				for i := range 3 {
					hang(c, i, false)
				}
			}
		},
		"closing while the disk hangs": func(c *simCluster[V], li int) (int, func()) {
			l := c.all()[li]
			hang(c, li, true)
			go func() { _, _ = l.Set(context.Background(), "k", "stuck", V{}) }()
			time.Sleep(50 * time.Millisecond)
			closed := make(chan struct{})
			go func() { _ = l.Close(); close(closed) }()
			time.Sleep(50 * time.Millisecond)
			return li, func() { hang(c, li, false); <-closed }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newSim(t, 3, none(), slow)
			li, l := c.leaderWithin(40 * time.Second)
			if l == nil {
				t.Fatal("no leader")
			}
			if _, err := l.Set(ctxT(t, 20*time.Second), "k", "a", V{}); err != nil {
				t.Fatal(err)
			}
			vi, undo := breakIt(c, li)
			defer undo()
			s := c.all()[vi]
			prompt := func(what string, call func(context.Context) error, end func(context.Context) (context.Context, context.CancelFunc)) {
				ctx, cancel := end(context.Background())
				defer cancel()
				start := time.Now()
				done := make(chan error, 1)
				go func() { done <- call(ctx) }()
				select {
				case err := <-done:
					if d := time.Since(start); d > 600*time.Millisecond {
						t.Errorf("%s returned after %v: %v", what, d, err)
					}
				case <-time.After(3 * time.Second):
					t.Errorf("%s did not return", what)
				}
			}
			deadline := func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 60*time.Millisecond)
			}
			cancelled := func(ctx context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(ctx)
				time.AfterFunc(60*time.Millisecond, cancel)
				return ctx, cancel
			}
			var wg sync.WaitGroup
			for what, call := range calls(s, addr((vi+1)%3)) {
				wg.Go(func() { prompt(what, call, deadline) })
				wg.Go(func() { prompt(what+", cancelled", call, cancelled) })
			}
			wg.Wait()
			prompt("TransferLeadership", s.TransferLeadership, deadline)
		})
	}
}

// A ctx that has ended, or a closed store: nothing starts, and the error says so.
func TestCallsThatCannotStart(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 20*time.Second)
	li, l := c.leader()
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	member := addr((li + 1) % 3)
	all := func(want error, ctx context.Context) {
		m := calls(l, member)
		m["TransferLeadership"] = l.TransferLeadership
		for what, call := range m {
			if err := call(ctx); !errors.Is(err, want) || errors.Is(err, ErrUncertain) {
				t.Errorf("%s: %v, want %v", what, err, want)
			}
		}
	}
	all(context.Canceled, ended)
	if m := c.converge(); len(m) != 1 || len(m["k"]) != 1 || len(l.members()) != 3 || l.leading() == nil {
		t.Errorf("something changed: %v, %v", m, l.members())
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	all(store.ErrClosed, ctx)
}

// The table in "When nodes fail".
func TestNodesDown(t *testing.T) {
	for _, n := range []int{3, 5} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			c := newSim(t, n, none(), Config{})
			ctx := ctxT(t, 30*time.Second)
			for down := 0; ; down++ {
				if down > n/2 {
					break
				}
				_, l := c.leaderWithin(10 * time.Second)
				if l == nil {
					t.Fatalf("no leader with %d of %d down", down, n)
				}
				if _, err := l.Set(ctx, "k", fmt.Sprint(down), V{N: down}); err != nil {
					t.Fatalf("%d of %d down: %v", down, n, err)
				}
				for i, s := range c.all() {
					if s.r.State() == raft.Shutdown {
						continue
					}
					if err := s.Sync(ctx); err != nil {
						t.Fatalf("%d of %d down, node %d: %v", down, n, i, err)
					}
					if m, err := s.List(ctx, "k"); err != nil || len(m) != down+1 {
						t.Errorf("%d of %d down, node %d has %v, %v", down, n, i, m, err)
					}
				}
				_ = l.Close() // the leader, each time
			}
			// One more than it can take.
			time.Sleep(time.Second)
			for i, s := range c.all() {
				if s.r.State() == raft.Shutdown {
					continue
				}
				if m, err := s.List(ctx, "k"); err != nil || len(m) != n/2+1 {
					t.Errorf("node %d cannot be read without a majority: %v, %v", i, m, err)
				}
				if _, err := s.Set(ctx, "k", "no", V{}); !errors.Is(err, ErrNotLeader) {
					t.Errorf("node %d: Set without a majority: %v", i, err)
				}
				if err := s.Sync(ctx); !errors.Is(err, ErrNoLeader) {
					t.Errorf("node %d: Sync without a majority: %v", i, err)
				}
			}
		})
	}
}

// Functions run on the leader only, one at a time, and plain writes do not get
// in between what they read and what they write.
func TestFunctionsRunAlone(t *testing.T) {
	c := newSim(t, 3, none(), Config{Heartbeat: 2 * time.Second})
	ctx := ctxT(t, 40*time.Second)
	li, l := c.leader()
	if _, err := l.Set(ctx, "k", "n", V{}); err != nil {
		t.Fatal(err)
	}
	for i, s := range c.all() {
		if i == li {
			continue
		}
		if err := s.Update(ctx, func(store.Tx[V]) error { t.Error("ran on a follower"); return nil }); !errors.Is(err, ErrNotLeader) {
			t.Errorf("Update: %v", err)
		}
		if _, err := s.SetFn(ctx, "k", "n", func(v V) (V, error) { t.Error("ran on a follower"); return v, nil }); !errors.Is(err, ErrNotLeader) {
			t.Errorf("SetFn: %v", err)
		}
	}
	var running, done atomic.Int64
	enter := func() {
		if running.Add(1) != 1 {
			t.Error("two functions run at once")
		}
		time.Sleep(200 * time.Microsecond)
	}
	var wg sync.WaitGroup
	for w := range 9 {
		wg.Go(func() {
			for i := range 15 {
				var err error
				switch w % 3 {
				case 0:
					_, err = l.SetFn(ctx, "k", "n", func(v V) (V, error) { enter(); defer running.Add(-1); v.N++; return v, nil })
				case 1:
					err = l.Update(ctx, func(tx store.Tx[V]) error {
						enter()
						defer running.Add(-1)
						v, _, err := tx.Get("k", "n")
						before, _, _ := tx.Get("k", "plain")
						time.Sleep(100 * time.Microsecond)
						if now, _, _ := l.Get(ctx, "k", "plain"); now != before {
							t.Error("a plain write got into an Update")
						}
						if err != nil {
							return err
						}
						v.N++
						_, err = tx.Set("k", "n", v)
						return err
					})
				default:
					_, err = l.Set(ctx, "k", "plain", V{N: w*100 + i})
				}
				if err != nil {
					t.Error(err)
				} else if w%3 != 2 {
					done.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if v, _, _ := l.Get(ctx, "k", "n"); int64(v.N) != done.Load() {
		t.Errorf("%d increments, the value is %d", done.Load(), v.N)
	}
}

// ErrNotLeader and ErrTooLarge mean that nothing was written, on any node.
func TestRefusedWritesLeaveNothing(t *testing.T) {
	c := newSim(t, 3, none(), Config{MaxEntry: 2000})
	ctx := ctxT(t, 20*time.Second)
	_, l := c.leader()
	_, f := c.follower()
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	big := V{Name: string(make([]byte, 3000))}
	many := map[string]V{}
	for i := range 100 {
		many[fmt.Sprint(i)] = V{Name: "small enough alone", N: i}
	}
	try := func(s *Store[V], want error) {
		t.Helper()
		_, set := s.Set(ctx, "k", "a", big)
		_, setFn := s.SetFn(ctx, "k", "a", func(V) (V, error) { return big, nil })
		for what, err := range map[string]error{
			"Set": set, "SetFn": setFn, "SetMany": s.SetMany(ctx, "k", many),
			"Update": s.Update(ctx, func(tx store.Tx[V]) error {
				for k, v := range many {
					if _, err := tx.Set("k", k, v); err != nil {
						return err
					}
				}
				return nil
			}),
		} {
			if !errors.Is(err, want) || errors.Is(err, ErrUncertain) {
				t.Errorf("%s: %v, want %v", what, err, want)
			}
		}
	}
	try(l, ErrTooLarge)
	try(f, ErrNotLeader)
	if _, err := l.Set(ctx, "k", "b", V{N: 2}); err != nil {
		t.Fatal(err)
	}
	c.converge()
	for i, s := range c.all() {
		if m, _ := s.List(ctx, "k"); len(m) != 2 || m["a"].N != 1 {
			t.Errorf("node %d: %v", i, m)
		}
	}
}
