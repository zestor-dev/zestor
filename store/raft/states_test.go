package raft

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/store"
)

// within fails if f takes longer than d.
func within(t *testing.T, d time.Duration, what string, f func()) bool {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		t.Errorf("%s still waits after %v", what, d)
		return false
	}
}

// It answers its writes, goes on as a node without a cluster, and can come back.
func TestLeaderRemovesItself(t *testing.T) {
	ctx := ctxT(t, 40*time.Second)
	c := newSim(t, 3, none(), Config{})
	li, l := c.leader()
	lead, err := l.Lead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writes := make(chan error, 64)
	for i := range 64 {
		go func() { // no deadline
			var err error
			for j := 0; err == nil; j++ {
				_, err = l.Set(context.Background(), "k", fmt.Sprint(i), V{N: j})
			}
			writes <- err
		}()
	}
	time.Sleep(100 * time.Millisecond)
	if err := l.RemovePeer(ctx, addr(li)); err != nil {
		t.Fatal(err)
	}
	within(t, 3*time.Second, "lead ctx", func() { <-lead.Done() })
	within(t, 5*time.Second, "writes", func() {
		for range 64 {
			if err := <-writes; !errors.Is(err, ErrNotLeader) && !errors.Is(err, ErrUncertain) {
				t.Error(err)
			}
		}
	})
	var n *Store[V]
	for n == nil && ctx.Err() == nil {
		for _, s := range c.all() {
			if s != l && s.leading() != nil {
				n = s
			}
		}
		time.Sleep(time.Millisecond)
	}
	if n == nil {
		t.Fatal("no other leader")
	}
	if _, err := n.Set(ctx, "k", "after", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	if err := n.AddPeer(ctx, addr(li), addr(li)); err != nil {
		t.Fatal("add again: ", err)
	}
	again, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := l.Ready(again); err != nil {
		t.Errorf("AddPeer succeeded, but the node is of no use: %v, raft is %v", err, l.r.State())
	}
	within(t, 5*time.Second, "Close", func() { _ = l.Close() })
}

// Close ends what runs under Lead, also if that is what it has to wait for.
func TestCloseEndsTheWork(t *testing.T) {
	ctx := ctxT(t, 20*time.Second)
	c := newSim(t, 3, none(), Config{})
	_, l := c.leader()
	lead, err := l.Lead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in := make(chan struct{})
	go func() {
		_ = l.Update(lead, func(store.Tx[V]) error { close(in); <-lead.Done(); return lead.Err() })
	}()
	<-in
	within(t, 3*time.Second, "Close", func() { _ = l.Close() })
}

type rawCodec struct{}

func (rawCodec) Marshal(v any) ([]byte, error)   { return v.(json.RawMessage), nil }
func (rawCodec) Unmarshal(b []byte, v any) error { *v.(*json.RawMessage) = b; return nil }

// The caller may use its value again once Set has returned, whatever the codec.
func TestValueReusedAfterCancel(t *testing.T) {
	c := newSim(t, 3, store.StoreOptions[json.RawMessage]{}, Config{Codec: rawCodec{}})
	_, l := c.leader()
	ctx := ctxT(t, 30*time.Second)
	buf := make([]byte, 1<<20)
	for i := range 60 {
		b := byte('a' + i%26)
		for j := range buf {
			buf[j] = b
		}
		short, cancel := context.WithTimeout(ctx, time.Duration(i%6)*200*time.Microsecond)
		_, _ = l.Set(short, "k", "a", buf)
		cancel()
		clear(buf)
		if err := l.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	for _, s := range c.all() {
		v, _, _ := s.Get(ctx, "k", "a")
		if len(v) > 0 && !bytes.Equal(v, bytes.Repeat(v[:1], len(v))) || len(v) > 0 && v[0] == 0 {
			t.Error("a torn value was stored")
		}
	}
}

// A node moves to another address, with its data.
func TestMovedNode(t *testing.T) {
	ctx := ctxT(t, 40*time.Second)
	ports4 := ports(t, 4)
	var spare string
	peers := map[string]string{}
	for id, a := range ports4 {
		if spare == "" {
			spare = a
			delete(ports4, id)
			continue
		}
		peers[id] = a
	}
	open := func(id, dir string, p map[string]string) *Store[V] {
		s, err := Open(Config{ID: id, Peers: p, Dir: dir, Heartbeat: 300 * time.Millisecond}, none())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	dirs := map[string]string{}
	all := map[string]*Store[V]{}
	for id := range peers {
		dirs[id] = t.TempDir()
		all[id] = open(id, dirs[id], peers)
	}
	var ss []*Store[V]
	for _, s := range all {
		ss = append(ss, s)
	}
	l := leaderOf(t, ss)
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	for id, s := range all {
		if s == l {
			continue
		}
		_ = s.Close()
		moved := map[string]string{}
		for k, v := range peers {
			moved[k] = v
		}
		moved[id] = spare
		m := open(id, dirs[id], moved)
		if _, err := l.Set(ctx, "k", "a", V{N: 2}); err != nil {
			t.Fatal(err)
		}
		if err := l.AddPeer(ctx, id, spare); err != nil {
			t.Fatal("AddPeer at the new address: ", err)
		}
		if err := m.Ready(ctx); err != nil {
			t.Fatal("moved node: ", err)
		}
		if v, _, _ := m.Get(ctx, "k", "a"); v.N != 2 {
			t.Error("moved node has ", v)
		}
		if err := l.r.LeadershipTransferToServer(raft.ServerID(id), m.addr).Error(); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Lead(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Set(ctx, "k", "a", V{N: 3}); err != nil {
			t.Fatal("write at the moved leader: ", err)
		}
		if err := m.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		return
	}
}

// A leader that was started with another address than the one in its log is
// still itself, and counts its own vote. It can also put the address right.
func TestMovedLeader(t *testing.T) {
	ctx := ctxT(t, 40*time.Second)
	p, dir := ports(t, 2), t.TempDir()
	start := func(host string) *Store[V] {
		t.Helper()
		s, err := Open(Config{ID: "n0", Peers: map[string]string{"n0": host}, Dir: dir, Heartbeat: 300 * time.Millisecond}, none())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if _, err := s.Lead(ctx); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := start(p["n0"])
	if _, err := s.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	s = start(p["n1"])
	l := s.leading()
	check := func(when string) {
		t.Helper()
		ctx := ctxT(t, 5*time.Second)
		if err := s.Sync(ctx); err != nil {
			t.Errorf("%s: Sync: %v", when, err)
		}
		c := dial(t, ClientConfig{Peers: []string{p["n1"]}})
		if v, ok, err := c.Get(ctx, "k", "a"); v.N != 1 || !ok || err != nil {
			t.Errorf("%s: Get: %v, %v, %v", when, v, ok, err)
		}
	}
	check("moved")
	if err := s.AddPeer(ctx, "n0", p["n1"]); err != nil {
		t.Fatal("AddPeer at the new address: ", err)
	}
	if m := s.members(); len(m) != 1 || hostOf(m[0].Address) != p["n1"] {
		t.Errorf("members %v, want one at %s", m, p["n1"])
	}
	if s.leading() != l {
		t.Error("it stopped leading")
	}
	check("address put right")
}

// Clusters of one and two nodes are allowed too.
func TestSmallClusters(t *testing.T) {
	for n := 1; n <= 2; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := ctxT(t, 20*time.Second)
			c := newSim(t, n, none(), Config{})
			for round := range 3 {
				_, l := c.leader()
				if _, err := l.Set(ctx, "k", "a", V{N: round}); err != nil {
					t.Fatal(err)
				}
				for i, s := range c.all() {
					if err := s.Ready(ctx); err != nil {
						t.Fatal(err)
					}
					if v, _, _ := s.Get(ctx, "k", "a"); v.N != round {
						t.Error(i, v)
					}
				}
				for i, s := range c.all() {
					_ = s.Close()
					c.start(i)
				}
			}
			li, l := c.leader()
			if err := l.RemovePeer(ctx, addr(li)); (err == nil) != (n == 2) { // the last one has to stay
				t.Error("a leader removes itself: ", err)
			}
			for old := l; n == 2 && l == old; { // which takes a moment to notice
				_, l = c.leader()
			}
			if _, err := l.Set(ctx, "k", "a", V{N: 9}); err != nil {
				t.Error("after that: ", err)
			}
		})
	}
}

// The same calls answer the same with and without a CompareFn.
func TestCompareFnChangesNothingElse(t *testing.T) {
	ctx := ctxT(t, 30*time.Second)
	run := func(o store.StoreOptions[V]) map[string]error {
		c := newSim(t, 3, o, Config{MaxEntry: 1 << 20})
		_, l := c.leader()
		_, f := c.follower()
		got := map[string]error{}
		big := V{Name: string(bytes.Repeat([]byte("x"), 1<<20))}
		long := string(bytes.Repeat([]byte("x"), 1<<12))
		for who, s := range map[string]*Store[V]{"leader": l, "follower": f} {
			set := func(k, key string, v V) error { _, err := s.Set(ctx, k, key, v); return err }
			got[who+" set no kind"] = set("", "a", V{})
			got[who+" set no key"] = set("k", "", V{})
			got[who+" set long"] = set("k", long, V{})
			got[who+" set big"] = set("k", "a", big)
			got[who+" many none"] = s.SetMany(ctx, "k", nil)
			got[who+" many no kind"] = s.SetMany(ctx, "", map[string]V{"a": {}})
			got[who+" many no key"] = s.SetMany(ctx, "k", map[string]V{"": {}})
			got[who+" many long"] = s.SetMany(ctx, "k", map[string]V{long: {}})
			got[who+" many long kind"] = s.SetMany(ctx, long, map[string]V{"a": {}})
			got[who+" many big"] = s.SetMany(ctx, "k", map[string]V{"a": big})
			got[who+" none after no kind"] = s.SetMany(ctx, "", nil)
			_ = s.Close()
			got[who+" closed set"] = set("k", "a", V{})
			got[who+" closed no kind"] = set("", "a", V{})
			got[who+" closed long"] = set("k", long, V{})
			got[who+" closed many none"] = s.SetMany(ctx, "k", nil)
		}
		return got
	}
	a, b := run(none()), run(store.StoreOptions[V]{CompareFn: func(a, b V) bool { return a == b }})
	for k, x := range a {
		y := b[k]
		for _, e := range []error{ErrNotLeader, ErrTooLarge, ErrUncertain, store.ErrClosed, store.ErrKindRequired} {
			if errors.Is(x, e) != errors.Is(y, e) {
				t.Errorf("%s: %.80v, with CompareFn %.80v", k, x, y)
				break
			}
		}
		if (x == nil) != (y == nil) {
			t.Errorf("%s: %.80v, with CompareFn %.80v", k, x, y)
		}
	}
}

// Every call, in every state a node can be in: it returns when its ctx ends,
// says what is wrong, and never reports a write that did not happen. Without a
// ctx that ends, it returns when the node is closed.
func TestEveryCallInEveryState(t *testing.T) {
	broken := errors.New("broken")
	for name, state := range map[string]struct {
		reach func(t *testing.T, ctx context.Context) *Store[V]
		want  error // of a write; nil for any or none
	}{
		"first start, others missing": {func(t *testing.T, _ context.Context) *Store[V] {
			c := &simCluster[V]{t: t, net: newSimNet(), nodes: make([]*Store[V], 1), disks: []*disk{newDisk(t)}}
			c.cfg = Config{Heartbeat: 250 * time.Millisecond, Peers: map[string]string{"n0": "n0", "n1": "n1", "n2": "n2"}}
			return c.start(0)
		}, ErrNotLeader},
		"leading": {func(t *testing.T, _ context.Context) *Store[V] {
			_, l := newSim(t, 3, none(), Config{}).leader()
			return l
		}, nil},
		"following": {func(t *testing.T, ctx context.Context) *Store[V] {
			_, f := newSim(t, 3, none(), Config{}).follower()
			if err := f.Ready(ctx); err != nil {
				t.Fatal(err)
			}
			return f
		}, ErrNotLeader},
		"leader cut off": {func(t *testing.T, _ context.Context) *Store[V] {
			c := newSim(t, 3, none(), Config{Heartbeat: 4 * time.Second})
			li, l := c.leader()
			c.net.isolate(raft.ServerAddress(addr(li)))
			return l
		}, ErrUncertain},
		"follower cut off": {func(t *testing.T, _ context.Context) *Store[V] {
			c := newSim(t, 3, none(), Config{})
			i, f := c.follower()
			c.net.isolate(raft.ServerAddress(addr(i)))
			return f
		}, ErrNotLeader},
		"removed itself": {func(t *testing.T, ctx context.Context) *Store[V] {
			li, l := newSim(t, 3, none(), Config{}).leader()
			if err := l.RemovePeer(ctx, addr(li)); err != nil {
				t.Fatal(err)
			}
			within(t, 3*time.Second, "leadership", func() {
				for l.leading() != nil {
					time.Sleep(time.Millisecond)
				}
			})
			return l
		}, ErrNotLeader},
		"removed by the leader": {func(t *testing.T, ctx context.Context) *Store[V] {
			c := newSim(t, 3, none(), Config{})
			_, l := c.leader()
			i, f := c.follower()
			if err := l.RemovePeer(ctx, addr(i)); err != nil {
				t.Fatal(err)
			}
			return f
		}, ErrNotLeader},
		"handing over": {func(t *testing.T, ctx context.Context) *Store[V] {
			c := newSim(t, 3, none(), Config{Heartbeat: 4 * time.Second})
			_, l := c.leader()
			started, release := c.holdTransfer()
			go func() { _ = l.TransferLeadership(ctx) }()
			<-started
			t.Cleanup(func() { close(release) })
			return l
		}, ErrNotLeader},
		"stopped by a failure": {func(t *testing.T, ctx context.Context) *Store[V] {
			_, l := newSim(t, 3, none(), Config{}).leader()
			_ = l.fail(broken)
			return l
		}, broken},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := state.reach(t, ctxT(t, 40*time.Second))
			defer s.Close()
			all := calls(s, "n1")
			all["TransferLeadership"] = s.TransferLeadership
			if name == "leading" || name == "leader cut off" { // or the state is another one after them
				delete(all, "TransferLeadership")
				delete(all, "RemovePeer")
			}
			writes := map[string]bool{"Set": true, "SetMany": true, "Delete": true, "SetFn": true, "Update": true}
			var wg sync.WaitGroup
			for what, call := range all {
				wg.Go(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
					defer cancel()
					within(t, 1500*time.Millisecond, what, func() {
						err := call(ctx)
						own := state.want == ErrUncertain && errors.Is(err, context.DeadlineExceeded) // it waited for its turn
						if what == "SetFn" && errors.Is(err, ErrNotLeader) {                          // there is no such key, so nothing to write
							return
						}
						if writes[what] && state.want != nil && !errors.Is(err, state.want) && !own {
							t.Errorf("%s: %v, want %v", what, err, state.want)
						}
					})
				})
			}
			wg.Wait()
			for what, call := range all {
				wg.Go(func() { within(t, 12*time.Second, what+" after Close", func() { _ = call(context.Background()) }) })
			}
			time.Sleep(50 * time.Millisecond)
			within(t, 8*time.Second, "Close", func() { _ = s.Close() })
			wg.Wait()
			for what, call := range all {
				if err := call(context.Background()); !errors.Is(err, store.ErrClosed) {
					t.Errorf("%s on a closed store: %v", what, err)
				}
			}
		})
	}
}
