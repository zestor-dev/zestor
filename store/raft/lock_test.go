package raft

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/storetest"
)

func newSession(t testing.TB, c *Client[V], ttl time.Duration) *Session[V] {
	t.Helper()
	s, err := c.Session(context.Background(), ttl)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// What a session does depends on its entries in the log alone, also if they
// arrive twice, late, or after a snapshot.
func TestSessionEntries(t *testing.T) {
	s := replica()
	defer func() { _ = s.backend.Close() }()
	index := uint64(0)
	apply := func(c command) result[V] {
		t.Helper()
		index++
		return fsm[V]{s}.Apply(&raft.Log{Index: index, Term: 1, Data: c.encode()}).(result[V])
	}
	lock := func(k string, n int) op { return op{Kind: "k", Key: k, Raw: []byte(fmt.Sprintf(`{"n":%d}`, n))} }
	unlock := func(k string) op { return op{Kind: "k", Key: k, Del: true} }
	run := func(id, seq uint64, ops ...op) string {
		t.Helper()
		res := apply(command{Session: id, Seq: seq, Ops: ops})
		if res.err != nil {
			return res.err.Error()
		}
		return fmt.Sprint(res.codes)
	}
	has := func(want string) {
		t.Helper()
		got := ""
		for _, k := range []string{"a", "b", "c", "plain"} {
			if v, ok, _ := s.Get(context.Background(), "k", k); ok {
				got += fmt.Sprintf("%s=%d/%d ", k, v.N, s.owner[id{"k", k}])
			}
		}
		if strings.TrimSpace(got) != want {
			t.Errorf("the store has %q, want %q", got, want)
		}
		if len(s.owner) != strings.Count(want, "/")-strings.Count(want, "/0") {
			t.Errorf("owners %v", s.owner)
		}
	}
	expect := func(got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
	apply(command{Ops: []op{lock("plain", 9)}})
	x, y := apply(command{Open: time.Second}).index, apply(command{Open: time.Minute}).index

	expect(run(x, 1, lock("a", 1), lock("b", 1), lock("plain", 1)), fmt.Sprint([]byte{acquired, acquired, notDone}))
	expect(run(y, 1, lock("a", 2), unlock("b"), lock("c", 2)), fmt.Sprint([]byte{notDone, notDone, acquired}))
	has("a=1/2 b=1/2 c=2/3 plain=9/0")
	// The same batch again has the same outcome, whatever happened since.
	expect(run(x, 2, unlock("a")), fmt.Sprint([]byte{released}))
	expect(run(y, 1, lock("a", 2), unlock("b"), lock("c", 2)), fmt.Sprint([]byte{notDone, notDone, acquired}))
	has("b=1/2 c=2/3 plain=9/0")
	// A late one does nothing.
	expect(run(x, 3, lock("a", 3)), fmt.Sprint([]byte{acquired}))
	expect(run(x, 2, unlock("a")), ErrUncertain.Error())
	has("a=3/2 b=1/2 c=2/3 plain=9/0")
	// Several operations on a key, and one that was refused.
	expect(run(x, 4, unlock("a"), lock("a", 4), lock("a", 5), op{}, unlock("b"), unlock("b")), fmt.Sprint([]byte{released, acquired, kept, notDone, released, notDone}))
	expect(run(y, 2, lock("b", 1), unlock("b")), fmt.Sprint([]byte{acquired, released}))
	has("a=5/2 c=2/3 plain=9/0")
	// Nobody else writes to a lock, and then nothing of the write happens.
	for _, o := range []op{lock("a", 6), unlock("a")} {
		if res := apply(command{Ops: []op{lock("plain", 6), o}}); !errors.Is(res.err, ErrLocked) {
			t.Error(res.err)
		}
	}
	has("a=5/2 c=2/3 plain=9/0")

	// A snapshot has all of it.
	sn, _ := fsm[V]{s}.Snapshot()
	var sink memSink
	if err := sn.Persist(&sink); err != nil {
		t.Fatal(err)
	}
	first := s
	s = replica()
	defer func() { _ = s.backend.Close() }()
	if err := (fsm[V]{s}).Restore(io.NopCloser(&sink.Buffer)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first.locks(), s.locks()) {
		t.Errorf("%v\n%v", first.locks(), s.locks())
	}
	expect(run(x, 4, lock("zzz", 1)), fmt.Sprint([]byte{released, acquired, kept, notDone, released, notDone}))

	apply(command{End: []uint64{x, 99}})
	has("c=2/3 plain=9/0")
	expect(run(x, 5, lock("a", 1)), ErrSessionEnded.Error())
	apply(command{End: []uint64{x, y}})
	has("plain=9/0")
	if len(s.sessions) != 0 {
		t.Error("sessions left")
	}
}

// locks is what is replicated of them.
func (s *Store[T]) locks() [2]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return [2]any{maps.Clone(s.owner), s.savedSessions()}
}

func TestLocks(t *testing.T) {
	t.Parallel()
	o := none()
	o.ValidateFns = map[string]store.ValidateFunc[V]{"checked": func(v V) error {
		if v.N < 0 {
			return fmt.Errorf("%w: negative", storetest.ErrInvalid)
		}
		return nil
	}}
	c, _ := newTCP(t, 3, nil, Config{Heartbeat: 200 * time.Millisecond, MaxEntry: 4 << 10, Errors: []error{storetest.ErrInvalid}}, o)
	_, l := c.leader()
	ctx := ctxT(t, 60*time.Second)
	one, two := c.dial(storetest.ErrInvalid), c.dial()
	a, b := newSession(t, one, 4*time.Second), newSession(t, two, 4*time.Second)
	events, err := two.Watch(ctx, "k", store.WithCoalescing[V]())
	if err != nil {
		t.Fatal(err)
	}
	try := func(s *Session[V], key string, n int, want bool) {
		t.Helper()
		if ok, err := s.TryLock(ctx, "k", key, V{N: n}); err != nil || ok != want {
			t.Errorf("TryLock(%s, %d) = %v, %v", key, n, ok, err)
		}
	}
	event := func(want string) {
		t.Helper()
		select {
		case ev := <-events:
			if got := fmt.Sprintf("%s %s %d", ev.EventType, ev.Name, ev.Object.N); got != want {
				t.Errorf("event %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatal("no event, want", want)
		}
	}
	try(a, "x", 1, true)
	event("create x 1")
	try(b, "x", 2, false)
	try(a, "x", 3, true)
	event("update x 3")
	if v, ok, err := two.Get(ctx, "k", "x"); v.N != 3 || !ok || err != nil {
		t.Error(v, ok, err)
	}
	if ok, err := b.Unlock(ctx, "k", "x"); ok || err != nil {
		t.Error("unlocked the lock of another:", ok, err)
	}
	// Any other write is refused, on the leader and through a client.
	for _, s := range []store.Store[V]{l, one} {
		_, set := s.Set(ctx, "k", "x", V{})
		_, fn := s.SetFn(ctx, "k", "x", func(v V) (V, error) { v.N++; return v, nil })
		_, _, del := s.Delete(ctx, "k", "x")
		for what, err := range map[string]error{"Set": set, "SetFn": fn, "Delete": del, "SetMany": s.SetMany(ctx, "k", map[string]V{"x": {}, "other": {}})} {
			if !errors.Is(err, ErrLocked) {
				t.Errorf("%T %s: %v", s, what, err)
			}
		}
	}
	if ok, err := a.Unlock(ctx, "k", "x"); !ok || err != nil {
		t.Error(ok, err)
	}
	event("delete x 3")
	try(b, "x", 4, true)
	event("create x 4")

	// One bad operation does not hurt the others in its batch.
	var wg sync.WaitGroup
	var got atomic.Int64
	for i := range 300 {
		wg.Go(func() {
			if ok, err := a.TryLock(ctx, "many", fmt.Sprint(i), V{Name: strings.Repeat("x", 200)}); err != nil || !ok {
				t.Errorf("%d: %v, %v", i, ok, err)
			}
			got.Add(1)
		})
	}
	wg.Go(func() {
		if ok, err := a.TryLock(ctx, "checked", "x", V{N: -1}); ok || !errors.Is(err, storetest.ErrInvalid) {
			t.Error("validator:", ok, err)
		}
	})
	for _, n := range []int{5 << 10, 3 << 20} {
		wg.Go(func() {
			if ok, err := a.TryLock(ctx, "k", "big", V{Name: strings.Repeat("x", n)}); ok || !errors.Is(err, ErrTooLarge) {
				t.Error("large:", ok, err)
			}
		})
	}
	wg.Wait()
	if n, _ := one.Count(ctx, "many"); n != 300 {
		t.Errorf("%d locks", n)
	}
	for _, f := range []func(ctx context.Context, kind, key string) (bool, error){a.Unlock, func(ctx context.Context, kind, key string) (bool, error) { return a.TryLock(ctx, kind, key, V{}) }} {
		if _, err := f(ctx, "", "a"); !errors.Is(err, store.ErrKindRequired) {
			t.Error(err)
		}
		if _, err := f(ctx, "k", strings.Repeat("x", 1<<20)); !errors.Is(err, store.ErrNameTooLong) {
			t.Error(err)
		}
	}

	// The locks outlive the leader, and time does not run out meanwhile.
	li, _ := c.leader()
	_ = c.all()[li].Close()
	try(a, "x", 5, false)
	try(a, "y", 5, true)
	time.Sleep(5 * time.Second)
	if a.Context().Err() != nil || b.Context().Err() != nil {
		t.Error("a session ended:", context.Cause(a.Context()), context.Cause(b.Context()))
	}
	c.start(li)
	c.converge()
	if n, _ := one.Count(ctx, "many"); n != 300 {
		t.Errorf("%d locks", n)
	}

	if err := a.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := one.Count(ctx, "many"); n != 0 {
		t.Errorf("%d locks after Close", n)
	}
	try(b, "y", 1, true)
	if _, err := a.TryLock(ctx, "k", "z", V{}); !errors.Is(err, ErrSessionEnded) {
		t.Error(err)
	}
	if a.Context().Err() == nil {
		t.Error("the context goes on")
	}
	for _, ttl := range []time.Duration{0, time.Millisecond, 1000 * time.Hour} {
		if _, err := one.Session(ctx, ttl); err == nil {
			t.Error("accepted", ttl)
		}
	}
}

// A process that is gone loses its locks after the TTL, and not before its
// context has ended.
func TestLockExpires(t *testing.T) {
	t.Parallel()
	const ttl = 2 * time.Second
	for name, vanish := range map[string]func(c *Client[V], p *proxy, cancel, refuse func()){
		"closed":  func(c *Client[V], _ *proxy, _, _ func()) { _ = c.Close() },
		"ctx":     func(_ *Client[V], _ *proxy, cancel, _ func()) { cancel() },
		"cut off": func(_ *Client[V], p *proxy, _, refuse func()) { refuse(); p.drop() },
		"silent":  func(_ *Client[V], p *proxy, _, _ func()) { p.set(func() { p.stall = true }) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, ps := newTCP(t, 1, nil, Config{}, none())
			_, l := c.leader()
			p := newProxy(t, ps[0].to)
			one := dial(t, ClientConfig{Peers: []string{p.Addr().String()}})
			var refused atomic.Bool // it learns of addresses that bypass p
			tr := one.http.Transport.(tracer)
			dialer := tr.DialContext
			tr.DialContext = func(ctx context.Context, n, h string) (net.Conn, error) {
				if refused.Load() {
					return nil, errNet
				}
				return dialer(ctx, n, p.Addr().String())
			}
			ctx, cancel := context.WithCancel(ctxT(t, 30*time.Second))
			a, err := one.Session(ctx, ttl)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := a.TryLock(ctx, "k", "a", V{}); !ok || err != nil {
				t.Fatal(ok, err)
			}
			time.Sleep(2 * ttl) // it stays alive until then
			b := newSession(t, c.dial(), ttl)
			if ok, err := b.TryLock(ctxT(t, time.Second), "k", "a", V{}); ok || err != nil {
				t.Fatal(ok, err)
			}
			watch, err := l.Watch(context.Background(), "k")
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			vanish(one, p, cancel, func() { refused.Store(true) })
			<-a.Context().Done()
			ended := time.Now()
			if _, err := a.TryLock(context.Background(), "k", "b", V{}); !errors.Is(err, ErrSessionEnded) {
				t.Error(err)
			}
			if ev := <-watch; ev.EventType != store.EventTypeDelete {
				t.Errorf("%+v", ev)
			}
			free := time.Now()
			t.Logf("context ended after %v, lock free after %v", ended.Sub(start), free.Sub(start))
			// The end has to be stored, which can take seconds on a busy disk. See
			// TestSessionEndsOnTime.
			if free.Sub(ended) < ttl/8 || free.Sub(start) > 5*ttl {
				t.Error("too early or too late")
			}
			if ok, err := b.TryLock(ctxT(t, 5*time.Second), "k", "a", V{}); !ok || err != nil {
				t.Error(ok, err)
			}
		})
	}
}

// The leader ends a session when its time is over, without a disk in the way.
func TestSessionEndsOnTime(t *testing.T) {
	t.Parallel()
	c := newSim(t, 1, none(), Config{})
	_, l := c.leader()
	ctx := ctxT(t, 20*time.Second)
	for _, ttl := range []time.Duration{minTTL, 2500 * time.Millisecond} {
		start := time.Now()
		res := l.write(ctx, command{Open: ttl})
		if res.err != nil {
			t.Fatal(res.err)
		}
		opened := time.Now()
		for there := true; there; time.Sleep(time.Millisecond) {
			if ctx.Err() != nil {
				t.Fatal("it goes on")
			}
			l.mu.Lock()
			_, there = l.sessions[res.index]
			l.mu.Unlock()
		}
		if time.Since(start) < ttl || time.Since(opened) > ttl+700*time.Millisecond {
			t.Errorf("a TTL of %v lasted %v", ttl, time.Since(opened))
		}
	}
}

// Signs of life write nothing, however many locks there are.
func TestRenewalWritesNothing(t *testing.T) {
	t.Parallel()
	c, _ := newTCP(t, 1, nil, Config{}, none())
	_, l := c.leader()
	s := newSession(t, c.dial(), time.Second)
	var wg sync.WaitGroup
	for i := range 5000 {
		wg.Go(func() {
			if ok, err := s.TryLock(context.Background(), "k", fmt.Sprint(i), V{N: i}); !ok || err != nil {
				t.Error(ok, err)
			}
		})
	}
	wg.Wait()
	before := l.r.LastIndex()
	t.Logf("%d entries for 5000 locks", before)
	time.Sleep(3 * time.Second)
	if n := l.r.LastIndex(); n != before || s.Context().Err() != nil {
		t.Errorf("%d entries written while nothing happened, context %v", n-before, s.Context().Err())
	}
	if n, _ := l.Count(context.Background(), "k"); n != 5000 {
		t.Errorf("%d locks", n)
	}
}

// In the term in which it was decided, the end of a session stands.
func TestDecidedEndStands(t *testing.T) {
	t.Parallel()
	c := newSim(t, 1, none(), Config{})
	_, l := c.leader()
	ctx := ctxT(t, 20*time.Second)
	res := l.write(ctx, command{Open: time.Hour})
	if res.err != nil {
		t.Fatal(res.err)
	}
	if err := l.renew(ctx, res.index); err != nil {
		t.Fatal(err)
	}
	// Keep the entry from being written, once it is decided.
	if err := l.ops.Acquire(ctx, exclusive); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	l.sessions[res.index].until = time.Now()
	lead := l.lead
	l.mu.Unlock()
	if ids, _ := l.expired(lead); len(ids) != 1 {
		t.Fatal(ids)
	}
	if err := l.renew(ctx, res.index); !errors.Is(err, ErrSessionEnded) {
		t.Error("renewed:", err)
	}
	l.lost(lead) // and leads again, in the same term
	for l.leading() == nil {
		time.Sleep(time.Millisecond)
	}
	if err := l.renew(ctx, res.index); !errors.Is(err, ErrSessionEnded) {
		t.Error("renewed:", err)
	}
	if ids, _ := l.expired(lead); ids != nil {
		t.Error("decided by one that does not lead:", ids)
	}
	l.ops.Release(exclusive)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		l.mu.Lock()
		n := len(l.sessions)
		l.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the session is still there")
		}
	}
}

// If a call returns an error, its session does not keep the lock. Each worker
// uses its own key, and mostly does not wait for the answer.
func TestAbandonedLocks(t *testing.T) {
	t.Parallel()
	c, ps := newTCP(t, 3, nil, Config{}, none())
	c.leader()
	cl := c.dial()
	s := newSession(t, cl, 20*time.Second)
	stop := make(chan struct{})
	var wg, trouble sync.WaitGroup
	trouble.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(rand.N(100 * time.Millisecond)):
				ps[rand.IntN(3)].drop()
			}
		}
	})
	var mu sync.Mutex
	want := map[string]bool{}
	var failed atomic.Int64
	for i := range 40 {
		wg.Go(func() {
			key, has := fmt.Sprint(i), false
			for end := time.Now().Add(8 * time.Second); time.Now().Before(end); {
				ctx, cancel := context.WithTimeout(context.Background(), rand.N(20*time.Millisecond))
				if rand.IntN(2) == 0 {
					ok, err := s.TryLock(ctx, "k", key, V{N: rand.Int()})
					if err == nil && !ok {
						t.Error("the lock of nobody else was refused")
					}
					if err != nil && !errors.Is(err, context.DeadlineExceeded) {
						t.Error(err)
					}
					has = has || ok
				} else {
					ok, err := s.Unlock(ctx, "k", key)
					if err == nil && ok != has {
						t.Errorf("Unlock says %v, want %v", ok, has)
					}
					has = false
					if err != nil {
						failed.Add(1)
					}
				}
				cancel()
			}
			mu.Lock()
			want[key] = has
			mu.Unlock()
		})
	}
	wg.Wait()
	close(stop)
	trouble.Wait()
	ctx := ctxT(t, 15*time.Second)
	// Everything before this is done, and what it released goes before the next.
	for range 2 {
		if _, err := s.TryLock(ctx, "k", "last", V{}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := cl.List(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	for k, has := range want {
		if _, ok := got[k]; ok != has {
			t.Errorf("%s: locked %v, want %v", k, ok, has)
		}
	}
	t.Logf("%d batches, %d abandoned unlocks", s.seq, failed.Load())
}

// Two sessions never hold a lock at once, whatever happens to the nodes and the
// connections, and there is always somebody who gets it in the end.
func TestChaosLocks(t *testing.T) {
	for run := range *chaosRuns {
		t.Run(fmt.Sprint(run), func(t *testing.T) {
			t.Parallel()
			cfg := Config{Heartbeat: 150 * time.Millisecond, SnapshotThreshold: 100, SnapshotInterval: 50 * time.Millisecond, TrailingLogs: 20}
			c, ps := newTCP(t, 3, nil, cfg, none())
			c.leader()
			stop := make(chan struct{})
			var wg sync.WaitGroup
			r := &rivals{}
			for range 8 {
				cl := c.dial()
				wg.Go(func() { r.compete(t, cl, time.Duration(1000+rand.IntN(1500))*time.Millisecond, stop) })
			}
			cut := func(is ...int) {
				for _, i := range is {
					ps[i].set(func() { ps[i].cut = true })
					ps[i].drop()
				}
			}
			count := map[string]int{}
			for end := time.Now().Add(2 * *chaosFor); time.Now().Before(end) && !t.Failed(); {
				time.Sleep(rand.N(1500 * time.Millisecond))
				li, l := c.leader()
				other := (li + 1 + rand.IntN(2)) % 3
				what := []string{"restart leader", "restart follower", "transfer", "drop", "deaf leader", "nobody reaches the leader", "silence", "stall"}[rand.IntN(8)]
				count[what]++
				switch what {
				case "restart leader":
					_ = l.Close()
					c.start(li)
				case "restart follower":
					_ = c.all()[other].Close()
					c.start(other)
				case "transfer":
					_ = l.TransferLeadership(ctxShort())
				case "drop":
					for _, p := range ps {
						p.drop()
					}
				case "deaf leader": // but for the clients
					cut((li+1)%3, (li+2)%3)
				case "nobody reaches the leader":
					cut(li)
				case "silence":
					ps[li].silence()
				case "stall":
					ps[li].set(func() { ps[li].stall = true })
				}
				time.Sleep(rand.N(1500 * time.Millisecond))
				c.heal()
			}
			c.heal()
			close(stop)
			wg.Wait()
			// What is left ends by itself.
			for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				c.converge()
				_, l := c.leader()
				if n, _ := l.Count(context.Background(), "lock"); n == 0 && reflect.DeepEqual(l.locks(), replica().locks()) {
					break
				}
				if time.Now().After(end) {
					t.Fatalf("left: %v", l.locks())
				}
			}
			t.Logf("%d locks taken, %d sessions, %v", r.locked.Load(), r.ended.Load(), count)
			if r.locked.Load() < 10 {
				t.Error("hardly any")
			}
		})
	}
}

// A leader that does not know yet that it lost the others keeps no session alive.
func TestRenewalNeedsAMajority(t *testing.T) {
	t.Parallel()
	c := newSim(t, 3, none(), Config{Heartbeat: 2 * time.Second})
	li, l := c.leader()
	ctx := ctxT(t, 20*time.Second)
	res := l.write(ctx, command{Open: time.Hour})
	if err := l.renew(ctx, res.index); err != nil {
		t.Fatal(err)
	}
	c.net.isolate(raft.ServerAddress(addr(li)))
	if l.leading() == nil {
		t.Skip("it knows already")
	}
	if err := l.renew(ctx, res.index); err == nil {
		t.Error("renewed")
	}
	c.net.heal()
	c.leader()
}

// The one before does not tell a new leader when it last heard of a session.
func TestNewLeaderGivesTheWholeTTL(t *testing.T) {
	t.Parallel()
	const ttl = 2 * time.Second
	c := newSim(t, 3, none(), Config{})
	_, l := c.leader()
	ctx := ctxT(t, 30*time.Second)
	res := l.write(ctx, command{Open: ttl})
	if res.err != nil {
		t.Fatal(res.err)
	}
	c.converge()
	for start := time.Now(); time.Since(start) < ttl+ttl/4; time.Sleep(ttl / 20) {
		if err := l.renew(ctx, res.index); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.TransferLeadership(ctx); err != nil {
		t.Fatal(err)
	}
	_, n := c.leader()
	if n == l {
		t.Fatal("it did not hand over")
	}
	time.Sleep(ttl / 4)
	if err := n.renew(ctx, res.index); err != nil {
		t.Error(err)
	}
}

// What becomes of a lock that was taken for a call that nobody waits for.
func TestSettle(t *testing.T) {
	type step struct {
		code   byte
		left   bool
		unlock bool
	}
	for _, tc := range []struct {
		name  string
		steps []step
		undo  bool
	}{
		{"waited for", []step{{acquired, false, false}}, false},
		{"left", []step{{acquired, true, false}}, true},
		{"held before", []step{{kept, true, false}}, false},
		{"refused", []step{{notDone, true, false}}, false},
		{"then wanted", []step{{acquired, true, false}, {kept, false, false}}, false},
		{"then left again", []step{{acquired, true, false}, {kept, true, false}}, true},
		{"then unlocked", []step{{acquired, true, false}, {released, false, true}}, false},
		{"wanted after an unlock", []step{{released, true, true}, {acquired, false, false}}, false},
		{"wanted, then left", []step{{acquired, false, false}, {kept, true, false}}, false},
	} {
		var b []*lockCall
		var res []lockResult
		for _, x := range tc.steps {
			b = append(b, &lockCall{lockOp: lockOp{Kind: "k", Key: "a", Unlock: x.unlock}, left: x.left, done: make(chan struct{})})
			res = append(res, lockResult{Code: x.code})
		}
		rest, later := &lockCall{done: make(chan struct{})}, &lockCall{}
		s := &Session[V]{queue: []*lockCall{later}}
		s.settle(append(b, rest), res)
		want := 2
		if tc.undo {
			want = 3
			if q := s.queue[0]; !q.Unlock || q.Key != "a" {
				t.Errorf("%s: first comes %+v", tc.name, q.lockOp)
			}
		}
		if n := len(s.queue); n != want || s.queue[n-1] != later || s.queue[n-2] != rest {
			t.Errorf("%s: %d operations follow, want %d", tc.name, n, want)
		}
		for i, l := range b {
			select {
			case <-l.done:
			default:
				t.Errorf("%s: %d is not done", tc.name, i)
			}
		}
	}
}

// Unlock is often called to clean up, when ctx has ended.
func TestUnlockWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	c, _ := newTCP(t, 1, nil, Config{}, none())
	c.leader()
	cl := c.dial()
	s := newSession(t, cl, 10*time.Second)
	ctx := ctxT(t, 20*time.Second)
	over, cancel := context.WithCancel(ctx)
	cancel()
	for i := range 50 {
		if ok, err := s.TryLock(ctx, "k", "a", V{N: i}); !ok || err != nil {
			t.Fatal(ok, err)
		}
		_, _ = s.Unlock(over, "k", "a")
		if ok, err := s.Unlock(ctx, "k", "a"); ok || err != nil {
			t.Fatalf("still locked: %v, %v", ok, err)
		}
		if ok, err := s.TryLock(over, "k", "a", V{}); ok || !errors.Is(err, context.Canceled) {
			t.Fatal(ok, err)
		}
	}
	if n, _ := cl.Count(ctx, "k"); n != 0 {
		t.Error("locked")
	}
}

// What a node refuses, if a client does not check it first.
func TestSessionRequests(t *testing.T) {
	t.Parallel()
	c, _ := newTCP(t, 1, nil, Config{MaxEntry: 2000}, none())
	_, l := c.leader()
	ctx := ctxT(t, 20*time.Second)
	if _, err := l.session(ctx, sessionCall{Do: "open", TTL: 1}, nil); !errors.Is(err, ErrSessionEnded) {
		t.Error(err)
	}
	a, err := l.session(ctx, sessionCall{Do: "open", TTL: time.Minute}, nil)
	if err != nil {
		t.Fatal(err)
	}
	good := func(k string, n int) lockOp {
		return lockOp{Kind: "k", Key: k, Raw: []byte(`{"name":"` + strings.Repeat("x", n) + `"}`)}
	}
	r, err := l.session(ctx, sessionCall{Do: "run", ID: a.ID, Seq: 1, Ops: []lockOp{
		good("a", 700), {Key: "a"}, {Kind: "k", Key: strings.Repeat("x", 1<<20)}, {Kind: "k", Key: "b", Raw: []byte("{")}, good("c", 3000), good("d", 700), good("e", 700), good("f", 1),
	}}, lockErrors(nil))
	if err != nil {
		t.Fatal(err)
	}
	// The one that does not fit any more, and the next, are for another entry.
	want := []error{nil, store.ErrKindRequired, store.ErrNameTooLong, store.ErrDecode, ErrTooLarge, nil}
	if len(r.Results) != len(want) {
		t.Fatalf("%d results: %+v", len(r.Results), r.Results)
	}
	for i, res := range r.Results {
		if want[i] == nil && (res.Code != acquired || res.Err != "") || want[i] != nil && (res.Code != notDone || res.Is != want[i].Error()) {
			t.Errorf("%d: %+v, want %v", i, res, want[i])
		}
	}
	// Rubbish is answered, and does no harm.
	hc := c.dial().http
	for _, body := range []string{"", "{", strings.Repeat(" ", 10<<20)} {
		resp, err := hc.Post("http://"+c.cfg.Peers[addr(0)]+sessionPath, "", strings.NewReader(body))
		if err != nil {
			continue // it may hang up on a large one
		}
		if _ = resp.Body.Close(); resp.StatusCode < 400 {
			t.Errorf("%d bytes: %s", len(body), resp.Status)
		}
	}
	if l.leading() == nil || l.Err() != nil {
		t.Error(l.Err())
	}
}

// A batch is as large as the members take it, and what is left goes next.
func TestLockBatches(t *testing.T) {
	t.Parallel()
	c, _ := newTCP(t, 1, nil, Config{}, none())
	c.leader()
	cl := c.dial()
	s := newSession(t, cl, 10*time.Second)
	ctx := ctxT(t, 30*time.Second)
	var wg sync.WaitGroup
	for i := range 2500 {
		wg.Go(func() {
			if ok, err := s.TryLock(ctx, "k", fmt.Sprint(i), V{Name: strings.Repeat("x", 3000)}); !ok || err != nil {
				t.Error(ok, err)
			}
		})
	}
	wg.Wait()
	if n, err := cl.Count(ctx, "k"); n != 2500 || err != nil {
		t.Error(n, err)
	}
	_ = cl.Close()
	<-s.Context().Done()
	if _, err := s.TryLock(ctx, "k", "a", V{}); !errors.Is(err, ErrSessionEnded) || !errors.Is(err, store.ErrClosed) {
		t.Error(err)
	}
	if _, err := cl.Session(ctx, time.Minute); !errors.Is(err, store.ErrClosed) {
		t.Error(err)
	}
}

// The client believes the leader if that says the session is over.
func TestSessionEndedAtTheLeader(t *testing.T) {
	t.Parallel()
	c, _ := newTCP(t, 1, nil, Config{}, none())
	_, l := c.leader()
	ctx := ctxT(t, 20*time.Second)
	idle, busy := newSession(t, c.dial(), 4*time.Second), newSession(t, c.dial(), time.Hour)
	if res := l.write(ctx, command{End: []uint64{idle.id, busy.id}}); res.err != nil {
		t.Fatal(res.err)
	}
	if ok, err := busy.TryLock(ctx, "k", "a", V{}); ok || !errors.Is(err, ErrSessionEnded) {
		t.Error(ok, err)
	}
	start := time.Now()
	for _, s := range []*Session[V]{busy, idle} {
		select {
		case <-s.Context().Done():
		case <-ctx.Done():
			t.Fatal("it goes on")
		}
	}
	if d := time.Since(start); d > 2500*time.Millisecond { // before it ends by itself
		t.Errorf("noticed after %v", d)
	}
}

// rivals compete for a few locks. That two hold one at a time is seen in this
// process, without the store.
type rivals struct {
	holder [3]atomic.Int64
	id     atomic.Int64
	locked atomic.Int64
	ended  atomic.Int64
}

func (r *rivals) compete(t *testing.T, cl *Client[V], ttl time.Duration, stop <-chan struct{}) {
	bg := context.Background()
	for {
		select {
		case <-stop:
			return
		default:
		}
		ctx, cancel := context.WithTimeout(bg, 30*time.Second)
		s, err := cl.Session(ctx, ttl)
		if err != nil {
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, store.ErrClosed) {
				t.Error("Session:", err)
			}
			continue
		}
		me := r.id.Add(1)
		var mu sync.Mutex
		mine := map[int]bool{}
		drop := func(i int) {
			mu.Lock()
			defer mu.Unlock()
			if mine[i] {
				delete(mine, i)
				if !r.holder[i].CompareAndSwap(me, 0) {
					t.Errorf("lock %d was taken from session %d while it held it", i, s.id)
				}
			}
		}
		over := make(chan struct{})
		context.AfterFunc(s.Context(), func() {
			defer close(over)
			for i := range r.holder {
				drop(i)
			}
		})
		leave := time.After(rand.N(10 * time.Second))
		for s.Context().Err() == nil {
			i := rand.IntN(len(r.holder))
			key := fmt.Sprint(i)
			cctx, ccancel := context.WithTimeout(bg, rand.N(200*time.Millisecond))
			if rand.IntN(3) > 0 {
				ok, err := s.TryLock(cctx, "lock", key, V{N: int(me)})
				mu.Lock()
				if ok && err == nil && !mine[i] && s.Context().Err() == nil {
					if old := r.holder[i].Swap(me); old != 0 {
						t.Errorf("lock %d went to %d while %d had it", i, me, old)
					}
					mine[i] = true
					r.locked.Add(1)
				}
				if !ok && err == nil && mine[i] {
					t.Errorf("lock %d was refused to %d, which has it", i, me)
				}
				mu.Unlock()
			} else {
				drop(i)
				_, _ = s.Unlock(cctx, "lock", key)
			}
			ccancel()
			select {
			case <-leave:
				if rand.IntN(2) == 0 {
					s.stop(ErrSessionEnded) // as if the process had died
				} else {
					for i := range r.holder {
						drop(i)
					}
					ectx, ecancel := context.WithTimeout(bg, time.Second)
					_ = s.Close(ectx)
					ecancel()
				}
			case <-stop:
				s.stop(ErrSessionEnded)
			case <-time.After(rand.N(20 * time.Millisecond)):
			}
		}
		<-over
		r.ended.Add(1)
		cancel()
	}
}

func BenchmarkLock(b *testing.B) {
	c, _ := newTCP(b, 3, nil, Config{}, none())
	c.leader()
	ctx := context.Background()
	for _, n := range []int{1, 100, 1000} {
		b.Run(fmt.Sprintf("callers=%d", n), func(b *testing.B) {
			s := newSession(b, c.dial(), 10*time.Second)
			defer func() { _ = s.Close(ctx) }()
			var i atomic.Int64
			var wg sync.WaitGroup
			for range n {
				wg.Go(func() {
					for {
						k := i.Add(1)
						if k > int64(b.N) {
							return
						}
						if ok, err := s.TryLock(ctx, "k", fmt.Sprint(k), V{}); !ok || err != nil {
							b.Error(ok, err)
						}
					}
				})
			}
			wg.Wait()
		})
	}
	b.Run("renew with 10000 locks and 1000 sessions", func(b *testing.B) {
		_, l := c.leader()
		s := newSession(b, c.dial(), time.Minute)
		var wg sync.WaitGroup
		for i := range 10000 {
			wg.Go(func() { _, _ = s.TryLock(ctx, "r", fmt.Sprint(i), V{}) })
		}
		for range 1000 {
			wg.Go(func() { l.write(ctx, command{Open: time.Minute}) })
		}
		wg.Wait()
		b.ResetTimer()
		for range 1000 {
			wg.Go(func() {
				for range b.N/1000 + 1 {
					if a, _, err := s.c.inquire(ctx, sessionCall{Do: "renew", ID: s.id}); err != nil || a.Ended {
						b.Error(a, err)
					}
				}
			})
		}
		wg.Wait()
	})
}

// Batches follow the limit of the members: with a small one, many locks at once
// are neither refused, nor sent over and over to have a few taken at a time.
func TestLockBatchesWithASmallLimit(t *testing.T) {
	t.Parallel()
	const limit = 20_000
	c, _ := newTCP(t, 1, nil, Config{MaxEntry: limit}, none())
	c.leader()
	cl := c.dial()
	var sent atomic.Int64
	cl.http.Transport = &answers{RoundTripper: cl.http.Transport, edit: func(_ int, r *http.Request, next func() (*http.Response, error)) (*http.Response, error) {
		sent.Add(r.ContentLength)
		return next()
	}}
	s := newSession(t, cl, 30*time.Second)
	ctx := ctxT(t, 60*time.Second)
	const n, size = 1500, 1500
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			if ok, err := s.TryLock(ctx, "k", fmt.Sprint(i), V{Name: strings.Repeat("x", size)}); !ok || err != nil {
				t.Error(ok, err)
			}
		})
	}
	wg.Wait()
	if got, err := cl.Count(ctx, "k"); got != n || err != nil {
		t.Error(got, err)
	}
	if most := int64(3 * n * size); sent.Load() > most {
		t.Errorf("sent %d bytes, want at most %d", sent.Load(), most)
	}
	// One that no request can carry.
	if ok, err := s.TryLock(ctx, "k", "big", V{Name: strings.Repeat("x", 10<<20)}); ok || !errors.Is(err, ErrTooLarge) {
		t.Error(ok, err)
	}
}

// answers lets a test interfere with the questions about sessions. They are
// counted from 1.
type answers struct {
	http.RoundTripper
	n    atomic.Int64
	edit func(n int, r *http.Request, next func() (*http.Response, error)) (*http.Response, error)
}

func (a *answers) RoundTrip(r *http.Request) (*http.Response, error) {
	next := func() (*http.Response, error) { return a.RoundTripper.RoundTrip(r) }
	if r.URL.Path != sessionPath {
		return next()
	}
	return a.edit(int(a.n.Add(1)), r, next)
}

// Every answer is lost at first, after the node did what was asked, in all the
// ways there are. It is asked again, and nothing is done twice.
func TestLostAnswers(t *testing.T) {
	t.Parallel()
	c, _ := newTCP(t, 1, nil, Config{}, none())
	_, l := c.leader()
	cl := c.dial()
	ctx := ctxT(t, 30*time.Second)
	body := func(s string) io.ReadCloser { return io.NopCloser(strings.NewReader(s)) }
	lost := []func(*http.Response) (*http.Response, error){
		func(*http.Response) (*http.Response, error) { return nil, errors.New("broken") },
		func(r *http.Response) (*http.Response, error) { r.StatusCode, r.Status = 503, "503"; return r, nil },
		func(r *http.Response) (*http.Response, error) { r.Body = body(`{"Results":[`); return r, nil },
		func(r *http.Response) (*http.Response, error) { r.Body = body(`{"Retry":"busy"}`); return r, nil },
	}
	cl.http.Transport = &answers{RoundTripper: cl.http.Transport, edit: func(n int, _ *http.Request, next func() (*http.Response, error)) (*http.Response, error) {
		resp, err := next()
		if k := n % (len(lost) + 1); k > 0 && err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return lost[k-1](resp)
		}
		return resp, err
	}}
	s := newSession(t, cl, time.Minute)
	code := func(want byte, o lockOp) {
		t.Helper()
		if got, err := s.run(ctx, o); got != want || err != nil {
			t.Errorf("%+v: %d, %v, want %d", o, got, err, want)
		}
	}
	raw := []byte(`{}`)
	for range 3 {
		code(acquired, lockOp{Kind: "k", Key: "a", Raw: raw})
		code(kept, lockOp{Kind: "k", Key: "a", Raw: raw})
		code(released, lockOp{Kind: "k", Key: "a", Unlock: true})
		code(notDone, lockOp{Kind: "k", Key: "a", Unlock: true})
	}
	code(acquired, lockOp{Kind: "k", Key: "a", Raw: raw})
	if err := s.Close(ctx); err != nil {
		t.Error(err)
	}
	if n, _ := l.Count(ctx, "k"); n != 0 {
		t.Error("still locked")
	}
}

func TestSessionThatDoesNotStart(t *testing.T) {
	t.Parallel()
	c, ps := newTCP(t, 1, nil, Config{}, none())
	c.leader()
	ctx := ctxT(t, 30*time.Second)

	// Counted from when it was asked for, the first one is over on arrival.
	slow := c.dial()
	slow.http.Transport = &answers{RoundTripper: slow.http.Transport, edit: func(n int, _ *http.Request, next func() (*http.Response, error)) (*http.Response, error) {
		resp, err := next()
		if n == 1 {
			time.Sleep(1600 * time.Millisecond)
		}
		return resp, err
	}}
	s := newSession(t, slow, 2*time.Second)
	if ok, err := s.TryLock(ctx, "k", "a", V{}); !ok || err != nil {
		t.Error(ok, err)
	}
	if n := slow.http.Transport.(*answers).n.Load(); n < 3 {
		t.Errorf("%d questions: it used a session that was over", n)
	}

	cl := c.dial()
	ended := &answers{RoundTripper: cl.http.Transport, edit: func(int, *http.Request, func() (*http.Response, error)) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"Ended":true}`))}, nil
	}}
	cl.http.Transport = ended
	if _, err := cl.Session(ctx, time.Minute); !errors.Is(err, ErrSessionEnded) {
		t.Error("a node that refuses the TTL:", err)
	}
	cl.http.Transport = ended.RoundTripper
	ps[0].set(func() { ps[0].stall = true })
	if _, err := cl.Session(ctxT(t, 200*time.Millisecond), time.Minute); !errors.Is(err, context.DeadlineExceeded) {
		t.Error("no answer:", err)
	}
	over, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := cl.Session(over, time.Minute); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	// None of them is waited for.
	within(t, 5*time.Second, "Close", func() { _ = cl.Close() })
}

// What is refused without asking a node.
func TestLocksRefusedAtOnce(t *testing.T) {
	t.Parallel()
	c, _ := newTCP(t, 1, nil, Config{}, store.StoreOptions[V]{ValidateFns: map[string]store.ValidateFunc[V]{
		"picky": func(V) error { return errRefuse },
	}})
	_, l := c.leader()
	ctx := ctxT(t, 30*time.Second)
	s := newSession(t, c.dial(errRefuse), time.Minute)
	// Both would arrive as the same name.
	for _, k := range []string{"\xff", "\xfe"} {
		if ok, err := s.TryLock(ctx, "k", k, V{}); ok || !errors.Is(err, errNotUTF8) {
			t.Errorf("key %q: %v, %v", k, ok, err)
		}
		if ok, err := s.Unlock(ctx, k, "a"); ok || !errors.Is(err, errNotUTF8) {
			t.Errorf("kind %q: %v, %v", k, ok, err)
		}
	}
	// Names that are longer in JSON arrive as they are.
	odd := strings.Repeat("<\x01\"é", 200)
	if ok, err := s.TryLock(ctx, "k", odd, V{}); !ok || err != nil {
		t.Error(ok, err)
	}
	if _, ok, _ := l.Get(ctx, "k", odd); !ok {
		t.Error("the lock has another name")
	}
	if ok, err := s.TryLock(ctx, "picky", "a", V{}); ok || err == nil || !strings.Contains(err.Error(), errRefuse.Error()) {
		t.Error(ok, err)
	}

	funcs, err := Dial[func()](ClientConfig{Peers: []string{c.cfg.Peers[addr(0)]}})
	if err != nil {
		t.Fatal(err)
	}
	defer funcs.Close()
	f, err := funcs.Session(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.TryLock(ctx, "k", "f", func() {}); ok || err == nil {
		t.Error("a value without an encoding:", ok, err)
	}
}

// Only a leader that a majority confirms renews a session.
func TestRenewElsewhere(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 20*time.Second)
	_, f := c.follower()
	if _, err := f.session(ctx, sessionCall{Do: "renew", ID: 1}, nil); !errors.Is(err, ErrNotLeader) {
		t.Error(err)
	}
}
