package raft

import (
	"context"
	"crypto/tls"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
)

// proxy stands in front of one node and treats what the others send to it, and
// its answers, as a bad network would.
type proxy struct {
	net.Listener
	to string
	n  atomic.Int64 // connections so far

	mu      sync.Mutex
	conns   map[*link]struct{}
	cut     bool          // no new connections
	stall   bool          // nothing arrives, no connection ends
	delay   time.Duration // per chunk
	rate    int           // bytes per second and connection, if set
	reset   float64       // chance per chunk
	corrupt float64       // chance per chunk
	split   bool          // into small chunks
}

type link struct {
	a, b net.Conn
	dead atomic.Bool // stalled for good, as after a host has lost its power
}

func newProxy(t testing.TB, to string) *proxy {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{Listener: l, to: to, conns: map[*link]struct{}{}}
	t.Cleanup(func() { _ = l.Close(); p.drop() })
	go func() {
		for {
			a, err := l.Accept()
			if err != nil {
				return
			}
			p.n.Add(1)
			go p.serve(a)
		}
	}()
	return p
}

func (p *proxy) set(f func()) { p.mu.Lock(); f(); p.mu.Unlock() }

func (p *proxy) heal() {
	p.set(func() { p.cut, p.stall, p.delay, p.rate, p.reset, p.corrupt, p.split = false, false, 0, 0, 0, 0, false })
}

// silence makes the connections there are carry nothing any more, without an
// end or an error, as when a firewall between the nodes has restarted.
func (p *proxy) silence() {
	p.set(func() {
		for l := range p.conns {
			l.dead.Store(true)
		}
	})
}

// drop resets every connection.
func (p *proxy) drop() {
	p.set(func() {
		for l := range p.conns {
			_, _ = l.a.Close(), l.b.Close()
		}
	})
}

func (p *proxy) serve(a net.Conn) {
	p.mu.Lock()
	cut, slow := p.cut, p.rate > 0
	p.mu.Unlock()
	if cut {
		_ = a.Close()
		return
	}
	b, err := net.DialTimeout("tcp", p.to, time.Second)
	if err != nil {
		_ = a.Close()
		return
	}
	if slow { // or the buffers hide it
		_ = a.(*net.TCPConn).SetReadBuffer(64 << 10)
	}
	l := &link{a: a, b: b}
	p.set(func() { p.conns[l] = struct{}{} })
	var wg sync.WaitGroup
	wg.Go(func() { p.pump(l, a, b) })
	wg.Go(func() { p.pump(l, b, a) })
	wg.Wait()
	p.set(func() { delete(p.conns, l) })
}

func (p *proxy) pump(l *link, from, to net.Conn) {
	defer func() {
		_ = from.Close()
		if !l.dead.Load() { // the other side does not learn of it
			_ = to.Close()
		}
	}()
	buf := make([]byte, 16<<10)
	for {
		p.mu.Lock()
		size := len(buf)
		if p.split {
			size = 1 + rand.IntN(64)
		}
		p.mu.Unlock()
		n, err := from.Read(buf[:size])
		for {
			p.mu.Lock()
			hold := p.stall || l.dead.Load()
			p.mu.Unlock()
			if !hold {
				break
			}
			if err != nil {
				return
			}
			if l.dead.Load() { // swallow what comes, until that side gives up
				_, err = from.Read(buf)
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
		p.mu.Lock()
		d, rate, reset, corrupt := p.delay, p.rate, rand.Float64() < p.reset, rand.Float64() < p.corrupt
		p.mu.Unlock()
		if d > 0 {
			time.Sleep(rand.N(d))
		}
		if rate > 0 {
			time.Sleep(time.Duration(n) * time.Second / time.Duration(rate))
		}
		if n > 0 && corrupt {
			buf[rand.IntN(n)] ^= 1 << rand.IntN(8)
		}
		if reset {
			n = rand.IntN(n + 1) // a part still gets there
			err = net.ErrClosed
		}
		if _, werr := to.Write(buf[:n]); werr != nil || err != nil {
			return
		}
	}
}

// newTCP is a cluster over TCP with files, each node behind a proxy.
func newTCP(t *testing.T, n int, tc *tls.Config, cfg Config, o store.StoreOptions[V]) (*simCluster[V], []*proxy) {
	dir, binds := t.TempDir(), ports(t, n)
	c := &simCluster[V]{t: t, net: newSimNet(), nodes: make([]*Store[V], n), cfg: cfg}
	c.cfg.Peers = map[string]string{}
	var ps []*proxy
	for i := range n {
		p := newProxy(t, binds[addr(i)])
		ps = append(ps, p)
		c.cfg.Peers[addr(i)] = p.Addr().String()
	}
	where := func(i int) string { return filepath.Join(dir, addr(i)) }
	c.boot = func(i int) (*Store[V], error) {
		cfg := c.cfg
		cfg.ID, cfg.Dir, cfg.Bind, cfg.TLS = addr(i), where(i), binds[addr(i)], tc
		return Open[V](cfg, o)
	}
	c.erase = func(i int) {
		if err := os.RemoveAll(where(i)); err != nil {
			t.Error(err)
		}
	}
	c.calm = func() {
		for _, p := range ps {
			p.heal()
		}
	}
	for i := range n {
		c.start(i)
	}
	t.Cleanup(func() {
		c.heal()
		for _, s := range c.all() {
			_ = s.Close()
		}
	})
	return c, ps
}

// A follower behind a slow link has to catch up, however much it missed and
// however large the entries are. Raft would send 64 entries at once and give up
// after 10 seconds, here one, over and over.
func TestSlowLink(t *testing.T) {
	for _, tc := range []struct {
		name               string
		entries, size, bps int
	}{
		{"many", 24, 1, 4 << 20},
		{"large", 1, 16, 2 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := ctxT(t, 40*time.Second)
			c, ps := newTCP(t, 3, nil, Config{Heartbeat: time.Second, MaxEntry: 32 << 20, wait: time.Second}, none())
			_, l := c.leader()
			fi, f := c.follower()
			ps[fi].set(func() { ps[fi].cut = true })
			for n := 1; n > 0; time.Sleep(10 * time.Millisecond) { // some may just be starting
				ps[fi].drop()
				ps[fi].set(func() { n = len(ps[fi].conns) })
			}
			for i := range tc.entries {
				if err := l.SetMany(ctx, fmt.Sprint("k", i), sized(tc.size)); err != nil {
					t.Fatal(err)
				}
			}
			ps[fi].set(func() { ps[fi].cut, ps[fi].rate = false, tc.bps })
			want, start := l.applied(), time.Now()
			for f.applied() < want {
				if ctx.Err() != nil {
					t.Fatalf("stuck: entry %d of %d after %v", f.applied(), want, time.Since(start))
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Logf("caught up in %v", time.Since(start))
		})
	}
}

// The whole chaos test again, with nothing simulated but the bad network.
func TestChaosTCP(t *testing.T) {
	for run := range *chaosRuns {
		n, secure := 3+run/2%2*2, run%2 == 1
		t.Run(fmt.Sprintf("%d nodes, tls %v, %d", n, secure, run), func(t *testing.T) {
			t.Parallel()
			var tc *tls.Config
			if secure {
				tc = selfSigned(t)
			}
			cfg, o := chaosConfig(t, run)
			cfg.Heartbeat = 200 * time.Millisecond
			if cfg.most > 0 { // there are large values here
				cfg.most = 2 << 20
			}
			c, ps := newTCP(t, n, tc, cfg, o)
			one := func() *proxy { return ps[rand.IntN(n)] }
			lasting := func(f func(p *proxy)) fault {
				return func(int, *Store[V]) { p := one(); p.set(func() { f(p) }) }
			}
			faults := map[string]fault{
				"drop connections": func(int, *Store[V]) { one().drop() },
				"unreachable":      func(int, *Store[V]) { p := one(); p.set(func() { p.cut = true }); p.drop() },
				"leader cannot reach others": func(li int, _ *Store[V]) {
					for i, p := range ps {
						if i != li {
							p.set(func() { p.cut = true })
							p.drop()
						}
					}
				},
				"stall":   lasting(func(p *proxy) { p.stall = true }),
				"delay":   lasting(func(p *proxy) { p.delay = rand.N(30*time.Millisecond) + 1 }),
				"slow":    lasting(func(p *proxy) { p.rate = 256<<10 + rand.IntN(4<<20) }),
				"resets":  lasting(func(p *proxy) { p.reset = 0.05 }),
				"silence": func(int, *Store[V]) { one().silence() },
				"split":   lasting(func(p *proxy) { p.split = true }),
			}
			if secure { // which is what notices it
				faults["corrupt"] = lasting(func(p *proxy) { p.corrupt = 0.02 })
			}
			chaos(t, c, faults)
		})
	}
}

// All connections go silent at once; new ones work.
func TestSilentConnections(t *testing.T) {
	c, ps := newTCP(t, 3, nil, Config{Heartbeat: 500 * time.Millisecond}, none())
	ctx := ctxT(t, 90*time.Second)
	for i := range 3 {
		_, l := c.leader()
		if _, err := l.Set(ctx, "k", "a", V{N: i}); err != nil {
			t.Fatal(err)
		}
		c.converge()
		start := time.Now()
		for _, p := range ps {
			p.silence()
		}
		for {
			if _, l := c.leaderWithin(time.Second); l != nil {
				if _, err := l.Set(ctxShort(), "k", "b", V{N: rand.Int()}); err == nil {
					break
				}
			}
			if ctx.Err() != nil {
				t.Fatal("no write succeeds")
			}
		}
		wrote := time.Since(start)
		_, l = c.leader()
		if err := l.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		synced := time.Since(start)
		if synced > 8*time.Second {
			t.Errorf("the leader could not confirm for %v", synced)
		}
		for _, s := range c.all() {
			if err := s.Ready(ctx); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("first write after %v, first Sync after %v, all nodes up to date after %v", wrote.Round(time.Millisecond), synced.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
	}
}

// Sync must not cost a connection each time: they add up in the kernel, and in
// every firewall on the way.
func TestSyncReusesConnections(t *testing.T) {
	c, ps := newTCP(t, 3, nil, Config{}, none())
	li, _ := c.leader()
	c.converge()
	syncs := func(what string, most int64) {
		var before, after, ok, all int64
		for _, p := range ps {
			before += p.n.Load()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		var good, tries atomic.Int64
		for _, s := range c.all() {
			for range 8 {
				wg.Go(func() {
					for ctx.Err() == nil {
						tries.Add(1)
						if s.Sync(ctx) == nil {
							good.Add(1)
						}
						time.Sleep(time.Millisecond)
					}
				})
			}
		}
		wg.Wait()
		ok, all = good.Load(), tries.Load()
		for _, p := range ps {
			after += p.n.Load()
		}
		t.Logf("%s: %d of %d syncs worked, %d connections", what, ok, all, after-before)
		if after-before > most || ok < 500 {
			t.Errorf("want at most %d connections", most)
		}
	}
	syncs("all nodes up", 10)
	slow := ps[(li+2)%3]
	slow.set(func() { slow.delay = 10 * time.Millisecond }) // always answers last
	syncs("one follower slow", 10)
	slow.heal()
	_ = c.all()[(li+1)%3].Close()
	syncs("one follower down", 150)
}
