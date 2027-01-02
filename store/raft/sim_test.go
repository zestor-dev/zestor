package raft

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/storetest"
)

type V = storetest.Value

// simNet carries raft's calls between nodes in this process, and loses, delays,
// or repeats them on request. Each direction of a link is controlled alone.
type simNet struct {
	mu     sync.Mutex
	nodes  map[raft.ServerAddress]*simTransport
	cut    map[[2]raft.ServerAddress]bool
	deaf   raft.ServerAddress // its messages get no answer
	noRaft raft.ServerAddress // sends and gets messages, but no raft calls
	drop   float64
	dup    float64
	delay  time.Duration

	onTransfer func() error // runs when a leader hands over, before the target knows
}

func newSimNet() *simNet {
	return &simNet{nodes: map[raft.ServerAddress]*simTransport{}, cut: map[[2]raft.ServerAddress]bool{}}
}

func (n *simNet) set(f func()) { n.mu.Lock(); f(); n.mu.Unlock() }
func (n *simNet) heal() {
	n.set(func() { clear(n.cut); n.drop, n.dup, n.delay = 0, 0, 0 })
}

// isolate cuts every link of a, both ways.
func (n *simNet) isolate(a raft.ServerAddress) {
	n.set(func() {
		for b := range n.nodes {
			if a != b {
				n.cut[[2]raft.ServerAddress{a, b}], n.cut[[2]raft.ServerAddress{b, a}] = true, true
			}
		}
	})
}

type simTransport struct {
	net  *simNet
	addr raft.ServerAddress // host
	self raft.ServerAddress // with the identity
	fn   func(message) answer
	ch   chan raft.RPC
	quit chan struct{}
	once sync.Once
}

// join puts a node on the network. Links are cut and nodes found by host; a
// call for another identity than the one now at that host is refused.
func (n *simNet) join(host, ident string) *simTransport {
	h := raft.ServerAddress(host)
	t := &simTransport{net: n, addr: h, self: raft.ServerAddress(fullAddr(host, ident)), ch: make(chan raft.RPC), quit: make(chan struct{})}
	n.set(func() { n.nodes[h] = t })
	return t
}

var errNet = errors.New("sim: unreachable")

func (t *simTransport) pass(from, to raft.ServerAddress) (ok bool) {
	t.net.mu.Lock()
	ok = !t.net.cut[[2]raft.ServerAddress{from, to}] && rand.Float64() >= t.net.drop
	d := t.net.delay
	t.net.mu.Unlock()
	if d > 0 {
		time.Sleep(rand.N(d))
	}
	return ok
}

func (t *simTransport) handle(fn func(message) answer) { t.net.set(func() { t.fn = fn }) }

func (t *simTransport) call(ctx context.Context, host string, m message) (answer, error) {
	to := raft.ServerAddress(host)
	t.net.mu.Lock()
	deaf := t.net.deaf == t.addr
	t.net.mu.Unlock()
	if deaf || !t.pass(t.addr, to) {
		return answer{}, errNet
	}
	t.net.mu.Lock()
	var fn func(message) answer
	if peer := t.net.nodes[to]; peer != nil {
		select {
		case <-peer.quit:
		default:
			fn = peer.fn
		}
	}
	t.net.mu.Unlock()
	if fn == nil {
		return answer{}, errNet
	}
	ch := make(chan answer, 1)
	go func() { ch <- fn(m) }()
	select {
	case a := <-ch:
		if !t.pass(to, t.addr) {
			return answer{}, errNet
		}
		return a, nil
	case <-ctx.Done():
		return answer{}, ctx.Err()
	}
}

func (t *simTransport) rpc(full raft.ServerAddress, cmd any, r io.Reader) (any, error) {
	to := raft.ServerAddress(hostOf(full))
	t.net.mu.Lock()
	off := t.net.noRaft != "" && (t.net.noRaft == t.addr || t.net.noRaft == to)
	t.net.mu.Unlock()
	if off {
		time.Sleep(5 * time.Millisecond)
		return nil, errNet
	}
	if !t.pass(t.addr, to) {
		time.Sleep(5 * time.Millisecond)
		return nil, errNet
	}
	t.net.mu.Lock()
	peer, dup := t.net.nodes[to], r == nil && rand.Float64() < t.net.dup
	t.net.mu.Unlock()
	if peer == nil || peer.self != full {
		return nil, errNet
	}
	send := func() (any, error) {
		resp := make(chan raft.RPCResponse, 1)
		timeout := time.After(500 * time.Millisecond)
		select {
		case peer.ch <- raft.RPC{Command: cmd, Reader: r, RespChan: resp}:
		case <-peer.quit:
			return nil, errNet
		case <-t.quit:
			return nil, errNet
		case <-timeout:
			return nil, errNet
		}
		select {
		case a := <-resp:
			return a.Response, a.Error
		case <-peer.quit:
			return nil, errNet
		case <-timeout:
			return nil, errNet
		}
	}
	if dup {
		go func() { time.Sleep(rand.N(20 * time.Millisecond)); _, _ = send() }()
	}
	a, err := send()
	if !t.pass(to, t.addr) { // the answer is lost, the effect is not
		return nil, errNet
	}
	return a, err
}

func do[R any](t *simTransport, to raft.ServerAddress, cmd any, out *R, r io.Reader) error {
	a, err := t.rpc(to, cmd, r)
	if err != nil {
		return err
	}
	*out = *a.(*R)
	return nil
}

func (t *simTransport) Consumer() <-chan raft.RPC     { return t.ch }
func (t *simTransport) LocalAddr() raft.ServerAddress { return t.self }
func (t *simTransport) AppendEntriesPipeline(raft.ServerID, raft.ServerAddress) (raft.AppendPipeline, error) {
	return nil, raft.ErrPipelineReplicationNotSupported
}
func (t *simTransport) AppendEntries(_ raft.ServerID, a raft.ServerAddress, q *raft.AppendEntriesRequest, p *raft.AppendEntriesResponse) error {
	c := *q
	return do(t, a, &c, p, nil)
}
func (t *simTransport) RequestVote(_ raft.ServerID, a raft.ServerAddress, q *raft.RequestVoteRequest, p *raft.RequestVoteResponse) error {
	c := *q
	return do(t, a, &c, p, nil)
}
func (t *simTransport) RequestPreVote(_ raft.ServerID, a raft.ServerAddress, q *raft.RequestPreVoteRequest, p *raft.RequestPreVoteResponse) error {
	c := *q
	return do(t, a, &c, p, nil)
}
func (t *simTransport) TimeoutNow(_ raft.ServerID, a raft.ServerAddress, q *raft.TimeoutNowRequest, p *raft.TimeoutNowResponse) error {
	t.net.mu.Lock()
	hook := t.net.onTransfer
	t.net.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return err
		}
	}
	c := *q
	return do(t, a, &c, p, nil)
}
func (t *simTransport) InstallSnapshot(_ raft.ServerID, a raft.ServerAddress, q *raft.InstallSnapshotRequest, p *raft.InstallSnapshotResponse, r io.Reader) error {
	c := *q
	return do(t, a, &c, p, r)
}
func (t *simTransport) EncodePeer(_ raft.ServerID, a raft.ServerAddress) []byte { return []byte(a) }
func (t *simTransport) DecodePeer(b []byte) raft.ServerAddress                  { return raft.ServerAddress(b) }
func (t *simTransport) SetHeartbeatHandler(func(raft.RPC))                      {}
func (t *simTransport) Close() error {
	t.once.Do(func() { close(t.quit) })
	return nil
}

// disk is what survives a restart.
type disk struct {
	logs  raft.LogStore
	stab  raft.StableStore
	snaps raft.SnapshotStore
}

func newDisk(t testing.TB) *disk {
	m := raft.NewInmemStore()
	// The library's in-memory snapshot store is not safe for concurrent use.
	f, err := raft.NewFileSnapshotStore(t.TempDir(), 2, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d := &flaky{InmemStore: m}
	return &disk{d, d, f}
}

type simCluster[T any] struct {
	t     testing.TB
	net   *simNet
	opts  store.StoreOptions[T]
	cfg   Config
	tls   *tls.Config
	mu    sync.Mutex
	nodes []*Store[T]
	disks []*disk

	// For a cluster that does not use simNet and disk.
	boot  func(i int) (*Store[T], error)
	erase func(i int)
	calm  func()
}

// heal ends every fault that lasts.
func (c *simCluster[T]) heal() {
	c.net.heal()
	for _, d := range c.disks {
		if f, ok := d.logs.(*flaky); ok {
			f.afterCut.Store(false)
			f.logs.Store(false)
			f.hang.Store(false)
		}
	}
	if c.calm != nil {
		c.calm()
	}
}

func addr(i int) string { return fmt.Sprintf("n%d", i) }

func newSim[T any](t testing.TB, n int, o store.StoreOptions[T], cfg Config) *simCluster[T] {
	c := &simCluster[T]{t: t, net: newSimNet(), opts: o, cfg: cfg, nodes: make([]*Store[T], n)}
	if c.cfg.Heartbeat == 0 {
		// Short, but long enough to keep a leader on a small CI machine.
		c.cfg.Heartbeat = 250 * time.Millisecond
	}
	c.cfg.Peers = map[string]string{}
	for i := range n {
		c.cfg.Peers[addr(i)] = addr(i)
		c.disks = append(c.disks, newDisk(t))
	}
	for i := range n {
		c.start(i)
	}
	t.Cleanup(func() {
		c.net.heal()
		var wg sync.WaitGroup
		for _, s := range c.all() {
			wg.Go(func() { _ = s.Close() })
		}
		wg.Wait()
	})
	return c
}

func (c *simCluster[T]) start(i int) *Store[T] {
	if c.boot != nil {
		s, err := c.boot(i)
		if err != nil {
			c.t.Error(err)
			panic(err)
		}
		c.mu.Lock()
		c.nodes[i] = s
		c.mu.Unlock()
		return s
	}
	cfg := c.cfg
	cfg.ID = addr(i)
	d := c.disks[i]
	ident, err := identity(d.stab)
	if err != nil {
		c.t.Fatal(err)
	}
	tr := c.net.join(addr(i), ident)
	s, err := open(cfg, c.opts, d.logs, d.stab, d.snaps, tr, tr, []func() error{tr.Close})
	if err != nil {
		c.t.Fatal(err)
	}
	c.mu.Lock()
	c.nodes[i] = s
	c.mu.Unlock()
	return s
}

func (c *simCluster[T]) all() []*Store[T] {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*Store[T](nil), c.nodes...)
}

// leader is the node that leads and has caught up. During a partition there
// can be two; the later term wins.
func (c *simCluster[T]) leader() (int, *Store[T]) {
	c.t.Helper()
	i, s := c.leaderWithin(20 * time.Second)
	if s == nil {
		c.t.Fatal("no leader")
	}
	return i, s
}

func (c *simCluster[T]) leaderWithin(d time.Duration) (int, *Store[T]) {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(time.Millisecond) {
		best, at := uint64(0), -1
		all := c.all()
		for i, s := range all {
			if l := s.leading(); l != nil && l.term > best {
				best, at = l.term, i
			}
		}
		if at >= 0 {
			return at, all[at]
		}
	}
	return 0, nil
}

func (c *simCluster[T]) follower() (int, *Store[T]) {
	l, _ := c.leader()
	i := (l + 1) % len(c.nodes)
	return i, c.all()[i]
}

// prepare writes what a test starts with, again if the leader changes meanwhile.
func (c *simCluster[T]) prepare(write func(l *Store[T]) error) {
	c.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		_, l := c.leader()
		err := write(l)
		if err == nil {
			return
		}
		if !errors.Is(err, ErrUncertain) && !errors.Is(err, ErrNotLeader) || time.Now().After(end) {
			c.t.Fatal(err)
		}
	}
}

func ctxT(t testing.TB, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// converge waits until every node has the leader's encoded state.
func (c *simCluster[T]) converge() map[string]map[string][]byte {
	c.t.Helper()
	var last string
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		_, l := c.leader()
		want := l.state()
		same := true
		for i, s := range c.all() {
			if got := s.state(); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(s.locks(), l.locks()) {
				same = false
				last = fmt.Sprintf("node %d (err %v) has %d kinds, the leader %d", i, s.Err(), len(got), len(want))
			}
		}
		if same {
			return want
		}
	}
	c.t.Fatal("nodes did not converge: ", last)
	return nil
}

func (s *Store[T]) state() map[string]map[string][]byte {
	sn, err := fsm[T]{s}.Snapshot()
	if err != nil {
		return nil
	}
	return sn.(snapshot).raw
}
