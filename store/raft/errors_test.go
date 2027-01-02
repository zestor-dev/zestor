package raft

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/remote"
	"github.com/zestor-dev/zestor/store"
)

// What a node answers is an error of the write, unless it is not known whether
// that was done.
func TestClientSortsErrors(t *testing.T) {
	c := dial(t, ClientConfig{Peers: []string{"127.0.0.1:1"}})
	for _, tc := range []struct {
		code connect.Code
		sent bool
		want error
		not  error
	}{
		{connect.CodeResourceExhausted, true, ErrTooLarge, ErrUncertain},
		{connect.CodeDeadlineExceeded, true, ErrUncertain, nil},
		{connect.CodeDeadlineExceeded, false, context.DeadlineExceeded, ErrUncertain},
		{connect.CodeCanceled, true, ErrUncertain, nil},
		{connect.CodeCanceled, false, nil, ErrUncertain},
		{connect.CodeInvalidArgument, true, nil, ErrUncertain},
	} {
		from := &call{}
		from.sent.Store(tc.sent)
		e := connect.NewWireError(tc.code, errors.New("why"))
		again, err := c.sort(context.Background(), from, e)
		if want := cmpErr(tc.want, e); again || !errors.Is(err, want) || tc.not != nil && errors.Is(err, tc.not) {
			t.Errorf("%v, sent %v: %v, again %v", tc.code, tc.sent, err, again)
		}
	}
}

func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// A call that is repeated ends with its context, or with the client.
func TestClientStopsRepeating(t *testing.T) {
	refuse := func(context.Context, *remote.Client[V]) error { return ErrNotLeader }
	for name, want := range map[string]error{"context": context.Canceled, "close": store.ErrClosed} {
		s, _ := newTCP(t, 1, nil, Config{}, none())
		s.leader()
		c := s.dial()
		ctx, cancel := context.WithCancel(context.Background())
		stop := cancel
		if name == "close" {
			stop = func() { _ = c.Close() }
		}
		time.AfterFunc(300*time.Millisecond, stop) // the pauses are long by then
		within(t, 10*time.Second, name, func() {
			if err := c.do(ctx, refuse); !errors.Is(err, want) {
				t.Errorf("%s: %v", name, err)
			}
		})
		cancel()
	}
}

// Members that refuse the connection do not keep a client from the leader.
func TestClientPeersDown(t *testing.T) {
	c, _ := newTCP(t, 1, nil, Config{}, none())
	down := ports(t, 2)
	cl := dial(t, ClientConfig{Peers: []string{down["n0"], "no such host:1", c.cfg.Peers[addr(0)], down["n1"]}})
	if _, err := cl.Set(ctxT(t, 20*time.Second), "k", "a", V{N: 1}); err != nil {
		t.Error(err)
	}
}

// mute cannot encode some values.
type mute struct{ codec.JSON }

func (c *mute) Marshal(v any) ([]byte, error) {
	if v, ok := v.(V); ok && v.Name == "secret" {
		return nil, errRefuse
	}
	return c.JSON.Marshal(v)
}

func TestValueThatDoesNotEncode(t *testing.T) {
	c := newSim(t, 1, none(), Config{Codec: &mute{}})
	_, l := c.leader()
	ctx := ctxT(t, 20*time.Second)
	secret := V{Name: "secret"}
	_, e1 := l.Set(ctx, "k", "a", secret)
	e2 := l.SetMany(ctx, "k", map[string]V{"a": secret, "b": {}})
	e3 := l.Update(ctx, func(tx store.Tx[V]) error {
		_, _ = tx.Set("k", "b", V{})
		_, err := tx.Set("k", "a", secret)
		return err
	})
	for i, err := range []error{e1, e2, e3} {
		if !errors.Is(err, errRefuse) {
			t.Errorf("%d: %v", i+1, err)
		}
	}
	if n, _ := l.Count(ctx, "k"); n != 0 || l.Err() != nil {
		t.Errorf("%d values, %v", n, l.Err())
	}
}

// A follower that does not catch up with what the leader confirmed waits for it
// until ctx ends, the node is closed, or it fails.
func TestSyncBehind(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	c.converge()
	_, f := c.follower()
	f.asks.mu.Lock()
	f.asks.ask = func() (uint64, error) { return 1 << 40, nil }
	f.asks.mu.Unlock()
	if err := f.Sync(ctxT(t, 50*time.Millisecond)); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	for what, end := range map[string]struct {
		do   func(s *Store[V])
		want error
	}{
		"closed": {func(s *Store[V]) { _ = s.Close() }, store.ErrClosed},
		"failed": {func(s *Store[V]) { _ = s.fail(errRefuse) }, errRefuse},
	} {
		s := f
		if what == "failed" { // another one
			li, _ := c.leader()
			for i, o := range c.all() {
				if i != li && o != f {
					s = o
				}
			}
			s.asks.mu.Lock()
			s.asks.ask = func() (uint64, error) { return 1 << 40, nil }
			s.asks.mu.Unlock()
		}
		time.AfterFunc(50*time.Millisecond, func() { end.do(s) })
		within(t, 10*time.Second, what, func() {
			if err := s.Sync(context.Background()); !errors.Is(err, end.want) {
				t.Errorf("%s: %v", what, err)
			}
		})
	}
}

// A leader that is not confirmed tells clients to look for another, and renews
// no session. A watch that cannot start ends with its context.
func TestServedWithoutConfirmation(t *testing.T) {
	c := newSim(t, 1, none(), Config{})
	_, l := c.leader()
	ctx := ctxT(t, 20*time.Second)
	v := served[V]{l}
	if _, err := v.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	if vals, err := v.Values(ctx, "k"); len(vals) != 1 || err != nil {
		t.Error(vals, err)
	}
	if err := l.ops.Acquire(ctx, 1); err != nil { // a write is on its way
		t.Fatal(err)
	}
	if _, err := v.Watch(ctxT(t, 50*time.Millisecond), "k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	l.ops.Release(1)

	id := l.write(ctx, command{Open: time.Minute}).index
	l.mu.Lock()
	until := l.sessions[id].until
	l.mu.Unlock()
	l.confirms.mu.Lock()
	l.confirms.ask = func() (uint64, error) { return 0, errRefuse }
	l.confirms.mu.Unlock()
	if _, _, err := v.Get(ctx, "k", "a"); !errors.Is(err, ErrNotLeader) {
		t.Error(err)
	}
	if err := l.renew(ctx, id); !errors.Is(err, errRefuse) {
		t.Error(err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.sessions[id].until.Equal(until) {
		t.Error("renewed")
	}
}

// A snapshot that cannot be used leaves the state as it was.
func TestRestoreErrors(t *testing.T) {
	s := replica()
	f := fsm[V]{s}
	set := command{Ops: []op{{Kind: "k", Key: "a", Raw: []byte(`{"n":1}`)}}}
	if res := f.Apply(&raft.Log{Index: 1, Data: set.encode()}).(result[V]); res.err != nil {
		t.Fatal(res.err)
	}
	bad := command{Term: 9, Ops: []op{{Kind: "k", Key: "b", Raw: []byte(`{}`)}, {Kind: "k", Key: "c", Raw: []byte(`{`)}}}.encode()
	for name, r := range map[string]io.Reader{
		"unreadable": &broken{ReadCloser: io.NopCloser(strings.NewReader("xxxx")), left: 2},
		"corrupt":    strings.NewReader("xxxx"),
		"bad value":  strings.NewReader(string(bad)),
	} {
		if err := f.Restore(io.NopCloser(r)); err == nil {
			t.Errorf("%s: no error", name)
		}
		if v, ok, _ := s.Get(context.Background(), "k", "a"); !ok || v.N != 1 || len(s.raw["k"]) != 1 || s.index != 1 {
			t.Errorf("%s: changed the state: %v", name, s.raw)
		}
		consistent(t, s)
	}
	_ = s.fail(errRefuse)
	if err := f.Restore(io.NopCloser(strings.NewReader(""))); !errors.Is(err, errRefuse) {
		t.Error("a failed node:", err)
	}
}

// fails is a disk that cannot be read, or not be deleted from.
type fails struct {
	*raft.InmemStore
	err error
}

func (f fails) Get([]byte) ([]byte, error)       { return nil, f.err }
func (f fails) FirstIndex() (uint64, error)      { return 0, f.err }
func (f fails) LastIndex() (uint64, error)       { return 0, f.err }
func (f fails) DeleteRange(uint64, uint64) error { return f.err }

func TestDiskErrorsAtTheStart(t *testing.T) {
	d := newDisk(t)
	bad := fails{raft.NewInmemStore(), errDisk}
	// A new identity would make it another node.
	if id, err := identity(bad); id != "" || !errors.Is(err, errDisk) {
		t.Errorf("identity %q, %v", id, err)
	}
	tr := newSimNet().join("n0", "x")
	cfg := Config{ID: "n0", Peers: map[string]string{"n0": "n0"}, Heartbeat: 250 * time.Millisecond}
	if _, err := open(cfg, none(), bad, d.stab, d.snaps, tr, tr, nil); !errors.Is(err, errDisk) {
		t.Error("open:", err)
	}
	s := &logStore{LogStore: bad, applied: func() uint64 { return 0 }}
	if err := s.DeleteRange(1, 2); !errors.Is(err, errDisk) || s.cut {
		t.Error("the log was not cut:", err, s.cut)
	}
	if l := newGate(nil, s).kept(1, 2); l != nil {
		t.Error("kept:", l)
	}
}

// The term is only taken back if the node has nothing else. It could vote
// twice in one otherwise.
func TestOnlyAHalfBootstrapIsUndone(t *testing.T) {
	term := []byte("CurrentTerm")
	for name, tc := range map[string]struct {
		have func(d *disk)
		want uint64
	}{
		"nothing": {func(*disk) {}, 0},
		"a log":   {func(d *disk) { _ = d.logs.StoreLog(&raft.Log{Index: 1, Term: 1}) }, 3},
		"a vote":  {func(d *disk) { _ = d.stab.Set([]byte("LastVoteCand"), []byte("n1")) }, 3},
		"a snapshot": {func(d *disk) {
			s, err := d.snaps.Create(1, 1, 1, raft.Configuration{}, 0, newSimNet().join("n0", "x"))
			if err == nil {
				err = s.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
		}, 3},
	} {
		d := newDisk(t)
		_ = d.stab.SetUint64(term, 3)
		tc.have(d)
		if err := undoHalfBootstrap(d.logs, d.stab, d.snaps); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got, _ := d.stab.GetUint64(term); got != tc.want {
			t.Errorf("%s: term %d, want %d", name, got, tc.want)
		}
	}
}

// Closing the gate ends a call that raft does not take, and one that it does not
// answer.
func TestGateCloses(t *testing.T) {
	for _, taken := range []bool{false, true} {
		g := newGate(nil, nil)
		ended := make(chan bool)
		go func() { _, ok := g.pass(raft.RPC{}); ended <- ok }()
		if taken {
			<-g.Consumer()
		}
		_ = g.close()
		within(t, 5*time.Second, "pass", func() {
			if <-ended {
				t.Error("it says that raft answered")
			}
		})
	}
	if l := newGate(nil, logOf(t, 1, 3)).kept(5, 9); l != nil {
		t.Error("an entry from before:", l)
	}
}

// Nodes keep a few connections to each other, for a while.
func TestKeptConnections(t *testing.T) {
	start := func() *mux {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		m := newMux(ln, nil, ln.Addr().String(), nil)
		t.Cleanup(func() { _ = m.Close() })
		return m
	}
	a, b := start(), start()
	const n = 3 * maxIdle
	var all sync.WaitGroup // so that each call needs its own connection
	all.Add(n)
	b.handle(func(message) answer { all.Done(); all.Wait(); return answer{Index: 7} })
	ctx, host := ctxT(t, 20*time.Second), b.Addr().String()
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if r, err := a.call(ctx, host, message{}); r.Index != 7 || err != nil {
				t.Error(r, err)
			}
		})
	}
	wg.Wait()
	count := func(want int) {
		t.Helper()
		got := 0
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			a.mu.Lock()
			got = len(a.conns)
			a.mu.Unlock()
			if got == want {
				return
			}
		}
		t.Errorf("%d connections are open, want %d", got, want)
	}
	count(maxIdle)
	a.mu.Lock()
	a.idle[host][maxIdle-1].since = time.Now().Add(-2 * idleTimeout) // the next to be used
	a.mu.Unlock()
	if c := a.kept(host); c == nil {
		t.Error("none is left")
	} else {
		_ = c.Close()
	}
	count(maxIdle - 2)
	a.forget(host)
	count(0)
	if a.kept(host) != nil {
		t.Error("it kept one")
	}
	// A connection that comes up while the node closes does not stay open.
	_ = a.Close()
	x, y := net.Pipe()
	defer y.Close()
	a.track(x)
	if _, err := x.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Error(err)
	}
}
