package raft

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"
	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
)

var (
	chaosFor  = flag.Duration("chaos", 6*time.Second, "length of one chaos run")
	chaosRuns = flag.Int("chaosruns", 4, "parallel chaos runs")
	late      = flag.Duration("late", 500*time.Millisecond, "how long after its deadline a call may return")
	noSync    = flag.Bool("nosync", false, "skip Sync before reads, to show that the checker finds stale ones")
)

type in struct {
	op  string
	key string
	n   int
}
type out struct {
	n       int
	ok      bool // existed
	set     store.SetResult
	unknown bool
}
type reg struct {
	n  int
	ok bool
}

// model is one key. An operation whose outcome is unknown is given an open end,
// so the checker may place it anywhere later or, for it matches both, nowhere.
var model = porcupine.NondeterministicModel{
	Partition: func(h []porcupine.Operation) [][]porcupine.Operation {
		m := map[string][]porcupine.Operation{}
		for _, o := range h {
			k := o.Input.(in).key
			m[k] = append(m[k], o)
		}
		var r [][]porcupine.Operation
		for _, v := range m {
			r = append(r, v)
		}
		return r
	},
	Init: func() []any { return []any{reg{}} },
	Step: func(state, input, output any) []any {
		s, i, o := state.(reg), input.(in), output.(out)
		next, match := s, false
		switch i.op {
		case "get", "same", "refuse":
			match = o.ok == s.ok && (!s.ok || o.n == s.n)
		case "set":
			next = reg{i.n, true}
			want := store.SetCreated
			if s.ok && s.n == i.n {
				want = store.SetUnchanged
			} else if s.ok {
				want = store.SetUpdated
			}
			match = o.set == want
		case "del":
			next = reg{}
			match = o.ok == s.ok && (!s.ok || o.n == s.n)
		case "incr":
			if s.ok {
				next.n++
			}
			match = o.ok == s.ok && (!s.ok || o.n == next.n)
		}
		if o.unknown {
			return []any{s, next}
		}
		if !match {
			return nil
		}
		return []any{next}
	},
	Equal:             func(a, b any) bool { return a == b },
	DescribeOperation: func(i, o any) string { return fmt.Sprintf("%+v -> %+v", i, o) },
}

// picky cannot decode everything it encodes.
type picky struct{ codec.JSON }

func (c *picky) Unmarshal(b []byte, v any) error {
	if err := c.JSON.Unmarshal(b, v); err != nil {
		return err
	}
	if v, ok := v.(*V); ok && v.Name == "bad" {
		return errPicky
	}
	return nil
}

var (
	errPicky  = errors.New("cannot decode this")
	errRefuse = errors.New("refused")
)

type term struct {
	node       int
	start, end time.Time
}

// chaosConfig keeps little of the log, so that snapshots are needed all the
// time. After the first two runs the settings are random.
func chaosConfig(t *testing.T, run int) (Config, store.StoreOptions[V]) {
	c, o := Config{Codec: &picky{}, Heartbeat: 100 * time.Millisecond, SnapshotThreshold: 200, SnapshotInterval: 50 * time.Millisecond, TrailingLogs: 50}, none()
	if run%2 == 1 {
		c.most = 100 // a few entries per request
	}
	if run >= 2 {
		c.SnapshotThreshold = []uint64{1, 20, 200, 2000}[rand.IntN(4)]
		c.TrailingLogs = []uint64{1, 5, 50, 500, 5000}[rand.IntN(5)]
		c.SnapshotInterval = []time.Duration{5, 50, 500}[rand.IntN(3)] * time.Millisecond
		if rand.IntN(3) == 0 { // plain writes then take the same way as Update
			o.CompareFn = func(a, b V) bool { return a == b }
		}
	}
	t.Logf("snapshot after %d entries, looking every %v, %d kept, requests of %d, compare %v", c.SnapshotThreshold, c.SnapshotInterval, c.TrailingLogs, c.most, o.CompareFn != nil)
	return c, o
}

func TestChaos(t *testing.T) {
	for run := range *chaosRuns {
		n := 3 + run%2*2
		t.Run(fmt.Sprintf("%d nodes, %d", n, run), func(t *testing.T) {
			t.Parallel()
			cfg, o := chaosConfig(t, run)
			c := newSim(t, n, o, cfg)
			chaos(t, c, simFaults(c))
		})
	}
}

// fault does its harm at once. li leads. What lasts ends with heal.
type fault func(li int, l *Store[V])

func simFaults(c *simCluster[V]) map[string]fault {
	n := len(c.nodes)
	host := func(i int) raft.ServerAddress { return raft.ServerAddress(addr(i)) }
	other := func(li int) int { return (li + 1 + rand.IntN(n-1)) % n }
	return map[string]fault{
		"isolate leader":   func(li int, _ *Store[V]) { c.net.isolate(host(li)) },
		"isolate follower": func(li int, _ *Store[V]) { c.net.isolate(host(other(li))) },
		"one-way": func(li int, _ *Store[V]) {
			a, b := host(li), host(other(li))
			if rand.IntN(2) == 0 {
				a, b = b, a
			}
			c.net.set(func() { c.net.cut[[2]raft.ServerAddress{a, b}] = true })
		},
		"split": func(int, *Store[V]) { // into two halves
			p := rand.Perm(n)
			k := 1 + rand.IntN(n-1)
			c.net.set(func() {
				for _, a := range p[:k] {
					for _, b := range p[k:] {
						c.net.cut[[2]raft.ServerAddress{host(a), host(b)}] = true
						c.net.cut[[2]raft.ServerAddress{host(b), host(a)}] = true
					}
				}
			})
		},
		"lossy":     func(int, *Store[V]) { c.net.set(func() { c.net.drop = 0.05 + rand.Float64()*0.25 }) },
		"slow":      func(int, *Store[V]) { c.net.set(func() { c.net.delay = rand.N(40*time.Millisecond) + 1 }) },
		"duplicate": func(int, *Store[V]) { c.net.set(func() { c.net.dup = 0.5 }) },
		"disk error": func(int, *Store[V]) { // log entries cannot be stored
			d := c.disks[rand.IntN(n)]
			d.logs.(*flaky).logs.Store(true)
		},
		"disk hangs": func(int, *Store[V]) { // at least a while; Close waits for it
			d := c.disks[rand.IntN(n)].logs.(*flaky)
			d.hang.Store(true)
			time.AfterFunc(rand.N(1500*time.Millisecond), func() { d.hang.Store(false) })
		},
		"all disks hang": func(int, *Store[V]) { // as when the machines share storage
			for _, d := range c.disks {
				d.logs.(*flaky).hang.Store(true)
			}
			time.Sleep(rand.N(1500 * time.Millisecond))
			for _, d := range c.disks {
				d.logs.(*flaky).hang.Store(false)
			}
		},
		"disk error while replacing": func(li int, _ *Store[V]) {
			// Needs a leader whose last entries nobody else gets.
			c.disks[li].logs.(*flaky).afterCut.Store(true)
			c.net.isolate(host(li))
			time.Sleep(200 * time.Millisecond)
			c.net.heal()
			time.Sleep(100 * time.Millisecond)
		},
	}
}

// watched follows one kind on one node, from the events alone.
type watched struct {
	node      int // -1 for a client
	coalesced bool
	mu        sync.Mutex
	seen      map[string]V
	events    int
}

func (w *watched) follow(t *testing.T, s store.Watcher[V], kind string) {
	opts := []store.WatchOption[V]{store.WithInitialReplay[V](), store.WithBufferSize[V](1 << 20)}
	if w.coalesced {
		opts = append(opts, store.WithBufferSize[V](2), store.WithCoalescing[V]())
	}
	ch, err := s.Watch(context.Background(), kind, opts...)
	if err != nil {
		if w.node < 0 {
			t.Errorf("a client's watch: %v", err)
		}
		return // closed already
	}
	clock := 0
	for e := range ch {
		if w.coalesced {
			time.Sleep(rand.N(3 * time.Millisecond))
		}
		w.mu.Lock()
		old, had := w.seen[e.Name]
		w.events++
		switch e.EventType {
		case store.EventTypeError:
			if !errors.Is(e.Err, store.ErrClosed) || e.Err != store.ErrClosed && w.node < 0 {
				t.Errorf("node %d: watch ended: %v", w.node, e.Err)
			}
		case store.EventTypeDelete:
			// Merged events skip values, and a key can come and go in between.
			if !w.coalesced && (!had || old != e.Object) {
				t.Errorf("node %d: %s deleted with %v, watcher had %v %v", w.node, e.Name, e.Object, old, had)
			}
			delete(w.seen, e.Name)
		case store.EventTypeCreate, store.EventTypeUpdate:
			if !w.coalesced && (had != (e.EventType == store.EventTypeUpdate) || had && old == e.Object) {
				t.Errorf("node %d: %s %s to %v, watcher had %v %v", w.node, e.Name, e.EventType, e.Object, old, had)
			}
			w.seen[e.Name] = e.Object
		}
		if kind == "clock" && e.EventType != store.EventTypeError {
			if e.Object.N <= clock {
				t.Errorf("node %d: the clock went from %d to %d", w.node, clock, e.Object.N)
			}
			clock = e.Object.N
		}
		w.mu.Unlock()
	}
}

// allMembers adds the nodes that were removed.
func allMembers(t *testing.T, c *simCluster[V]) {
	// Long enough to get through the queue of writes on a busy disk.
	patient := func() context.Context { return ctxT(t, 5*time.Second) }
next:
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		_, l := c.leaderWithin(time.Second)
		if l == nil {
			continue
		}
		for i := range c.nodes {
			if l.AddPeer(patient(), addr(i), c.cfg.Peers[addr(i)]) != nil {
				continue next
			}
		}
		for i := range c.nodes { // each call said so
			isMember(t, c, i, true)
		}
		return
	}
	t.Error("a removed node was not added again")
}

// isMember checks what a call that changed the members reported. Whoever leads,
// now or later, has to agree. There has to be a majority.
func isMember(t *testing.T, c *simCluster[V], i int, want bool) {
	for end := time.Now().Add(25 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		_, l := c.leaderWithin(time.Second)
		if l == nil {
			continue
		}
		term := l.leading()
		if l.Sync(ctxShort()) != nil {
			continue
		}
		got := slices.ContainsFunc(l.members(), func(m raft.Server) bool { return string(m.ID) == addr(i) })
		if term == nil || l.leading() != term { // may have been replaced since
			continue
		}
		if got != want {
			t.Errorf("node %d is a member: %v, but a change to %v was reported", i, got, want)
		}
		return
	}
	t.Errorf("nobody could tell whether node %d is a member", i)
}

// prompt reports a call that did not end with its ctx. The machine is busy, so
// it is given some time.
func prompt(t *testing.T, ctx context.Context, what string) {
	if d, ok := ctx.Deadline(); ok && time.Since(d) > *late {
		t.Errorf("%s returned %v after its deadline", what, time.Since(d))
	}
}

// The checker needs memory by the square of the number of operations on a key,
// which is a hundred gigabytes for a few minutes of 30 clusters. So other keys
// are used after a while, and few clusters are checked at once.
const keysFor = 5 * time.Second

var checks = make(chan struct{}, 2)

func chaos(t *testing.T, c *simCluster[V], faults map[string]fault) {
	n := len(c.nodes)
	bg := context.Background()
	const accounts = 5
	bank := map[string]V{}
	for i := range accounts {
		bank[fmt.Sprint(i)] = V{N: 100}
	}
	c.prepare(func(l *Store[V]) error {
		_, err := l.Set(bg, "clock", "c", V{N: 1})
		return cmp.Or(err, l.SetMany(bg, "bank", bank))
	})
	c.converge()

	stop := make(chan struct{})
	var wg, load sync.WaitGroup
	var hmu sync.Mutex
	var hist []porcupine.Operation
	var okOps, unknown, refused, sums, moves, unsure, bad, big atomic.Int64
	t0 := time.Now()

	// With sockets there are also clients, which nothing but the time limit of a
	// call may make fail.
	workers := 6
	var client *Client[V]
	if c.boot != nil {
		workers, client = 10, c.dial()
	}
	var clientOK, clientUnknown atomic.Int64
	for id := range workers {
		load.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				// Mostly the leader; sometimes any node, which may believe it leads,
				// or serve a read as a follower.
				all := c.all()
				s := all[rand.IntN(n)]
				if rand.IntN(4) > 0 {
					for _, x := range all {
						if x.leading() != nil {
							s = x
						}
					}
				}
				i := in{op: []string{"get", "get", "set", "del", "incr", "incr", "same", "refuse", "bad"}[rand.IntN(9)], key: fmt.Sprintf("%d-%d", time.Since(t0)/keysFor, rand.IntN(8)), n: rand.IntN(5)}
				var w store.Store[V] = s
				outside := id >= 6
				if outside {
					w, i.op = client, []string{"get", "set", "del", "incr", "incr"}[rand.IntN(5)]
				}
				ctx, cancel := bg, context.CancelFunc(func() {})
				if outside && rand.IntN(3) > 0 {
					ctx, cancel = context.WithTimeout(bg, 10*time.Second)
				} else if rand.IntN(3) == 0 {
					ctx, cancel = context.WithTimeout(bg, rand.N(30*time.Millisecond))
				}
				var o out
				var err error
				call := time.Since(t0)
				switch i.op {
				case "get":
					if !*noSync && !outside {
						err = s.Sync(ctx)
					}
					if err == nil {
						var v V
						v, o.ok, err = w.Get(ctx, "reg", i.key)
						o.n = v.N
					}
				case "set":
					o.set, err = w.Set(ctx, "reg", i.key, V{N: i.n})
				case "del":
					var v V
					o.ok, v, err = w.Delete(ctx, "reg", i.key)
					o.n = v.N
				case "incr":
					_, err = w.SetFn(ctx, "reg", i.key, func(v V) (V, error) { v.N++; o.n = v.N; return v, nil })
					o.ok = err == nil
					if errors.Is(err, store.ErrKeyNotFound) {
						err = nil
					}
				case "same", "refuse": // what these read has to be the latest, too
					err = s.Update(ctx, func(tx store.Tx[V]) error {
						v, ok, err := tx.Get("reg", i.key)
						if o.n, o.ok = v.N, ok; err == nil && i.op == "refuse" {
							err = errRefuse
						}
						return err
					})
					if errors.Is(err, errRefuse) {
						err = nil
					}
				case "bad": // would stop every node
					_, err = s.Set(ctx, "reg", i.key, V{Name: "bad"})
					if errors.Is(err, errPicky) {
						bad.Add(1)
						prompt(t, ctx, i.op)
						cancel()
						continue
					}
					if err == nil || errors.Is(err, ErrUncertain) {
						t.Errorf("a value that does not decode was written: %v", err)
						cancel()
						return
					}
				}
				ret := time.Since(t0)
				prompt(t, ctx, i.op)
				cancel()
				if outside {
					if err == nil {
						clientOK.Add(1)
					} else if errors.Is(err, ErrUncertain) {
						clientUnknown.Add(1)
					} else if !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("%v: a client returned %v", i, err)
						return
					}
				}
				switch {
				case err == nil:
					okOps.Add(1)
				case errors.Is(err, ErrUncertain):
					o = out{unknown: true}
					unknown.Add(1)
					ret = 1 << 62
				case errors.Is(err, ErrNotLeader), errors.Is(err, ErrNoLeader), errors.Is(err, store.ErrClosed), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.Is(err, errDisk):
					refused.Add(1)
					time.Sleep(time.Millisecond)
					continue
				default:
					t.Errorf("%v: unexpected error: %v", i, err)
					return
				}
				hmu.Lock()
				hist = append(hist, porcupine.Operation{ClientId: id, Input: i, Call: int64(call), Output: o, Return: int64(ret)})
				hmu.Unlock()
				time.Sleep(rand.N(2 * time.Millisecond))
			}
		})
	}
	var locks rivals
	if c.boot != nil {
		for range 4 {
			load.Go(func() { locks.compete(t, c.dial(), time.Duration(1000+rand.IntN(3000))*time.Millisecond, stop) })
		}
	}
	// Money moves between accounts; every node must always show the same total.
	load.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(rand.N(3 * time.Millisecond)):
			}
			_, s := c.leaderWithin(50 * time.Millisecond)
			if s == nil {
				continue
			}
			a, b := fmt.Sprint(rand.IntN(accounts)), fmt.Sprint(rand.IntN(accounts))
			err := s.Update(bg, func(tx store.Tx[V]) error {
				va, _, err := tx.Get("bank", a)
				if err != nil {
					return err
				}
				va.N -= 7
				if _, err := tx.Set("bank", a, va); err != nil {
					return err
				}
				vb, _, _ := tx.Get("bank", b)
				vb.N += 7
				if _, err = tx.Set("bank", b, vb); err != nil {
					return err
				}
				tick, _, err := tx.Get("clock", "c")
				tick.N++
				if err == nil {
					_, err = tx.Set("clock", "c", tick)
				}
				return err
			})
			if err == nil {
				moves.Add(1)
			} else if errors.Is(err, ErrUncertain) {
				unsure.Add(1)
			}
		}
	})
	for i := range n {
		load.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(time.Millisecond):
				}
				s := c.all()[i]
				ctx := ctxShort()
				err := s.Sync(ctx)
				prompt(t, ctx, "Sync")
				if err != nil {
					continue
				}
				m, err := s.List(bg, "bank")
				if err != nil {
					continue
				}
				sum := 0
				for _, v := range m {
					sum += v.N
				}
				sums.Add(1)
				if sum != accounts*100 {
					t.Errorf("node %d shows a total of %d: %v", i, sum, m)
					return
				}
			}
		})
	}
	if c.boot != nil { // large values, that take a while over a bad network
		load.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(rand.N(300 * time.Millisecond)):
				}
				if _, s := c.leaderWithin(50 * time.Millisecond); s != nil {
					v := V{Name: strings.Repeat("x", 100_000+rand.IntN(1_400_000)), N: rand.Int()}
					ctx, cancel := context.WithTimeout(bg, 3*time.Second)
					if _, err := s.Set(ctx, "big", fmt.Sprint(rand.IntN(3)), v); err == nil {
						big.Add(1)
					}
					prompt(t, ctx, "a large Set")
					cancel()
				}
			}
		})
	}
	// Who leads, and when.
	var tmu sync.Mutex
	var terms []term
	lead := func(i int, s *Store[V]) {
		for {
			ctx, err := s.Lead(bg)
			if err != nil {
				return
			}
			r := term{node: i, start: time.Now()}
			<-ctx.Done()
			r.end = time.Now()
			tmu.Lock()
			terms = append(terms, r)
			tmu.Unlock()
		}
	}
	watches := make([][]*watched, n) // of the store that runs now
	attend := func(i int, s *Store[V]) {
		wg.Go(func() { lead(i, s) })
		watches[i] = nil
		for _, w := range []struct {
			kind      string
			coalesced bool
		}{{"reg", false}, {"reg", true}, {"bank", false}, {"clock", false}, {"clock", true}} {
			x := &watched{node: i, coalesced: w.coalesced, seen: map[string]V{}}
			watches[i] = append(watches[i], x)
			wg.Go(func() { x.follow(t, s, w.kind) })
		}
	}
	for i, s := range c.all() {
		attend(i, s)
	}

	kinds := []string{"reg", "reg", "bank", "clock", "clock"}
	var outside []*watched
	if client != nil {
		for i, kind := range kinds {
			x := &watched{node: -1, coalesced: i == 1 || i == 4, seen: map[string]V{}}
			outside = append(outside, x)
			wg.Go(func() {
				x.follow(t, client, kind)
				client.mu.Lock()
				defer client.mu.Unlock()
				if !client.closed {
					t.Errorf("a client's watch of %s ended", kind)
				}
			})
		}
	}

	count := map[string]int{}
	other := func(li int) int { return (li + 1 + rand.IntN(n-1)) % n }
	restart := func(is ...int) {
		var rs sync.WaitGroup
		now := make([]*Store[V], n)
		for _, i := range is {
			rs.Go(func() {
				_ = c.all()[i].Close()
				time.Sleep(rand.N(150 * time.Millisecond))
				now[i] = c.start(i)
			})
		}
		rs.Wait()
		for _, i := range is {
			attend(i, now[i])
		}
	}
	// calm ends the faults, and restarts what they stopped.
	calm := func() {
		c.heal()
		for i, s := range c.all() {
			if err := s.Err(); err != nil {
				if !errors.Is(err, errDisk) {
					t.Errorf("node %d stopped: %v", i, err)
				}
				count["(stopped by its disk)"]++
				restart(i)
			}
		}
	}
	every := make([]int, n)
	for i := range every {
		every[i] = i
	}
	all := map[string]fault{
		"restart leader":   func(li int, _ *Store[V]) { restart(li) },
		"restart follower": func(li int, _ *Store[V]) { restart(other(li)) },
		"restart all":      func(int, *Store[V]) { restart(every...) },
		"transfer": func(_ int, l *Store[V]) {
			ctx := ctxShort()
			_ = l.TransferLeadership(ctx)
			prompt(t, ctx, "TransferLeadership")
		},
		"snapshot": func(int, *Store[V]) { _ = c.all()[rand.IntN(n)].r.Snapshot().Error() },
		"wipe": func(int, *Store[V]) {
			// Lost disks are only survivable while a majority has theirs: wait
			// until the new node is back before anything else goes wrong.
			i := rand.IntN(n)
			calm()
			s := c.wipe(i)
			attend(i, s)
			if err := s.Ready(ctxT(t, 25*time.Second)); err != nil {
				t.Errorf("wiped node %d did not come back: %v%s", i, err, c.describe())
			}
		},
		"remove and add": func(li int, l *Store[V]) {
			i := other(li)
			ctx := ctxShort()
			err := l.RemovePeer(ctx, addr(i)) // after an error it may still happen
			prompt(t, ctx, "RemovePeer")
			if err == nil && rand.IntN(2) == 0 {
				_ = l.TransferLeadership(ctxShort())
				calm()
				isMember(t, c, i, false)
			}
			time.Sleep(rand.N(300 * time.Millisecond))
			// Add it while the leader reaches nobody but it, which is a majority
			// in a cluster of 3 only. Another leader takes over then.
			if li, l := c.leaderWithin(time.Second); l != nil && li != i && c.boot == nil && rand.IntN(3) > 0 {
				leader, added := raft.ServerAddress(addr(li)), raft.ServerAddress(addr(i))
				c.net.isolate(leader)
				c.net.set(func() {
					delete(c.net.cut, [2]raft.ServerAddress{leader, added})
					delete(c.net.cut, [2]raft.ServerAddress{added, leader})
				})
				for range 4 {
					ctx, cancel := context.WithTimeout(bg, 20*time.Millisecond)
					err := l.AddPeer(ctx, addr(i), c.cfg.Peers[addr(i)])
					prompt(t, ctx, "AddPeer")
					cancel()
					if err == nil {
						time.Sleep(3 * c.cfg.Heartbeat) // until others may have elected one
						calm()
						isMember(t, c, i, true)
						break
					}
				}
			}
			calm()
			allMembers(t, c)
			if err := c.all()[i].Ready(ctxT(t, 25*time.Second)); err != nil {
				t.Errorf("node %d did not catch up after it was added: %v", i, err)
			}
		},
	}
	maps.Copy(all, faults)
	names := slices.Sorted(maps.Keys(all))
	worst := time.Duration(0)
	for end := time.Now().Add(*chaosFor); time.Now().Before(end) && !t.Failed(); {
		li, l := c.leaderWithin(time.Second)
		if l == nil { // the faults left in place add up to no majority
			calm()
			healed := time.Now()
			if li, l = c.leaderWithin(25 * time.Second); l == nil {
				t.Error("no leader 25s after the faults ended", c.describe())
				break
			}
			worst = max(worst, time.Since(healed))
		}
		f := names[rand.IntN(len(names))]
		count[f]++
		all[f](li, l)
		time.Sleep(rand.N(500 * time.Millisecond))
		if rand.IntN(3) > 0 {
			calm()
			time.Sleep(rand.N(200 * time.Millisecond))
		}
	}
	ended := time.Now()
	calm()
	c.leader()
	close(stop)
	load.Wait()
	idle := time.Since(ended)
	c.converge()
	settled := time.Since(ended)
	// The locks that were left behind end too, and are not to do so below.
	for end := time.Now().Add(20 * time.Second); c.boot != nil; time.Sleep(10 * time.Millisecond) {
		_, l := c.leader()
		l.mu.Lock()
		left := len(l.sessions) + len(l.owner)
		l.mu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d sessions and locks are left", left)
		}
	}
	final := c.converge()
	if n := len(final["lock"]); n > 0 {
		t.Errorf("%d locks without an owner", n)
	}
	defer func() {
		t.Logf("clients: %d ops ok, %d unknown; %d locks taken, %d sessions", clientOK.Load(), clientUnknown.Load(), locks.locked.Load(), locks.ended.Load())
	}()
	for i, s := range c.all() { // what readers see is what the encoded state says
		for kind, m := range final {
			vals, err := s.List(bg, kind)
			if err != nil || len(vals) != len(m) {
				t.Errorf("node %d %s: %d values, want %d (%v)", i, kind, len(vals), len(m), err)
			}
		}
		for j, w := range append(watches[i], outside...) {
			kind := kinds[j%len(kinds)]
			want, _ := s.List(bg, kind)
			same := false
			for end := time.Now().Add(10 * time.Second); !same && time.Now().Before(end); time.Sleep(time.Millisecond) {
				w.mu.Lock()
				same = maps.Equal(w.seen, want)
				w.mu.Unlock()
			}
			if !same {
				t.Errorf("node %d: the watcher of %s (coalesced %v) ended with %v, the store has %v", w.node, kind, w.coalesced, w.seen, want)
			}
		}
		if tick, _, _ := s.Get(bg, "clock", "c"); int64(tick.N) < 1+moves.Load() || int64(tick.N) > 1+moves.Load()+unsure.Load() {
			t.Errorf("node %d: the clock is at %d after %d ticks and %d of unknown outcome", i, tick.N, moves.Load(), unsure.Load())
		}
	}
	if client != nil {
		_ = client.Close()
	}
	for _, s := range c.all() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}
	wg.Wait()

	allowed := 10 * time.Millisecond // the observer has to wake up
	if c.boot != nil || count["disk hangs"]+count["all disks hang"] > 0 {
		// Raft itself does not notice then. See checkLead.
		allowed = c.cfg.Heartbeat
	}
	slices.SortFunc(terms, func(a, b term) int { return a.start.Compare(b.start) })
	for i := 1; i < len(terms); i++ {
		if over := terms[i-1].end.Sub(terms[i].start); over > allowed {
			t.Errorf("node %d still led for %v after node %d took over", terms[i-1].node, over, terms[i].node)
		}
	}
	checks <- struct{}{}
	defer func() { <-checks }()
	checking := time.Now()
	res, _ := porcupine.CheckOperationsVerbose(model.ToModel(), hist, 40*time.Second)
	t.Logf("%d ops ok, %d unknown, %d refused; %d transfers, %d totals; %d bad, %d large; %d terms; faults %v; slowest recovery %v; load ended in %v, settled in %v; check %v in %v",
		okOps.Load(), unknown.Load(), refused.Load(), moves.Load(), sums.Load(), bad.Load(), big.Load(), len(terms), count, worst, idle, settled, res, time.Since(checking))
	if res != porcupine.Ok {
		t.Errorf("history is not linearizable: %v", res)
	}
}

// describe tells what every node knows, to find out why there is no leader.
func (c *simCluster[T]) describe() string {
	var b strings.Builder
	for i, s := range c.all() {
		fmt.Fprintf(&b, "\nnode %d: %v in term %d, applied %d of %d, err %v, members", i, s.r.State(), s.r.CurrentTerm(), s.r.AppliedIndex(), s.r.LastIndex(), s.Err())
		for _, m := range s.members() {
			current := ""
			for _, o := range c.all() {
				if o.addr == m.Address {
					current = " (runs)"
				}
			}
			fmt.Fprintf(&b, " %s%s", m.ID, current)
		}
	}
	return b.String()
}

func ctxShort() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	time.AfterFunc(time.Second, cancel)
	return ctx
}

// One link that fails in one direction leaves a majority that can talk.
func TestOneWayLinkFailure(t *testing.T) {
	for a := range 3 {
		for b := range 3 {
			if a == b {
				continue
			}
			t.Run(fmt.Sprintf("offset %d to %d", a, b), func(t *testing.T) {
				t.Parallel()
				c := newSim(t, 3, none(), Config{})
				li, _ := c.leader() // 0 is the leader below
				p, q := raft.ServerAddress(addr((li+a)%3)), raft.ServerAddress(addr((li+b)%3))
				c.net.set(func() { c.net.cut[[2]raft.ServerAddress{p, q}] = true })
				ok, bad, gap, terms := 0, 0, time.Duration(0), map[uint64]bool{}
				last := time.Now()
				for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
					_, l := c.leaderWithin(10 * time.Millisecond)
					if l == nil {
						bad++
						continue
					}
					terms[l.r.CurrentTerm()] = true
					ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
					if _, err := l.Set(ctx, "k", "a", V{N: ok}); err != nil {
						bad++
					} else {
						ok++
						gap = max(gap, time.Since(last))
						last = time.Now()
					}
					cancel()
				}
				gap = max(gap, time.Since(last))
				t.Logf("%d writes, %d failed, longest gap %v, %d terms", ok, bad, gap.Round(time.Millisecond), len(terms))
				if gap > 2*time.Second {
					t.Error("unavailable although a majority can talk")
				}
			})
		}
	}
}
