package raft

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/storetest"
)

func (c *simCluster[T]) dial(errs ...error) *Client[V] {
	cc := ClientConfig{TLS: c.tls, Codec: c.cfg.Codec, Errors: errs}
	for _, p := range c.cfg.Peers {
		cc.Peers = append(cc.Peers, p)
	}
	return dial(c.t, cc)
}

func dial(t testing.TB, cc ClientConfig) *Client[V] {
	s, err := Dial[V](cc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// smaller makes up for the two events that a client can hold besides the
// buffer. It delivers them, too, before it reports an overflow.
type smaller struct{ store.Store[V] }

func (s smaller) Watch(ctx context.Context, kind string, opts ...store.WatchOption[V]) (<-chan *store.Event[V], error) {
	return s.Store.Watch(ctx, kind, append(opts, func(c *store.WatchCfg[V]) { c.BufferSize -= 2 })...)
}

func TestClientConformance(t *testing.T) {
	t.Parallel()
	fast := Config{Heartbeat: 50 * time.Millisecond, Errors: []error{storetest.ErrInvalid}}
	mk := func(t *testing.T, o store.StoreOptions[V]) store.Store[V] {
		c, _ := newTCP(t, 1, nil, fast, o)
		s := c.dial(storetest.ErrInvalid)
		if strings.HasSuffix(t.Name(), "WatchOverflowIsSignalled") {
			return smaller{s}
		}
		return s
	}
	cfg := storetest.Config{
		New:            func(t *testing.T) store.Store[V] { return mk(t, none()) },
		NewWithOptions: func(t *testing.T, o store.StoreOptions[V]) store.Store[V] { return mk(t, o) },
		NewShared: func(t *testing.T) (store.Store[V], store.Store[V]) {
			c, _ := newTCP(t, 1, nil, fast, none())
			return c.dial(), c.dial()
		},
		SettleDelay: 150 * time.Millisecond,
	}
	storetest.Run(t, cfg)
	t.Run("Coalescing", func(t *testing.T) { storetest.RunCoalescing(t, cfg) })
}

func TestClientFollowsTheLeader(t *testing.T) {
	t.Parallel()
	c, _ := newTCP(t, 3, nil, Config{Heartbeat: 200 * time.Millisecond}, none())
	ctx := ctxT(t, 60*time.Second)
	fi, _ := c.follower()
	// It is told of one member only, which does not lead.
	s := dial(t, ClientConfig{Peers: []string{c.cfg.Peers[addr(fi)]}})
	ch, err := s.Watch(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		for { // the outcome is unknown if the leader went away meanwhile
			_, err := s.Set(ctx, "k", "a", V{N: i})
			if err == nil {
				break
			}
			if !errors.Is(err, ErrUncertain) {
				t.Fatal(err)
			}
		}
		if v, ok, err := s.Get(ctx, "k", "a"); err != nil || !ok || v.N != i {
			t.Fatal(v, ok, err)
		}
		for n := -1; n < i; {
			select {
			case ev := <-ch:
				if ev.EventType == store.EventTypeError || ev.Object.N <= n {
					t.Fatalf("%+v after %d", ev, n)
				}
				n = ev.Object.N
			case <-ctx.Done():
				t.Fatal("no event for", i)
			}
		}
		li, l := c.leader()
		if i%2 == 0 {
			if err := l.TransferLeadership(ctx); err != nil {
				t.Fatal(err)
			}
			continue
		}
		start := time.Now()
		_ = l.Close()
		if _, err := s.Count(ctx, "k"); err != nil {
			t.Fatal(err)
		}
		t.Logf("read from another leader %v after the last one stopped", time.Since(start))
		c.start(li)
		c.converge()
	}
}

// offline makes changes while the client cannot connect.
func offline(p *proxy, f func()) {
	p.set(func() { p.cut = true })
	p.drop()
	f()
	p.heal()
}

func TestClientWatchCatchesUp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts []store.WatchOption[V]
		want []string
	}{
		{"all", nil, []string{"update b 2 false", "create d 4 false", "delete a 1 false", "update c 5 false"}},
		{"with replay", []store.WatchOption[V]{store.WithInitialReplay[V]()}, []string{"create a 1 true", "create b 1 true", "create c 1 true", "update b 2 false", "create d 4 false", "delete a 1 false", "update c 5 false"}},
		{"deletes", []store.WatchOption[V]{store.WithEventTypes[V](store.EventTypeDelete)}, []string{"delete a 1 false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, ps := newTCP(t, 1, nil, Config{}, none())
			_, l := c.leader()
			ctx := ctxT(t, 30*time.Second)
			if err := l.SetMany(ctx, "k", map[string]V{"a": {N: 1}, "b": {N: 1}, "c": {N: 1}}); err != nil {
				t.Fatal(err)
			}
			ch, err := c.dial().Watch(ctx, "k", tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			read := func(n int) {
				for range n {
					select {
					case ev := <-ch:
						if ev == nil {
							t.Fatal("the watch ended")
						}
						got[fmt.Sprintf("%s %s %d %v", ev.EventType, ev.Name, ev.Object.N, ev.Replay)] = true
						ev.Object.N = 100 // the consumer may
					case <-time.After(10 * time.Second):
						t.Fatalf("got only %v", got)
					}
				}
			}
			read(max(0, len(tc.want)-4))
			offline(ps[0], func() {
				_, _ = l.Set(ctx, "k", "b", V{N: 2})
				_, _ = l.Set(ctx, "k", "d", V{N: 3})
				_, _ = l.Set(ctx, "k", "d", V{N: 4})
				_, _ = l.Set(ctx, "k", "e", V{}) // comes and goes
				_, _, _ = l.Delete(ctx, "k", "e")
				_, _, _ = l.Delete(ctx, "k", "a")
			})
			if len(tc.want) == 1 {
				read(1)
			} else {
				read(3)
			}
			if _, err := l.Set(ctx, "k", "c", V{N: 5}); err != nil {
				t.Fatal(err)
			}
			if len(tc.want) > 1 {
				read(1)
			}
			want := map[string]bool{}
			for _, w := range tc.want {
				want[w] = true
			}
			if !maps.Equal(got, want) {
				t.Errorf("got  %v\nwant %v", got, want)
			}
			select {
			case ev := <-ch:
				t.Errorf("one more event: %+v", ev)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

func TestClientOutcomes(t *testing.T) {
	t.Parallel()
	c, ps := newTCP(t, 1, nil, Config{MaxEntry: 1 << 10}, none())
	_, l := c.leader()
	ctx := ctxT(t, 60*time.Second)
	s, p := c.dial(), ps[0]
	if _, err := s.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	short := func() context.Context { return ctxT(t, 300*time.Millisecond) }
	never := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUncertain) {
			t.Errorf("%s: %v", what, err)
		}
	}
	unsure := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrUncertain) {
			t.Errorf("%s: %v", what, err)
		}
	}

	offline(p, func() {
		time.Sleep(50 * time.Millisecond) // until the client knows
		_, err := s.Set(short(), "k", "a", V{N: 2})
		never("a write that was not sent", err)
		_, _, err = s.Get(short(), "k", "a")
		never("a read", err)
	})
	if v, _, err := s.Get(ctx, "k", "a"); err != nil || v.N != 1 {
		t.Fatal(v, err)
	}
	p.set(func() { p.stall = true })
	_, err := s.Set(short(), "k", "a", V{N: 3})
	unsure("a write without an answer", err)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Error("the error of the context is missing:", err)
	}
	_, err = s.SetFn(short(), "k", "a", func(v V) (V, error) { return v, nil })
	never("SetFn that could not read", err)

	// The connection breaks under a write, and under a read, which starts over.
	time.AfterFunc(200*time.Millisecond, func() { p.drop(); p.heal() })
	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := s.Count(ctx, "k"); err != nil {
			t.Error("read:", err)
		}
	})
	_, err = s.Set(ctx, "k", "b", V{N: 4})
	unsure("a write whose connection broke", err)
	wg.Wait()

	// It does not take the errors of the caller for its own.
	for _, own := range []error{ErrNotLeader, ErrUncertain, errRefuse} {
		runs := 0
		_, err := s.SetFn(ctx, "k", "a", func(v V) (V, error) { runs++; return v, own })
		if err != own || runs != 1 {
			t.Errorf("%v after %d runs, want %v", err, runs, own)
		}
	}
	for _, n := range []int{2 << 10, 4 << 20} { // refused by the store, and before
		if _, err := s.Set(ctx, "k", "big", V{Name: strings.Repeat("x", n)}); !errors.Is(err, ErrTooLarge) || errors.Is(err, ErrUncertain) {
			t.Errorf("%d bytes: %v", n, err)
		}
	}
	if _, ok, _ := l.Get(ctx, "k", "big"); ok {
		t.Error("written")
	}
}

// A connection that is dead without a sign is noticed, and so is one that a
// watch waits on.
func TestClientSilentConnection(t *testing.T) {
	t.Parallel()
	c, ps := newTCP(t, 1, nil, Config{}, none())
	_, l := c.leader()
	ctx := ctxT(t, 60*time.Second)
	s := c.dial()
	ch, err := s.Watch(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	ps[0].silence()
	start := time.Now()
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	if v, _, err := s.Get(ctx, "k", "a"); err != nil || v.N != 1 {
		t.Fatal(v, err)
	}
	read := time.Since(start)
	if ev := <-ch; ev == nil || ev.Object.N != 1 {
		t.Fatalf("%+v", ev)
	}
	t.Logf("read after %v, event after %v", read, time.Since(start))
	if time.Since(start) > 10*time.Second {
		t.Error("too slow")
	}
}

func TestClientRoles(t *testing.T) {
	t.Parallel()
	member, outsider := selfSigned(t), selfSigned(t)
	both := member.Clone()
	both.ClientCAs = member.ClientCAs.Clone()
	for _, cert := range outsider.Certificates {
		x, err := certOf(cert)
		if err != nil {
			t.Fatal(err)
		}
		both.ClientCAs.AddCert(x)
	}
	outsider.RootCAs = member.RootCAs
	own, _ := certOf(member.Certificates[0])
	cfg := Config{Allow: func(r Role, cs tls.ConnectionState) error {
		if r == RoleMember && !cs.PeerCertificates[0].Equal(own) {
			return errors.New("not a member")
		}
		return nil
	}}
	c, _ := newTCP(t, 3, both, cfg, none())
	_, l := c.leader()
	ctx := ctxT(t, 30*time.Second)
	var hosts []string
	for _, h := range c.cfg.Peers {
		hosts = append(hosts, h)
	}
	s := dial(t, ClientConfig{Peers: hosts, TLS: outsider})
	if _, err := s.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal("client:", err)
	}
	for name, cc := range map[string]struct {
		tls *tls.Config
		ok  bool
	}{"member": {member, true}, "client": {outsider, false}} {
		m := &mux{tls: cc.tls, conns: map[net.Conn]struct{}{}, idle: map[string][]idleConn{}}
		a, err := m.call(ctx, l.peerHosts[l.id], message{Op: "probe"})
		if (err == nil) != cc.ok {
			t.Errorf("a %s asks as a member: %+v %v", name, a, err)
		}
	}
	// One that no node accepts at all.
	s = dial(t, ClientConfig{Peers: hosts, TLS: selfSigned(t)})
	if _, err := s.Count(ctxT(t, 500*time.Millisecond), "k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Error("a stranger:", err)
	}

	if _, err := Open[V](Config{ID: "a", Peers: map[string]string{"a": "127.0.0.1:0"}, Dir: t.TempDir(), Allow: cfg.Allow}, none()); err == nil {
		t.Error("Allow without TLS")
	}
}

func TestClientClose(t *testing.T) {
	before := runtime.NumGoroutine()
	t.Run("", func(t *testing.T) {
		c, ps := newTCP(t, 1, nil, Config{}, none())
		c.leader()
		s := c.dial()
		ctx := ctxT(t, 30*time.Second)
		if _, err := s.Set(ctx, "k", "a", V{}); err != nil {
			t.Fatal(err)
		}
		idle, err := s.Watch(ctx, "k", store.WithInitialReplay[V]())
		if err != nil {
			t.Fatal(err)
		}
		waits, err := s.Watch(ctx, "k")
		if err != nil {
			t.Fatal(err)
		}
		ps[0].set(func() { ps[0].cut = true })
		ps[0].drop()
		time.Sleep(50 * time.Millisecond)
		done := make(chan error, 1)
		go func() { _, _, err := s.Get(ctx, "k", "a"); done <- err }()
		time.Sleep(50 * time.Millisecond)
		start := time.Now()
		_ = s.Close()
		if d := time.Since(start); d > time.Second {
			t.Errorf("Close took %v", d)
		}
		if err := <-done; !errors.Is(err, store.ErrClosed) {
			t.Error("a call that waited for a leader:", err)
		}
		if ev := <-waits; ev == nil || !errors.Is(ev.Err, store.ErrClosed) {
			t.Errorf("the watch ended with %+v", ev)
		}
		for range idle { // ends
		}
	})
	for range 100 {
		if runtime.NumGoroutine() <= before+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	b := make([]byte, 1<<16)
	t.Fatalf("%d goroutines, %d before\n%s", runtime.NumGoroutine(), before, b[:runtime.Stack(b, true)])
}

// Many callers share a connection.
func TestClientConnections(t *testing.T) {
	t.Parallel()
	c, ps := newTCP(t, 1, nil, Config{}, none())
	c.leader()
	before := ps[0].n.Load()
	ctx := ctxT(t, 30*time.Second)
	s := c.dial()
	if _, err := s.Set(ctx, "k", "a", V{}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 150 {
		wg.Go(func() {
			for range 10 {
				if _, err := s.SetFn(ctx, "k", "a", func(v V) (V, error) { v.Name = "b"; return v, nil }); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	n := ps[0].n.Load() - before
	t.Logf("%d connections", n)
	if n > 5 {
		t.Errorf("%d connections", n)
	}
}

// strict cannot decode some of what other versions write.
type strict struct{ codec.JSON }

func (c *strict) Unmarshal(b []byte, v any) error {
	if err := c.JSON.Unmarshal(b, v); err != nil {
		return err
	}
	if v.(*V).Name == "new" {
		return errPicky
	}
	return nil
}

func TestClientThatCannotDecode(t *testing.T) {
	t.Parallel()
	c, _ := newTCP(t, 1, nil, Config{}, none())
	_, l := c.leader()
	ctx := ctxT(t, 30*time.Second)
	s := dial(t, ClientConfig{Peers: []string{c.cfg.Peers[addr(0)]}, Codec: &strict{}})
	ch, err := s.Watch(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Set(ctx, "k", "a", V{Name: "new"}); err != nil {
		t.Fatal(err)
	}
	if ev := <-ch; ev == nil || !errors.Is(ev.Err, store.ErrDecode) {
		t.Errorf("%+v", ev)
	}
	if _, open := <-ch; open {
		t.Error("the watch goes on")
	}
	if _, err := s.Watch(ctx, "k"); !errors.Is(err, store.ErrDecode) {
		t.Error(err)
	}
}

func TestDialRejects(t *testing.T) {
	for _, peers := range [][]string{nil, {"host"}} {
		if _, err := Dial[V](ClientConfig{Peers: peers}); err == nil {
			t.Error("accepted", peers)
		}
	}
}

func certOf(c tls.Certificate) (*x509.Certificate, error) {
	return x509.ParseCertificate(c.Certificate[0])
}

// A client learns nothing of a node that has closed or failed, but that it has
// to look elsewhere: ErrClosed would mean the client itself.
func TestClientNeverSeesANodeClosed(t *testing.T) {
	t.Parallel()
	use := func(t *testing.T, s *Store[V], want error) {
		t.Helper()
		v, ctx := served[V]{s}, ctxT(t, 10*time.Second)
		_, _, get := v.Get(ctx, "k", "a")
		_, set := v.Set(ctx, "k", "a", V{})
		_, fn := v.SetFn(ctx, "k", "a", func(v V) (V, error) { return v, nil })
		_, _, del := v.Delete(ctx, "k", "a")
		_, watch := v.Watch(ctx, "k")
		for what, err := range map[string]error{"Get": get, "Set": set, "SetFn": fn, "SetMany": v.SetMany(ctx, "k", map[string]V{"a": {}}), "Delete": del, "Watch": watch} {
			if !errors.Is(err, want) || errors.Is(err, store.ErrClosed) {
				t.Errorf("%s: %v", what, err)
			}
		}
	}
	c := newSim(t, 3, none(), Config{})
	_, f := c.follower()
	use(t, f, ErrNotLeader)
	_, l := c.leader()

	// It starts to close while a watch waits for its turn.
	if err := l.ops.Acquire(context.Background(), exclusive); err != nil {
		t.Fatal(err)
	}
	waits := make(chan error, 1)
	go func() { _, err := (served[V]{l}).Watch(ctxT(t, 10*time.Second), "k"); waits <- err }()
	time.Sleep(100 * time.Millisecond)
	closed := make(chan struct{})
	go func() { _ = l.Close(); close(closed) }()
	time.Sleep(20 * time.Millisecond)
	l.ops.Release(exclusive)
	if err := <-waits; !errors.Is(err, ErrNotLeader) || errors.Is(err, store.ErrClosed) {
		t.Error("Watch of a closing node:", err)
	}
	<-closed

	_, l = c.leader()
	_ = l.backend.Close() // as at the end of Close, or after a failure
	ctx := ctxT(t, 10*time.Second)
	if _, err := (served[V]{l}).Watch(ctx, "k"); !errors.Is(err, ErrNotLeader) || errors.Is(err, store.ErrClosed) {
		t.Error("Watch:", err)
	}
	if _, _, err := (served[V]{l}).Get(ctx, "k", "a"); !errors.Is(err, ErrNotLeader) || errors.Is(err, store.ErrClosed) {
		t.Error("Get:", err)
	}
	// It cannot apply the write, but the others do.
	if _, err := (served[V]{l}).Set(ctx, "k", "a", V{N: 1}); !errors.Is(err, ErrUncertain) || errors.Is(err, store.ErrClosed) {
		t.Error("Set:", err)
	}
	use(t, l, ErrNotLeader) // failed by now
	_ = l.Close()
	use(t, l, ErrNotLeader)
}

func BenchmarkClient(b *testing.B) {
	c, _ := newTCP(b, 3, nil, Config{}, none())
	c.leader()
	ctx := context.Background()
	s := c.dial()
	if _, err := s.Set(ctx, "k", "a", V{Name: "a"}); err != nil {
		b.Fatal(err)
	}
	b.Run("Get", func(b *testing.B) {
		for b.Loop() {
			if _, _, err := s.Get(ctx, "k", "a"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Set", func(b *testing.B) {
		for i := 0; b.Loop(); i++ {
			if _, err := s.Set(ctx, "k", "a", V{N: i + 1}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Set/64", func(b *testing.B) {
		b.SetParallelism(max(1, 64/runtime.GOMAXPROCS(0)))
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := s.Set(ctx, "k", rand.Text(), V{N: 1}); err != nil {
					b.Error(err)
				}
			}
		})
	})
}
