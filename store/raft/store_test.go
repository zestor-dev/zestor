package raft

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/storetest"
)

func none() store.StoreOptions[V] { return store.StoreOptions[V]{} }

func TestConformance(t *testing.T) {
	for _, n := range []int{1, 3} {
		t.Run(fmt.Sprintf("nodes=%d", n), func(t *testing.T) {
			t.Parallel()
			mk := func(t *testing.T, o store.StoreOptions[V]) store.Store[V] {
				_, s := newSim(t, n, o, Config{}).leader()
				return s
			}
			cfg := storetest.Config{
				New:            func(t *testing.T) store.Store[V] { return mk(t, none()) },
				NewWithOptions: func(t *testing.T, o store.StoreOptions[V]) store.Store[V] { return mk(t, o) },
				SettleDelay:    150 * time.Millisecond,
			}
			storetest.Run(t, cfg)
			t.Run("Coalescing", func(t *testing.T) { storetest.RunCoalescing(t, cfg) })
		})
	}
}

func TestFollowerRefusesWrites(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := context.Background()
	li, l := c.leader()
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	c.converge()
	_, f := c.follower()
	called := false
	_, e1 := f.Set(ctx, "k", "a", V{})
	_, _, e2 := f.Delete(ctx, "k", "a")
	_, e3 := f.SetFn(ctx, "k", "a", func(v V) (V, error) { called = true; return v, nil })
	e4 := f.SetMany(ctx, "k", map[string]V{"a": {}})
	e5 := f.Update(ctx, func(store.Tx[V]) error { called = true; return nil })
	e6 := f.TransferLeadership(ctx)
	for i, err := range []error{e1, e2, e3, e4, e5, e6} {
		if !errors.Is(err, ErrNotLeader) || !strings.Contains(err.Error(), addr(li)) {
			t.Errorf("%d: %v", i+1, err)
		}
	}
	if err := f.RemovePeer(ctx, "n0"); !errors.Is(err, ErrNotLeader) {
		t.Errorf("RemovePeer: %v", err)
	}
	if err := f.AddPeer(ctx, "n0", "n0"); !errors.Is(err, ErrNotLeader) {
		t.Errorf("AddPeer: %v", err)
	}
	if called {
		t.Error("a follower ran the caller's function")
	}
	if v, ok, err := f.Get(ctx, "k", "a"); v.N != 1 || !ok || err != nil {
		t.Errorf("Get on a follower = %v %v %v", v, ok, err)
	}
	if f.Leader() != addr(li) || l.Leader() != addr(li) {
		t.Errorf("Leader = %q, %q", f.Leader(), l.Leader())
	}
}

// Every node reports the same events in the same order.
func TestEveryNodeSendsTheSameEvents(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 30*time.Second)
	_, l := c.leader()
	const total = 600
	var chans []<-chan *store.Event[V]
	for _, s := range c.all() {
		ch, err := s.Watch(ctx, "k", store.WithBufferSize[V](100000))
		if err != nil {
			t.Fatal(err)
		}
		chans = append(chans, ch)
	}
	var wg sync.WaitGroup
	for w := range 6 {
		wg.Go(func() {
			for i := range total / 6 {
				k := fmt.Sprint(i % 7)
				switch (i + w) % 5 {
				case 0:
					_, _, _ = l.Delete(ctx, "k", k)
				case 1:
					_ = l.SetMany(ctx, "k", map[string]V{k: {N: i}, "z" + k: {N: w}})
				case 2:
					_, _ = l.SetFn(ctx, "k", k, func(v V) (V, error) { v.N++; return v, nil })
				default:
					_, _ = l.Set(ctx, "k", k, V{Name: fmt.Sprint(w), N: i})
				}
			}
		})
	}
	wg.Wait()
	if _, err := l.Set(ctx, "k", "end", V{}); err != nil {
		t.Fatal(err)
	}
	var seqs [][]string
	for _, ch := range chans {
		var seq []string
		for ev := range ch {
			if ev.EventType == store.EventTypeError {
				t.Fatal(ev.Err)
			}
			seq = append(seq, fmt.Sprint(ev.EventType, ev.Name, ev.Object))
			if ev.Name == "end" {
				break
			}
		}
		seqs = append(seqs, seq)
	}
	if len(seqs[0]) < total/2 || !slices.Equal(seqs[0], seqs[1]) || !slices.Equal(seqs[0], seqs[2]) {
		t.Fatalf("sequences differ: %d %d %d events", len(seqs[0]), len(seqs[1]), len(seqs[2]))
	}
}

// A follower that missed more than the log keeps is sent a snapshot. Its
// watch must end in the leader's state, deletes and emptied kinds included.
func TestSnapshotCatchUp(t *testing.T) {
	c := newSim(t, 3, none(), Config{SnapshotThreshold: 1 << 40, TrailingLogs: 1})
	ctx := ctxT(t, 30*time.Second)
	_, l := c.leader()
	for i := range 50 {
		for _, k := range []string{"k", "gone"} {
			if _, err := l.Set(ctx, k, fmt.Sprint(i), V{N: i}); err != nil {
				t.Fatal(err)
			}
		}
	}
	c.converge()
	fi, f := c.follower()
	ch, _ := f.Watch(ctx, "k", store.WithInitialReplay[V](), store.WithBufferSize[V](1000))
	c.net.isolate(raft.ServerAddress(addr(fi)))
	for i := range 50 {
		_, _, _ = l.Delete(ctx, "gone", fmt.Sprint(i))
		if i%2 == 0 {
			_, _, _ = l.Delete(ctx, "k", fmt.Sprint(i))
		} else if i%3 == 0 {
			_, _ = l.Set(ctx, "k", fmt.Sprint(i), V{N: -i})
		}
	}
	if err := l.r.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Set(ctx, "k", "end", V{}); err != nil {
		t.Fatal(err)
	}
	c.net.heal()
	got := map[string]V{}
	for ev := range ch {
		switch ev.EventType {
		case store.EventTypeError:
			t.Fatal(ev.Err)
		case store.EventTypeDelete:
			delete(got, ev.Name)
		default:
			got[ev.Name] = ev.Object
		}
		if ev.Name == "end" {
			break
		}
	}
	c.converge()
	want, _ := l.List(ctx, "k")
	if !maps.Equal(got, want) {
		t.Fatalf("mirror %v\nwant %v", got, want)
	}
	if n, _ := f.Count(ctx, "gone"); n != 0 {
		t.Errorf("%d entries of an emptied kind are left", n)
	}
	if f.r.Stats()["last_snapshot_index"] == "0" {
		t.Error("the follower caught up without a snapshot: nothing was tested")
	}
}

func TestRestart(t *testing.T) {
	for _, snap := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%v", snap), func(t *testing.T) {
			c := newSim(t, 3, none(), Config{TrailingLogs: 1})
			ctx := ctxT(t, 30*time.Second)
			_, l := c.leader()
			for i := range 100 {
				if _, err := l.Set(ctx, "k", fmt.Sprint(i%10), V{N: i}); err != nil {
					t.Fatal(err)
				}
			}
			want := fmt.Sprint(c.converge())
			if snap {
				for _, s := range c.all() {
					if err := s.r.Snapshot().Error(); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, s := range c.all() {
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			for i := range 3 {
				c.start(i)
			}
			for _, s := range c.all() {
				if err := s.Ready(ctx); err != nil {
					t.Fatal(err)
				}
				if got := fmt.Sprint(s.state()); got != want {
					t.Errorf("after Ready: %s\nwant %s", got, want)
				}
			}
			for {
				_, l = c.leader()
				changed, err := l.SetFn(ctx, "k", "0", func(v V) (V, error) { v.N++; return v, nil })
				if errors.Is(err, ErrNotLeader) && ctx.Err() == nil {
					continue // a loaded machine: leadership moved in between
				}
				if err != nil || !changed {
					t.Fatal(changed, err)
				}
				break
			}
		})
	}
}

func TestLosingTheMajority(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := context.Background()
	li, l := c.leader()
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	lctx, err := l.Lead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c.net.isolate(raft.ServerAddress(addr(li)))
	_, err = l.Set(ctx, "k", "a", V{N: 2}) // no ctx deadline: must still return
	if !errors.Is(err, ErrUncertain) {
		t.Fatalf("write without a majority: %v", err)
	}
	select {
	case <-lctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("still leads without a majority")
	}
	if _, err := l.Set(ctx, "k", "a", V{N: 3}); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("later write: %v", err)
	}
	if v, _, _ := l.Get(ctx, "k", "a"); v.N != 1 {
		t.Fatalf("an uncommitted write is visible: %v", v)
	}
	if err := l.Sync(ctx); !errors.Is(err, ErrNoLeader) {
		t.Fatalf("Sync: %v", err)
	}
	c.net.heal()
	c.converge()
}

// The context from Lead ends with the one passed in, or with the leadership.
func TestLeadContext(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	_, l := c.leader()
	bg := ctxT(t, 20*time.Second)
	type key struct{}
	ctx, cancel := context.WithCancel(context.WithValue(bg, key{}, "v"))
	mine, err := l.Lead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	other, err := l.Lead(bg)
	if err != nil {
		t.Fatal(err)
	}
	if mine.Value(key{}) != "v" {
		t.Error("the values of ctx are missing")
	}
	if _, err := l.Set(mine, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}

	cancel()
	if mine.Err() == nil {
		t.Error("ctx ended, and the context from Lead did not")
	}
	if other.Err() != nil {
		t.Error("ending one caller's ctx ended another's")
	}
	if _, err := l.Lead(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Lead on the leader with an ended ctx: %v", err)
	}
	for range 100 { // polling does not pile up
		if again, err := l.Lead(bg); err != nil || again != other {
			t.Fatal("another context for the same ctx: ", err)
		}
	}
	brief, end := context.WithCancel(bg)
	odd := struct { // cannot be the key of a map
		context.Context
		_ []int
	}{Context: brief}
	if own, err := l.Lead(odd); err != nil || own.Err() != nil {
		t.Fatal(err)
	}
	end()
	given := func() int {
		l.mu.Lock()
		defer l.mu.Unlock()
		return len(l.lead.given)
	}
	for end := time.Now().Add(5 * time.Second); given() != 1; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d contexts kept, want 1", given())
		}
	}

	if err := l.TransferLeadership(bg); err != nil {
		t.Fatal(err)
	}
	if other.Err() == nil {
		t.Error("leadership ended, and the context from Lead did not")
	}
	if bg.Err() != nil {
		t.Error("the caller's own ctx ended")
	}
}

func TestCancelledWrite(t *testing.T) {
	c := newSim(t, 3, none(), Config{Heartbeat: time.Second})
	li, l := c.leader()
	bg := context.Background()
	_, _ = l.Set(bg, "k", "a", V{N: 1})
	c.net.isolate(raft.ServerAddress(addr(li)))
	ctx, cancel := context.WithTimeout(bg, 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := l.SetFn(ctx, "k", "a", func(v V) (V, error) { v.N = 100; return v, nil })
	if !errors.Is(err, ErrUncertain) || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 300*time.Millisecond {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
	c.net.heal() // before the leader gives up: the abandoned entry commits
	// The next Update must wait for it and read its result.
	if _, err := l.SetFn(bg, "k", "a", func(v V) (V, error) { v.N++; return v, nil }); err != nil {
		t.Skip("leadership was lost, nothing to check: ", err)
	}
	if v, _, _ := l.Get(bg, "k", "a"); v.N != 101 {
		t.Fatalf("got %d, want 101", v.N)
	}
}

func TestTransferLeadership(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 20*time.Second)
	for range 10 {
		li, l := c.leader()
		lctx, err := l.Lead(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := l.TransferLeadership(ctx); err != nil {
			t.Fatal(err)
		}
		if lctx.Err() == nil {
			t.Fatal("still leading after the transfer")
		}
		i, n := c.leader()
		if i == li {
			t.Fatal("leadership did not move")
		}
		if _, err := n.Set(ctx, "k", "a", V{N: i}); err != nil {
			t.Fatal(err)
		}
	}
	// Nobody to hand over to: the leader has to resume.
	c1 := newSim(t, 1, none(), Config{})
	_, l := c1.leader()
	if err := l.TransferLeadership(ctx); err == nil {
		t.Fatal("transfer in a cluster of one succeeded")
	}
	if _, err := l.Lead(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Set(ctx, "k", "a", V{}); err != nil {
		t.Fatal(err)
	}
}

// holdTransfer keeps the next hand-over from reaching its target until release,
// which decides whether it does.
func (c *simCluster[T]) holdTransfer() (started chan struct{}, release chan error) {
	started, release = make(chan struct{}, 1), make(chan error, 1)
	c.net.set(func() {
		c.net.onTransfer = func() error {
			c.net.set(func() { c.net.onTransfer = nil })
			started <- struct{}{}
			return <-release
		}
	})
	return started, release
}

// The caller stops waiting for a hand-over. Whether it succeeds later or not,
// Lead ended before, one node leads after, and the store takes writes.
func TestTransferCancelled(t *testing.T) {
	for name, outcome := range map[string]error{"succeeds later": nil, "fails later": errNet} {
		t.Run(name, func(t *testing.T) {
			c := newSim(t, 3, none(), Config{})
			ctx := ctxT(t, 30*time.Second)
			for round := range 5 {
				_, l := c.leader()
				lctx, err := l.Lead(ctx)
				if err != nil {
					t.Fatal(err)
				}
				started, release := c.holdTransfer()
				tctx, cancel := context.WithCancel(ctx)
				res := make(chan error, 1)
				go func() { res <- l.TransferLeadership(tctx) }()
				select {
				case <-started:
				case err := <-res:
					t.Fatalf("the transfer ended before it was sent: %v", err)
				}
				if lctx.Err() == nil {
					t.Fatal("still leading while handing over")
				}
				cancel()
				select {
				case err := <-res:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("TransferLeadership = %v, want context.Canceled", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("TransferLeadership does not return when its context ends")
				}
				release <- outcome

				for {
					_, n := c.leader()
					_, err := n.Set(ctx, "k", "a", V{N: round})
					if err == nil {
						break
					}
					if !errors.Is(err, ErrNotLeader) && !errors.Is(err, ErrUncertain) {
						t.Fatal(err)
					}
				}
				c.converge()
				leading := 0
				for _, s := range c.all() {
					if s.leading() != nil {
						leading++
					}
				}
				if leading > 1 {
					t.Fatalf("%d nodes lead", leading)
				}
			}
		})
	}
}

// Close, while a hand-over hangs, does not wait for it for long, and neither
// does the caller of TransferLeadership.
func TestCloseDuringTransfer(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 30*time.Second)
	i, l := c.leader()
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	started, release := c.holdTransfer()
	defer func() { release <- errNet }()
	res := make(chan error, 1)
	go func() { res <- l.TransferLeadership(context.Background()) }()
	<-started
	start := time.Now()
	closed := make(chan error, 1)
	go func() { closed <- l.Close() }()
	for range 2 {
		select {
		case err := <-res:
			if err == nil {
				t.Error("a transfer that never happened succeeded")
			}
			res = nil
		case err := <-closed:
			if err != nil {
				t.Error(err)
			}
			closed = nil
		case <-time.After(5 * time.Second):
			t.Fatal("Close or TransferLeadership hangs")
		}
	}
	t.Logf("both returned after %v", time.Since(start))
	n, s := c.leader()
	if n == i {
		t.Fatal("a closed node leads")
	}
	if _, err := s.Set(ctx, "k", "b", V{N: 2}); err != nil {
		t.Fatal(err)
	}
	c.start(i)
	c.converge()
}

func TestUpdateFromAnOldTermIsRefused(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	_, l := c.leader()
	ctx := context.Background()
	_, _ = l.Set(ctx, "k", "a", V{N: 1})
	raw := []byte(`{"name":"","n":9}`)
	res := l.logged(command{Term: l.leading().term - 1, Ops: []op{{Kind: "k", Key: "a", Raw: raw}}}.encode())
	if !errors.Is(res.err, ErrNotLeader) {
		t.Fatal(res.err)
	}
	c.converge()
	for _, s := range c.all() {
		if v, _, _ := s.Get(ctx, "k", "a"); v.N != 1 {
			t.Fatalf("applied: %v", v)
		}
	}
}

// ---- mixed versions

type v1 struct {
	N int `json:"n"`
}
type v2 struct {
	N   int    `json:"n"`
	New string `json:"new,omitempty"`
}

// A node running an older T must keep what it does not understand: its own
// snapshot is what it starts from once upgraded, or sends to others.
func TestOlderNodeKeepsUnknownFields(t *testing.T) {
	cfg := Config{Codec: &codec.JSON{}, TrailingLogs: 1}
	d := newDisk(t)
	ctx := ctxT(t, 10*time.Second)
	n := newSimNet()
	cfg.ID, cfg.Peers, cfg.Heartbeat = "a", map[string]string{"a": "a"}, 50*time.Millisecond
	tr := n.join("a", "x")
	old, err := open(cfg, store.StoreOptions[v1]{}, d.logs, d.stab, d.snaps, tr, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Lead(ctx); err != nil {
		t.Fatal(err)
	}
	ch, _ := old.Watch(ctx, "k")
	for _, s := range []string{`{"n":1,"new":"x"}`, `{"n":1,"new":"y"}`} { // differ only in the new field
		if r := old.logged(command{Ops: []op{{Kind: "k", Key: "a", Raw: []byte(s)}}}.encode()); r.err != nil {
			t.Fatal(r.err)
		}
		<-ch
	}
	if err := old.r.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	old.Close()
	tr = n.join("a", "x")
	up, err := open(cfg, store.StoreOptions[v2]{}, d.logs, d.stab, d.snaps, tr, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	if err := up.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := up.Get(ctx, "k", "a"); v.New != "y" {
		t.Fatalf("lost by the older node: %+v", v)
	}
}

// A node that cannot apply an entry must stop rather than skip it.
func TestNodeThatCannotApplyStops(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 10*time.Second)
	_, l := c.leader()
	ch, _ := l.Watch(ctx, "k")
	r := l.logged(command{Ops: []op{{Kind: "k", Key: "a", Raw: []byte("{")}}}.encode())
	if r.err == nil || l.Err() == nil {
		t.Fatal("applied garbage")
	}
	if ev := <-ch; ev != nil && ev.EventType != store.EventTypeError {
		t.Fatalf("event %+v", ev)
	}
	if _, err := l.Set(ctx, "k", "b", V{}); err == nil {
		t.Fatal("a stopped node accepted a write")
	}
	if _, err := l.Lead(ctx); err == nil {
		t.Fatal("a stopped node can lead")
	}
	if _, _, err := l.Get(ctx, "k", "a"); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("Get: %v", err)
	}
}

// JSON encodes what an interface holds, and cannot decode it. Such a value must
// not get into the log: it would stop every node, and again at every start.
func TestValueThatDoesNotDecode(t *testing.T) {
	type S struct{ S fmt.Stringer }
	bad, good := S{time.Second}, S{}
	ctx := ctxT(t, 10*time.Second)
	for _, compare := range []store.CompareFunc[S]{nil, func(a, b S) bool { return a == b }} {
		c := newSim(t, 3, store.StoreOptions[S]{CompareFn: compare}, Config{})
		_, l := c.leader()
		if _, err := l.Set(ctx, "k", "a", good); err != nil {
			t.Fatal(err)
		}
		_, set := l.Set(ctx, "k", "a", bad)
		_, setFn := l.SetFn(ctx, "k", "a", func(S) (S, error) { return bad, nil })
		for name, err := range map[string]error{
			"Set": set, "SetFn": setFn,
			"SetMany": l.SetMany(ctx, "k", map[string]S{"a": good, "b": bad}),
			"Update": l.Update(ctx, func(tx store.Tx[S]) error {
				_, err := tx.Set("k", "b", bad)
				return err
			}),
		} {
			if err == nil || errors.Is(err, ErrUncertain) || errors.Is(err, ErrNotLeader) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, err := l.Set(ctx, "k", "c", good); err != nil {
			t.Fatalf("the next write: %v", err)
		}
		c.converge()
		for _, s := range c.all() {
			if m, err := s.List(ctx, "k"); err != nil || len(m) != 2 || s.Err() != nil {
				t.Errorf("%v, %v, %v", m, err, s.Err())
			}
		}
	}
}

// What a CompareFn calls a change is one for the watchers of every node, even if
// the encoding is the same.
func TestCompareFnDecides(t *testing.T) {
	c := newSim(t, 3, store.StoreOptions[V]{CompareFn: func(V, V) bool { return false }}, Config{})
	ctx := ctxT(t, 10*time.Second)
	_, l := c.leader()
	v := V{N: 1}
	if _, err := l.Set(ctx, "k", "a", v); err != nil {
		t.Fatal(err)
	}
	c.converge()
	var chs []<-chan *store.Event[V]
	for _, s := range c.all() {
		ch, err := s.Watch(ctx, "k")
		if err != nil {
			t.Fatal(err)
		}
		chs = append(chs, ch)
	}
	if res, err := l.Set(ctx, "k", "a", v); err != nil || res != store.SetUpdated {
		t.Fatalf("Set = %v, %v", res, err)
	}
	if ok, err := l.SetFn(ctx, "k", "a", func(v V) (V, error) { return v, nil }); err != nil || !ok {
		t.Fatalf("SetFn = %v, %v", ok, err)
	}
	if err := l.SetMany(ctx, "k", map[string]V{"a": v, "b": v}); err != nil {
		t.Fatal(err)
	}
	for i, ch := range chs {
		for _, want := range []string{"update a", "update a", "update a", "create b"} {
			select {
			case ev := <-ch:
				if ev == nil {
					t.Fatalf("node %d: the watch ended", i)
				}
				if got := fmt.Sprint(ev.EventType, " ", ev.Name); got != want {
					t.Errorf("node %d: %s, want %s", i, got, want)
				}
			case <-time.After(2 * time.Second):
				t.Errorf("node %d: no event, want %s", i, want)
			}
		}
	}
}

// Only the leader runs validators, and the codec.
func TestFollowerDoesNotValidate(t *testing.T) {
	invalid := errors.New("invalid")
	c := newSim(t, 3, store.StoreOptions[V]{ValidateFns: map[string]store.ValidateFunc[V]{"k": func(V) error { return invalid }}}, Config{})
	ctx := ctxT(t, 10*time.Second)
	_, l := c.leader()
	_, f := c.follower()
	for s, want := range map[*Store[V]]error{l: invalid, f: ErrNotLeader} {
		if _, err := s.Set(ctx, "k", "a", V{}); !errors.Is(err, want) {
			t.Errorf("Set: %v, want %v", err, want)
		}
		if err := s.SetMany(ctx, "k", map[string]V{"a": {}}); !errors.Is(err, want) {
			t.Errorf("SetMany: %v, want %v", err, want)
		}
	}
	_ = f.Close()
	if _, err := f.Set(ctx, "k", "a", V{}); !errors.Is(err, store.ErrClosed) {
		t.Errorf("Set after Close: %v", err)
	}
}

// slowly takes its time to decode, as for a very large value.
type slowly struct {
	codec.JSON
	on atomic.Bool
}

func (c *slowly) Unmarshal(b []byte, v any) error {
	if c.on.Load() && bytes.Contains(b, []byte("large")) {
		time.Sleep(time.Second)
	}
	return c.JSON.Unmarshal(b, v)
}

// While a node decodes a large value, or the many of a snapshot, other calls go
// on.
func TestDecodingBlocksNobody(t *testing.T) {
	slow := &slowly{}
	c := newSim(t, 3, none(), Config{Codec: slow, Heartbeat: 2 * time.Second})
	ctx := ctxT(t, 20*time.Second)
	_, l := c.leader()
	_, f := c.follower()
	if err := l.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	slow.on.Store(true)
	done := make(chan error)
	go func() { _, err := l.Set(ctx, "k", "a", V{Name: "large"}); done <- err }()
	time.Sleep(1300 * time.Millisecond) // the leader tried it first; now it is applied
	start := time.Now()
	for _, s := range []*Store[V]{l, f} {
		_ = s.Err()
		_, _, _ = s.Get(ctx, "k", "b")
		if s.leading() == nil {
			_, _ = s.Set(ctx, "k", "b", V{})
		} else if err := s.Sync(ctx); err != nil {
			t.Error(err)
		}
	}
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Errorf("other calls waited %v", d)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type panicky struct{ codec.JSON }

func (c *panicky) Unmarshal(b []byte, v any) error {
	if bytes.Contains(b, []byte("boom")) {
		panic("boom")
	}
	return c.JSON.Unmarshal(b, v)
}

// A codec that panics on a value does so in the call that writes it, and not on
// every node. The store goes on, with nothing left locked.
func TestCodecThatPanics(t *testing.T) {
	c := newSim(t, 3, none(), Config{Codec: &panicky{}})
	_, l := c.leader()
	ctx := ctxT(t, 10*time.Second)
	bad := V{Name: "boom"}
	for name, call := range map[string]func(){
		"Set":     func() { _, _ = l.Set(ctx, "k", "a", bad) },
		"SetMany": func() { _ = l.SetMany(ctx, "k", map[string]V{"a": bad}) },
		"Update": func() {
			_ = l.Update(ctx, func(tx store.Tx[V]) error { _, err := tx.Set("k", "a", bad); return err })
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			call()
		}()
		if err := l.Update(ctx, func(tx store.Tx[V]) error { _, err := tx.Set("k", name, V{N: 1}); return err }); err != nil {
			t.Fatalf("after %s: %v", name, err)
		}
	}
	if m := c.converge(); len(m["k"]) != 3 {
		t.Errorf("%v", m)
	}
}

// Many callers of Lead, some with a ctx in common and some that give up, while
// leadership moves. None may keep a context that outlives the leadership.
func TestLeadFromManyCallers(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	bg, end := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Go(func() {
			s := c.all()[i%3]
			for bg.Err() == nil {
				ctx, cancel := bg, func() {}
				if i%2 == 0 {
					ctx, cancel = context.WithTimeout(bg, time.Duration(i)*time.Millisecond)
				}
				if lead, err := s.Lead(ctx); err == nil {
					if i%4 == 1 {
						<-lead.Done()
					}
				} else if ctx.Err() == nil {
					t.Errorf("Lead: %v", err)
				}
				cancel()
				time.Sleep(100 * time.Microsecond)
			}
		})
	}
	for range 15 {
		_, l := c.leader()
		old := l.leading()
		if old == nil {
			continue
		}
		mine, err := l.Lead(bg)
		if err != nil || l.leading() != old {
			continue
		}
		_ = l.TransferLeadership(ctxT(t, 5*time.Second))
		if mine.Err() == nil {
			t.Error("still leading after the transfer")
		}
		left := func() int { l.mu.Lock(); defer l.mu.Unlock(); return len(old.given) }
		for stop := time.Now().Add(5 * time.Second); left() > 0; time.Sleep(time.Millisecond) {
			if time.Now().After(stop) {
				t.Fatalf("%d contexts left of a leadership that is over", left())
			}
		}
	}
	end()
	wg.Wait()
}

func TestCloseLeavesNothingRunning(t *testing.T) {
	before := runtime.NumGoroutine()
	for range 5 {
		t.Run("", func(t *testing.T) {
			c := newSim(t, 3, none(), Config{})
			_, l := c.leader()
			_, _ = l.Set(context.Background(), "k", "a", V{})
			_, _ = l.Watch(context.Background(), "k")
		})
	}
	for range 100 {
		if runtime.NumGoroutine() <= before+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	b := make([]byte, 1<<16)
	t.Fatalf("%d goroutines, %d before\n%s", runtime.NumGoroutine(), before, b[:runtime.Stack(b, true)])
}

func TestUpdatePanicReleasesTheStore(t *testing.T) {
	_, l := newSim(t, 1, none(), Config{}).leader()
	func() {
		defer func() { _ = recover() }()
		_ = l.Update(context.Background(), func(store.Tx[V]) error { panic("x") })
	}()
	if _, err := l.Set(ctxT(t, 5*time.Second), "k", "a", V{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// ---- encoding

func FuzzDecodeCommand(f *testing.F) {
	f.Add(command{Session: 4, Seq: 5, Open: 6, End: []uint64{7, 8}, Sessions: []saved{{9, 10, 11, []byte{1}}}, Ops: []op{{Kind: "k", Key: "a", Raw: []byte("x"), Owner: 9}}}.encode())
	f.Add(command{Term: 3, Ops: []op{{Kind: "k", Key: "a", Raw: []byte("x")}, {Kind: "k", Key: "b", Del: true}}}.encode())
	f.Add([]byte{1, 0, 255, 255, 255, 255, 15})
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := decodeCommand(b)
		if err != nil {
			return
		}
		d, err := decodeCommand(c.encode())
		if err != nil || fmt.Sprint(c) != fmt.Sprint(d) {
			t.Fatalf("%v: %v != %v", err, c, d)
		}
	})
}

// A follower restarted under the same leader replays its log from the start.
// It must not call itself ready before it is back to what it showed earlier.
func TestReadyAfterRestartUnderTheSameLeader(t *testing.T) {
	c := newSim(t, 3, none(), Config{Heartbeat: 300 * time.Millisecond})
	ctx := ctxT(t, 40*time.Second)
	li, l := c.leader()
	const n = 3000
	var wg sync.WaitGroup
	for w := range 50 {
		wg.Go(func() {
			for i := w; i < n; i += 50 {
				if _, err := l.Set(ctx, "k", fmt.Sprint(i), V{N: i}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	c.converge()
	for i := range 6 {
		fi, f := c.follower()
		if i == 3 { // from here on its own snapshot covers the greeting
			if err := f.r.Snapshot().Error(); err != nil {
				t.Fatal(err)
			}
		}
		_ = f.Close()
		f = c.start(fi)
		if err := f.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		if got, _ := f.Count(ctx, "k"); got != n {
			t.Fatalf("ready with %d of %d entries", got, n)
		}
	}
	if i, _ := c.leader(); i != li {
		t.Skip("the leader changed: not the case under test")
	}
}

// The log of a node can end in entries that never commit.
func TestReadyWithAnUncommittedTail(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 20*time.Second)
	li, l := c.leader()
	_, _ = l.Set(ctx, "k", "a", V{N: 1})
	c.net.isolate(raft.ServerAddress(addr(li)))
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() { _, _ = l.Set(ctx, "k", fmt.Sprint(i), V{}) })
	}
	wg.Wait()
	_ = l.Close()
	for { // the others elect one of them
		if i, _ := c.leader(); i != li {
			break
		}
	}
	c.net.heal()
	l = c.start(li)
	if err := l.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := l.Count(ctx, "k"); n != 1 {
		t.Fatalf("%d entries, want 1", n)
	}
}

// Shutting raft down can take long, and the others elect a leader meanwhile.
// What runs under Lead has to end before that, not after.
func TestStoppingEndsLeadershipFirst(t *testing.T) {
	for how, stop := range map[string]func(*Store[V]){
		"close": func(s *Store[V]) { _ = s.Close() },
		"fail":  func(s *Store[V]) { _ = s.fail(errors.New("test")); <-s.r.LeaderCh() },
	} {
		t.Run(how, func(t *testing.T) {
			c := newSim(t, 3, none(), Config{Heartbeat: 2 * time.Second})
			_, l := c.leader()
			lctx, err := l.Lead(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			c.net.set(func() { c.net.delay = 800 * time.Millisecond })
			time.Sleep(100 * time.Millisecond) // calls to the others are under way
			start := time.Now()
			go stop(l)
			<-lctx.Done()
			if d := time.Since(start); d > 50*time.Millisecond {
				t.Errorf("led for another %v", d)
			}
			if l.leading() != nil {
				t.Error("still leading")
			}
		})
	}
}

// Sync on a follower covers a write that was acknowledged just before.
func TestFollowerSync(t *testing.T) {
	c := newSim(t, 3, none(), Config{Heartbeat: 500 * time.Millisecond})
	ctx := ctxT(t, 20*time.Second)
	_, l := c.leader()
	_, f := c.follower()
	c.net.set(func() { c.net.delay = 10 * time.Millisecond })
	behind := 0
	for i := range 40 {
		if _, err := l.Set(ctx, "k", "a", V{N: i}); err != nil {
			t.Fatal(err)
		}
		if v, _, _ := f.Get(ctx, "k", "a"); v.N != i {
			behind++
		}
		if err := f.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		if v, _, _ := f.Get(ctx, "k", "a"); v.N != i {
			t.Fatalf("read %d after Sync, want %d", v.N, i)
		}
	}
	if behind == 0 {
		t.Error("the follower never lagged: nothing was tested")
	}
	c.net.isolate(raft.ServerAddress(f.id))
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := f.Sync(short); err == nil {
		t.Error("an isolated follower called itself up to date")
	}
	if err := f.Ready(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Ready: %v", err)
	}
}

// A leader that was suspended wakes up believing it still leads. The others
// have moved on, and asking them must tell.
func TestConfirmNoticesALaterLeader(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	li, l := c.leader()
	old := l.leading()
	if _, err := l.confirm(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Raft's own links only: the old leader can still ask.
	c.net.set(func() { c.net.noRaft = raft.ServerAddress(addr(li)) })
	for i, _ := c.leader(); i == li; i, _ = c.leader() {
		time.Sleep(time.Millisecond)
	}
	l.mu.Lock()
	l.lead = &leadership{term: old.term, ctx: context.Background(), cancel: func() {}}
	l.mu.Unlock()
	if _, err := l.confirm(context.Background()); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("a deposed leader was confirmed: %v", err)
	}
	// Nor may a node with a new disk vouch for it: it knows of no term at all.
	ni, _ := c.leader()
	for i := range 3 { // leader() sees the forged one too, so go by raft itself
		if i != li && c.all()[i].r.State() == raft.Leader {
			ni = i
		}
	}
	wi := 3 - li - ni
	c.net.set(func() { c.net.deaf = raft.ServerAddress(addr(wi)) }) // cannot ask to join
	w := c.wipe(wi)
	c.net.set(func() { c.net.noRaft = raft.ServerAddress(addr(wi)) })
	if term := w.r.CurrentTerm(); term != 0 {
		t.Fatalf("the wiped node is at term %d", term)
	}
	if _, err := l.confirm(context.Background()); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("a wiped node confirmed a deposed leader: %v", err)
	}
}

// The same while only one of the others knows of the new leader, and this node
// has voted for it: its own vote for itself must not count then. Its watch on
// the leadership may be behind.
func TestConfirmAsksItself(t *testing.T) {
	ctx := ctxT(t, 20*time.Second)
	c := newSim(t, 3, none(), Config{})
	li, l := c.leader()
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	old := l.leading().term
	// The third node hears from nobody, and stays at the old term.
	behind := (li + 1) % 3
	c.converge()
	c.net.set(func() { c.net.noRaft = raft.ServerAddress(addr(behind)) })
	if _, err := l.Set(ctx, "k", "a", V{N: 2}); err != nil { // so that it is not the one chosen
		t.Fatal(err)
	}
	if err := l.TransferLeadership(ctx); err != nil {
		t.Fatal(err)
	}
	ni := 3 - li - behind
	n := c.all()[ni]
	for n.leading() == nil {
		if ctx.Err() != nil {
			t.Fatal("no new leader")
		}
		time.Sleep(time.Millisecond)
	}
	if term := c.all()[behind].r.CurrentTerm(); term > old {
		t.Fatalf("the third node is at term %d already", term)
	}
	c.net.isolate(raft.ServerAddress(addr(ni)))
	l.mu.Lock()
	l.lead = &leadership{term: old, ctx: ctx, cancel: func() {}} // the news is late
	l.mu.Unlock()
	err := l.Sync(ctx)
	l.stopLeading()
	if !errors.Is(err, ErrNoLeader) {
		t.Errorf("Sync on a replaced leader: %v", err)
	}
}

// An Update that changes nothing, or whose function refuses, has decided on what
// it read. A leader that was suspended and replaced must not report that.
func TestDeposedLeaderDecidesNothing(t *testing.T) {
	ctx := ctxT(t, 20*time.Second)
	same := func(v V) (V, error) { return v, nil }
	c := newSim(t, 3, store.StoreOptions[V]{CompareFn: func(a, b V) bool { return a == b }}, Config{})
	li, l := c.leader()
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	refuse := errors.New("refused")
	calls := map[string]func() error{
		"Set":     func() error { _, err := l.Set(ctx, "k", "a", V{N: 1}); return err },
		"SetMany": func() error { return l.SetMany(ctx, "k", map[string]V{"a": {N: 1}}) },
		"SetFn":   func() error { _, err := l.SetFn(ctx, "k", "a", same); return err },
		"Update":  func() error { return l.Update(ctx, func(store.Tx[V]) error { return nil }) },
	}
	refused := func() error { return l.Update(ctx, func(store.Tx[V]) error { return refuse }) }
	missing := func() error { _, err := l.SetFn(ctx, "k", "none", same); return err }
	for name, call := range calls {
		if err := call(); err != nil {
			t.Errorf("%s while leading: %v", name, err)
		}
	}
	if err := refused(); err != refuse {
		t.Errorf("refused while leading: %v", err)
	}
	if err := missing(); !errors.Is(err, store.ErrKeyNotFound) {
		t.Errorf("missing while leading: %v", err)
	}
	calls["refused"], calls["missing"] = refused, missing

	term := l.leading().term
	c.net.set(func() { c.net.noRaft = raft.ServerAddress(addr(li)) })
	_, n := c.leader()
	for n == l {
		time.Sleep(time.Millisecond)
		_, n = c.leader()
	}
	if _, err := n.Set(ctx, "k", "a", V{N: 2}); err != nil {
		t.Fatal(err)
	}
	for name, call := range calls {
		l.mu.Lock()
		l.lead = &leadership{term: term, ctx: ctx, cancel: func() {}}
		l.mu.Unlock()
		if err := call(); !errors.Is(err, ErrNotLeader) || errors.Is(err, refuse) {
			t.Errorf("%s on a replaced leader: %v", name, err)
		}
	}
	l.stopLeading()
}

// What the library would crash on: a snapshot from before the oldest entry this
// node still has, and then the entries that follow it.
func TestSnapshotOlderThanTheLog(t *testing.T) {
	c := newSim(t, 3, none(), Config{SnapshotThreshold: 1 << 40, TrailingLogs: 5, Heartbeat: time.Second})
	ctx := ctxT(t, 40*time.Second)
	li, l := c.leader()
	var old raft.InstallSnapshotRequest
	var data memSink
	for i := range 60 {
		if _, err := l.Set(ctx, "k", "a", V{N: i}); err != nil {
			t.Fatal(err)
		}
		if i == 20 {
			sn, _ := fsm[V]{l}.Snapshot()
			if err := sn.Persist(&data); err != nil {
				t.Fatal(err)
			}
			at := l.r.AppliedIndex()
			var e raft.Log
			if err := c.disks[li].logs.GetLog(at, &e); err != nil {
				t.Fatal(err)
			}
			f := l.r.GetConfiguration()
			old = raft.InstallSnapshotRequest{SnapshotVersion: 1, Term: e.Term,
				LastLogIndex: at, LastLogTerm: e.Term, Configuration: raft.EncodeConfiguration(f.Configuration()), ConfigurationIndex: f.Index(), Size: int64(data.Len())}
			old.RPCHeader = raft.RPCHeader{ProtocolVersion: 3, ID: []byte(addr(li)), Addr: []byte(l.addr)}
		}
	}
	c.converge()
	fi := (li + 1) % 3
	f := c.all()[fi]
	if err := f.r.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	if first, _ := c.disks[fi].logs.FirstIndex(); first <= old.LastLogIndex+1 {
		t.Fatalf("the log still starts at %d", first)
	}
	tr := c.net.nodes[raft.ServerAddress(addr(li))]
	var a raft.InstallSnapshotResponse
	if err := tr.InstallSnapshot("", f.addr, &old, &a, bytes.NewReader(data.Bytes())); err != nil || !a.Success {
		t.Fatalf("%+v %v", a, err)
	}
	// All that follows, in batches, as a leader sends it.
	last := l.r.LastIndex()
	for from := old.LastLogIndex; from < last; from += 7 {
		var p raft.Log
		q := raft.AppendEntriesRequest{RPCHeader: old.RPCHeader, Term: old.Term, PrevLogEntry: from, LeaderCommitIndex: last}
		if err := c.disks[li].logs.GetLog(from, &p); err != nil {
			t.Fatal(err)
		}
		q.PrevLogTerm = p.Term
		for i := from + 1; i <= min(from+7, last); i++ {
			e := new(raft.Log)
			if err := c.disks[li].logs.GetLog(i, e); err != nil {
				t.Fatal(err)
			}
			q.Entries = append(q.Entries, e)
		}
		var a raft.AppendEntriesResponse
		if err := tr.AppendEntries("", f.addr, &q, &a); err != nil || !a.Success {
			t.Fatalf("after %d: %+v %v", from, a, err)
		}
		if v, _, _ := f.Get(ctx, "k", "a"); v.N != 59 {
			t.Fatalf("back to %d", v.N)
		}
	}
	if _, err := l.Set(ctx, "k", "a", V{N: 60}); err != nil {
		t.Fatal(err)
	}
	c.converge()
}

// A write that waits behind one that cannot be committed still ends with its
// context, and has not written anything.
func TestWaitingWriteEndsWithItsContext(t *testing.T) {
	c := newSim(t, 3, none(), Config{Heartbeat: 2 * time.Second})
	li, l := c.leader()
	c.converge()
	c.net.isolate(raft.ServerAddress(addr(li))) // it leads for another second
	first := make(chan error, 1)
	in := make(chan struct{})
	go func() {
		first <- l.Update(context.Background(), func(tx store.Tx[V]) error {
			close(in)
			_, err := tx.Set("k", "a", V{N: 1})
			return err
		})
	}()
	<-in
	for name, write := range map[string]func(context.Context) error{
		"Set":    func(ctx context.Context) error { _, err := l.Set(ctx, "k", "b", V{N: 1}); return err },
		"Update": func(ctx context.Context) error { return l.Update(ctx, func(store.Tx[V]) error { return nil }) },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		start := time.Now()
		err := write(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUncertain) || time.Since(start) > 500*time.Millisecond {
			t.Errorf("%s returned %v after %v", name, err, time.Since(start))
		}
	}
	if err := <-first; !errors.Is(err, ErrUncertain) {
		t.Error(err)
	}
	c.net.heal()
	c.leader()
	if st := c.converge(); st["k"]["b"] != nil {
		t.Error("the write that gave up was applied")
	}
}

func TestDecodeRejects(t *testing.T) {
	good := command{Term: 1, Ops: []op{{Kind: "k", Key: "a", Raw: []byte("x")}}}.encode()
	change := func(i int, to byte) []byte { b := slices.Clone(good); b[i] = to; return b }
	if good[8] != 0 || good[9] != 1 {
		t.Fatalf("the format changed: %v", good)
	}
	for name, b := range map[string][]byte{
		"empty": {}, "version": append([]byte{9}, good[1:]...), "cut": good[:len(good)-1],
		"trailing": append(slices.Clone(good), 0), "flag": change(8, 7), "length": change(9, 200),
	} {
		if _, err := decodeCommand(b); !errors.Is(err, errCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSmallPaths(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	_, l := c.leader()
	bg := context.Background()
	if err := l.SetMany(bg, "k", nil); err != nil {
		t.Errorf("empty SetMany: %v", err)
	}
	done, cancel := context.WithCancel(bg)
	cancel()
	_, f := c.follower()
	if _, err := f.Lead(done); !errors.Is(err, context.Canceled) {
		t.Errorf("Lead: %v", err)
	}
	if err := l.TransferLeadership(done); !errors.Is(err, context.Canceled) {
		t.Errorf("TransferLeadership: %v", err)
	}
	// A log entry nobody can read stops the node, and stays the reason.
	if err := l.r.Apply([]byte{9}, 0).Error(); err != nil {
		t.Fatal(err)
	}
	if err := l.Ready(bg); !errors.Is(err, errCorrupt) || !errors.Is(l.Err(), errCorrupt) {
		t.Errorf("Ready: %v, Err: %v", err, l.Err())
	}
	if _, err := (fsm[V]{l}).Snapshot(); !errors.Is(err, errCorrupt) {
		t.Errorf("a failed node took a snapshot: %v", err)
	}
	if res := (fsm[V]{l}).Apply(&raft.Log{}).(result[V]); !errors.Is(res.err, errCorrupt) {
		t.Errorf("a failed node applied an entry: %v", res.err)
	}
}
