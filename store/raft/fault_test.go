package raft

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/store"
)

// flaky is a log and vote store whose disk can be made to fail.
type flaky struct {
	*raft.InmemStore
	logs, votes atomic.Bool
	hang        atomic.Bool // writes wait until it ends
	afterCut    atomic.Bool // logs fail once the end of the log was cut off
}

var errDisk = errors.New("no space left on device")

func (f *flaky) StoreLog(l *raft.Log) error { return f.StoreLogs([]*raft.Log{l}) }
func (f *flaky) wait() {
	for f.hang.Load() {
		time.Sleep(time.Millisecond)
	}
}
func (f *flaky) StoreLogs(l []*raft.Log) error {
	f.wait()
	if f.logs.Load() {
		return errDisk
	}
	return f.InmemStore.StoreLogs(l)
}
func (f *flaky) DeleteRange(a, b uint64) error {
	if f.logs.Load() {
		return errDisk
	}
	last, _ := f.LastIndex()
	err := f.InmemStore.DeleteRange(a, b)
	if f.afterCut.Load() && b == last {
		f.logs.Store(true) // only now, as a test waits for it to look at the log
	}
	return err
}
func (f *flaky) Set(k, v []byte) error {
	f.wait()
	if f.votes.Load() {
		return errDisk
	}
	return f.InmemStore.Set(k, v)
}
func (f *flaky) SetUint64(k []byte, v uint64) error {
	f.wait()
	if f.votes.Load() {
		return errDisk
	}
	return f.InmemStore.SetUint64(k, v)
}

func TestLeaderDiskFull(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	disks := make([]*flaky, 3)
	for _, s := range c.all() {
		_ = s.Close()
	}
	for i := range 3 { // a new cluster, on disks that can fail
		disks[i] = &flaky{InmemStore: raft.NewInmemStore()}
		c.disks[i] = newDisk(t)
		c.disks[i].logs, c.disks[i].stab = disks[i], disks[i]
	}
	for i := range 3 {
		c.start(i)
	}
	ctx := ctxT(t, 30*time.Second)
	li, l := c.leader()
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	disks[li].logs.Store(true)
	if _, err := l.Set(ctx, "k", "a", V{N: 2}); !errors.Is(err, ErrUncertain) {
		t.Fatalf("write on a full disk: %v", err)
	}
	// Another node has to take over: this one can no longer log its greeting.
	for {
		i, n := c.leader()
		if i == li {
			time.Sleep(time.Millisecond)
			continue
		}
		if _, err := n.Set(ctx, "k", "a", V{N: 3}); err == nil {
			break
		}
	}
	disks[li].logs.Store(false)
	c.converge()
	if v, _, _ := l.Get(ctx, "k", "a"); v.N != 3 {
		t.Fatalf("after recovery: %v", v)
	}
}

type badSnaps struct {
	raft.SnapshotStore
	fail atomic.Bool
}
type badSink struct{ raft.SnapshotSink }

func (badSink) Write([]byte) (int, error) { return 0, errDisk }
func (b *badSnaps) Create(v raft.SnapshotVersion, i, t uint64, c raft.Configuration, ci uint64, tr raft.Transport) (raft.SnapshotSink, error) {
	s, err := b.SnapshotStore.Create(v, i, t, c, ci, tr)
	if err == nil && b.fail.Load() {
		return badSink{s}, nil
	}
	return s, err
}

func TestFailedSnapshotIsHarmless(t *testing.T) {
	c := newSim(t, 1, none(), Config{TrailingLogs: 1})
	b := &badSnaps{SnapshotStore: c.disks[0].snaps}
	_ = c.all()[0].Close()
	c.disks[0].snaps = b
	c.start(0)
	_, l := c.leader()
	ctx := ctxT(t, 10*time.Second)
	for i := range 20 {
		_, _ = l.Set(ctx, "k", fmt.Sprint(i), V{N: i})
	}
	b.fail.Store(true)
	if err := l.r.Snapshot().Error(); err == nil {
		t.Fatal("snapshot reported success")
	}
	b.fail.Store(false)
	_ = l.Close()
	s := c.start(0)
	if err := s.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Count(ctx, "k"); n != 20 {
		t.Fatalf("%d of 20 entries after a failed snapshot", n)
	}
}

// wipe replaces a node by one with an empty disk.
func (c *simCluster[T]) wipe(i int) *Store[T] {
	_ = c.all()[i].Close()
	if c.erase != nil {
		c.erase(i)
	} else {
		c.disks[i] = newDisk(c.t)
	}
	return c.start(i)
}

// B acknowledged a write with A and lost its disk. It must not elect C, which
// never had that write.
func TestWipedNodeHasNoVote(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 20*time.Second)
	a, l := c.leader()
	b, cc := (a+1)%3, (a+2)%3
	c.converge()
	c.net.isolate(raft.ServerAddress(addr(cc)))
	if _, err := l.Set(ctx, "k", "acked", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	c.net.isolate(raft.ServerAddress(addr(a)))
	c.wipe(b)
	c.net.set(func() { // B and C can talk, A is alone
		clear(c.net.cut)
		for _, x := range []int{b, cc} {
			p, q := raft.ServerAddress(addr(a)), raft.ServerAddress(addr(x))
			c.net.cut[[2]raft.ServerAddress{p, q}], c.net.cut[[2]raft.ServerAddress{q, p}] = true, true
		}
	})
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if c.all()[b].leading() != nil || c.all()[cc].leading() != nil {
			t.Fatal("a wiped node and one that lagged elected a leader")
		}
	}
	c.net.heal()
	for i, s := range c.all() {
		if err := s.Ready(ctx); err != nil {
			t.Fatal(i, err)
		}
		if v, _, _ := s.Get(ctx, "k", "acked"); v.N != 1 {
			t.Errorf("node %d lost an acknowledged write", i)
		}
	}
	c.converge()
	// The member was replaced in two steps. Raft allows only one change at a
	// time: majorities before and after a swap need not have a node in common.
	i, _ := c.leader()
	last, _ := c.disks[i].logs.LastIndex()
	var prev map[raft.Server]bool
	changes := 0
	for x := uint64(1); x <= last; x++ {
		var e raft.Log
		if c.disks[i].logs.GetLog(x, &e) != nil || e.Type != raft.LogConfiguration {
			continue
		}
		now, diff := map[raft.Server]bool{}, 0
		for _, m := range raft.DecodeConfiguration(e.Data).Servers {
			now[m] = true
			if !prev[m] {
				diff++
			}
		}
		for m := range prev {
			if !now[m] {
				diff++
			}
		}
		if prev != nil {
			changes++
			if diff != 1 {
				t.Errorf("%d members changed at once", diff)
			}
		}
		prev = now
	}
	if changes != 2 {
		t.Errorf("%d membership changes, want 2", changes)
	}
}

// Each node in turn, the leader and the one that formed the cluster included,
// comes back without help and counts towards the majority again.
func TestWipedNodeIsReplaced(t *testing.T) {
	c := newSim(t, 3, none(), Config{TrailingLogs: 1})
	ctx := ctxT(t, 60*time.Second)
	n := 0
	put := func() {
		for {
			_, l := c.leader()
			_, err := l.Set(ctx, "k", fmt.Sprint(n), V{N: n})
			if err == nil {
				n++
				return
			}
			if errors.Is(err, ErrNotLeader) || errors.Is(err, ErrUncertain) {
				continue
			}
			t.Fatal(err)
		}
	}
	for round := range 6 {
		for range 20 {
			put()
		}
		i := round % 3
		if round >= 3 {
			i, _ = c.leader()
		}
		if round%2 == 1 {
			_, l := c.leader()
			_ = l.r.Snapshot().Error()
		}
		s := c.wipe(i)
		if err := s.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Count(ctx, "k"); got != n {
			t.Fatalf("round %d: %d of %d entries", round, got, n)
		}
		for len(s.members()) != 3 { // set just after the data of a snapshot
			if ctx.Err() != nil {
				t.Fatalf("members: %v", s.members())
			}
			time.Sleep(time.Millisecond)
		}
		// Now without another one: the new node's acknowledgement is needed.
		// The third has to know of it, see TestLeaderLostRightAfterAReplacement.
		third := c.all()[3-i-(i+1)%3]
		for m := third.members(); !slices.ContainsFunc(m, func(x raft.Server) bool { return x.Address == s.addr }); m = third.members() {
			if ctx.Err() != nil {
				t.Fatalf("members: %v", m)
			}
			time.Sleep(time.Millisecond)
		}
		j := (i + 1) % 3
		c.net.isolate(raft.ServerAddress(addr(j)))
		for k, _ := c.leader(); k == j; k, _ = c.leader() {
			time.Sleep(time.Millisecond)
		}
		put()
		c.net.heal()
		c.converge()
	}
}

// A node that comes back is a candidate when the leader sends it a snapshot. If
// that is the last thing the leader does, the others must still elect another.
func TestLeaderLostRightAfterItSentASnapshot(t *testing.T) {
	ctx := ctxT(t, 40*time.Second)
	c := newSim(t, 3, none(), Config{TrailingLogs: 1, SnapshotInterval: time.Hour})
	li, l := c.leader()
	bi := (li + 1) % 3 // comes back
	b, leader := c.all()[bi], raft.ServerAddress(addr(li))
	c.net.isolate(raft.ServerAddress(addr(bi)))
	for i := range 20 {
		if _, err := l.Set(ctx, "k", "a", V{N: i}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.r.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	// The third node has more than the snapshot, so only it can win.
	if _, err := l.Set(ctx, "k", "a", V{N: 99}); err != nil {
		t.Fatal(err)
	}
	for c.all()[3-li-bi].applied() < l.applied() {
		time.Sleep(time.Millisecond)
	}
	for b.r.State() != raft.Candidate {
		if ctx.Err() != nil {
			t.Fatal("the node on its own did not become a candidate")
		}
		time.Sleep(time.Millisecond)
	}
	// The snapshot arrives, and nothing else from the leader.
	snaps, err := c.disks[li].snaps.List()
	if err != nil {
		t.Fatal(err)
	}
	m, rc, err := c.disks[li].snaps.Open(snaps[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	resp := make(chan raft.RPCResponse, 1)
	b.gate.transport.(*simTransport).ch <- raft.RPC{RespChan: resp, Reader: rc, Command: &raft.InstallSnapshotRequest{
		RPCHeader:       raft.RPCHeader{ProtocolVersion: raft.ProtocolVersionMax, ID: []byte(l.id), Addr: []byte(l.addr)},
		SnapshotVersion: m.Version, Term: l.r.CurrentTerm(), Leader: []byte(l.addr),
		LastLogIndex: m.Index, LastLogTerm: m.Term, Size: m.Size,
		Configuration: raft.EncodeConfiguration(m.Configuration), ConfigurationIndex: m.ConfigurationIndex,
	}}
	if a := <-resp; a.Error != nil || !a.Response.(*raft.InstallSnapshotResponse).Success {
		t.Fatalf("snapshot: %+v", a)
	}
	c.net.heal()
	c.net.isolate(leader)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if s := c.all()[3-li-bi]; b.leading() != nil || s.leading() != nil {
			return
		}
		if time.Now().After(end) {
			t.Fatal("two of three nodes run, and elect no leader", c.describe())
		}
	}
}

// A known limit of the raft library: a node refuses its vote to a member it has
// not heard of yet. If the leader fails right after it replaced a member, and
// before the third node learned of it, there is no leader until that one is
// back. Nothing is lost.
func TestLeaderLostRightAfterAReplacement(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 40*time.Second)
	a, l := c.leader()
	b, m := (a+1)%3, (a+2)%3
	c.converge()
	_ = c.all()[b].Close()
	if err := l.RemovePeer(ctx, addr(b)); err != nil {
		t.Fatal(err)
	}
	for c.all()[m].r.LastIndex() != l.r.LastIndex() || len(c.all()[m].members()) != 2 {
		time.Sleep(time.Millisecond)
	}
	p, q := raft.ServerAddress(addr(a)), raft.ServerAddress(addr(m))
	c.net.set(func() { c.net.cut[[2]raft.ServerAddress{p, q}], c.net.cut[[2]raft.ServerAddress{q, p}] = true, true })
	c.disks[b] = newDisk(t)
	s := c.start(b)
	if err := s.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	c.net.isolate(p)
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if s.leading() != nil {
			t.Fatal("elected: the limit is gone, update the documentation")
		}
		if c.all()[m].leading() != nil {
			t.Fatal("a node that lacks an acknowledged write leads")
		}
	}
	c.net.heal()
	for _, s := range c.all() {
		if err := s.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		if v, _, _ := s.Get(ctx, "k", "a"); v.N != 1 {
			t.Fatal("lost an acknowledged write")
		}
	}
}

// Replacing a wiped node starts by removing the member it was. If that cannot
// be stored on a majority, nothing is lost, and the replacement happens once it
// can.
func TestReplacementIsRetried(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 60*time.Second)
	failed := 0
	for round := range 6 {
		li, l := c.leader()
		b, third := (li+1)%3, (li+2)%3
		for { // the leader may change while the node before settles
			if _, err := l.Set(ctx, "k", fmt.Sprint(round), V{N: round}); err == nil {
				break
			} else if !errors.Is(err, ErrNotLeader) && !errors.Is(err, ErrUncertain) {
				t.Fatal(err)
			}
			li, l = c.leader()
			b, third = (li+1)%3, (li+2)%3
		}
		c.converge()

		// The wiped node does not count, so this leaves the leader alone.
		c.net.set(func() { c.net.noRaft = raft.ServerAddress(addr(third)) })
		s := c.wipe(b)
		err := l.AddPeer(ctxT(t, 2*time.Second), addr(b), addr(b))
		if err == nil {
			t.Fatal("a member was replaced without a majority")
		}
		if errors.Is(err, ErrUncertain) {
			failed++ // it was the leader when it began, and could not finish
		} else if !errors.Is(err, ErrNotLeader) {
			t.Errorf("AddPeer = %v, want ErrUncertain or ErrNotLeader", err)
		}
		c.net.set(func() { c.net.noRaft = "" })

		if err := s.Ready(ctx); err != nil {
			t.Fatalf("round %d: the wiped node did not come back: %v", round, err)
		}
		c.converge()
		if n, err := s.Count(ctx, "k"); err != nil || n != round+1 {
			t.Fatalf("round %d: %d of %d entries, %v", round, n, round+1, err)
		}
		for i, s := range c.all() {
			for len(s.members()) != 3 {
				if ctx.Err() != nil {
					t.Fatalf("round %d: node %d has members %v", round, i, s.members())
				}
				time.Sleep(time.Millisecond)
			}
		}
	}
	if failed == 0 {
		t.Error("the removal was never begun: not the case under test")
	}
}

// With two of three wiped, nothing can tell what the lost ones had
// acknowledged. The cluster must stop, not start again empty.
func TestTwoWipedNodesDoNotStartOver(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 20*time.Second)
	a, l := c.leader()
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	c.converge()
	_ = l.Close() // the survivor is away while the others start
	c.wipe((a + 1) % 3)
	c.wipe((a + 2) % 3)
	none := func(d time.Duration) {
		t.Helper()
		if i, s := c.leaderWithin(d); s != nil {
			t.Fatalf("node %d leads", i)
		}
	}
	none(time.Second)
	s := c.start(a)
	none(time.Second)
	if v, _, _ := s.Get(ctx, "k", "a"); v.N == 1 {
		return // applied from its log or snapshot
	}
	if last := s.r.LastIndex(); last < 2 {
		t.Fatalf("the survivor lost its log: last entry %d", last)
	}
}

func TestFirstStartNeedsEveryNode(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	for _, s := range c.all() {
		_ = s.Close()
	}
	for i := range 3 {
		c.disks[i] = newDisk(t)
	}
	c.start(0)
	c.start(2)
	if i, s := c.leaderWithin(time.Second); s != nil {
		t.Fatalf("node %d leads before all nodes were seen", i)
	}
	// And one node alone decides, so that no two can decide differently.
	c.net.set(func() { c.net.deaf = "n0" })
	c.start(1)
	if i, s := c.leaderWithin(time.Second); s != nil {
		t.Fatalf("node %d formed the cluster", i)
	}
	c.net.set(func() { c.net.deaf = "" })
	c.leader()
}

// Stopped between the two writes that form a cluster.
func TestHalfBootstrap(t *testing.T) {
	c := newSim(t, 1, none(), Config{})
	_ = c.all()[0].Close()
	c.disks[0] = newDisk(t)
	_ = c.disks[0].stab.SetUint64([]byte("CurrentTerm"), 1)
	c.start(0)
	c.leader()
}

func TestMemberChangeErrors(t *testing.T) {
	c := newSim(t, 3, none(), Config{Heartbeat: time.Second})
	li, l := c.leader()
	c.net.isolate(raft.ServerAddress(addr(li)))
	ctx := ctxT(t, 50*time.Millisecond)
	if err := l.RemovePeer(ctx, addr((li+1)%3)); !errors.Is(err, ErrUncertain) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("RemovePeer without a majority: %v", err)
	}
	c.net.heal()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := l.AddPeer(context.Background(), "x", "x"); !errors.Is(err, store.ErrClosed) {
		t.Errorf("AddPeer after Close: %v", err)
	}
	if err := l.RemovePeer(context.Background(), "x"); !errors.Is(err, store.ErrClosed) {
		t.Errorf("RemovePeer after Close: %v", err)
	}
}

// A change of the members that no majority has yet is not a success, however
// often it is asked for, and waiting behind it ends with ctx.
func TestMemberChangeWithoutAMajority(t *testing.T) {
	c := newSim(t, 3, none(), Config{Heartbeat: 6 * time.Second})
	bg := ctxT(t, 60*time.Second)
	li, l := c.leaderWithin(30 * time.Second)
	c.disks = append(c.disks, newDisk(t))
	c.mu.Lock()
	c.nodes = append(c.nodes, nil)
	c.mu.Unlock()
	c.start(3)
	if err := l.Sync(bg); err != nil {
		t.Fatal(err)
	}
	// Raft's own calls only: nodes still answer when asked who they are.
	c.net.set(func() { c.net.noRaft = raft.ServerAddress(addr(li)) })
	within := func(what string, call func(context.Context) error) error {
		ctx, cancel := context.WithTimeout(bg, 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := call(ctx)
		if d := time.Since(start); d > 250*time.Millisecond {
			t.Errorf("%s returned after %v", what, d)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v", what, err)
		}
		return err
	}
	add := func(ctx context.Context) error { return l.AddPeer(ctx, "n3", "n3") }
	remove := func(ctx context.Context) error { return l.RemovePeer(ctx, addr((li+1)%3)) }
	if err := within("AddPeer", add); !errors.Is(err, ErrUncertain) {
		t.Errorf("AddPeer: %v", err)
	}
	if len(l.members()) != 4 {
		t.Fatal("the change is not in the log")
	}
	_ = within("AddPeer again", add)
	// Raft takes one change at a time, so this one never starts.
	if err := within("RemovePeer", remove); errors.Is(err, ErrUncertain) {
		t.Errorf("RemovePeer: %v", err)
	}
	// Nor does one that waits for another caller.
	waiting, stop := context.WithCancel(bg)
	done := make(chan error)
	go func() { done <- add(waiting) }()
	time.Sleep(50 * time.Millisecond)
	_ = within("AddPeer behind another", add)
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("AddPeer cancelled: %v", err)
	}

	c.net.heal()
	for { // whoever leads by now
		_, l = c.leaderWithin(30 * time.Second)
		err := l.AddPeer(bg, "n3", "n3")
		if err == nil {
			break
		}
		if !errors.Is(err, ErrNotLeader) && !errors.Is(err, ErrUncertain) {
			t.Fatalf("AddPeer with a majority: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(l.members()); n != 4 {
		t.Errorf("%d members: a change that never started was made", n)
	}
}

func TestAddAndRemovePeer(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 20*time.Second)
	c.leader()
	// A fourth node, which the others do not have in Peers.
	c.cfg.Peers = map[string]string{"n0": "n0", "n1": "n1", "n2": "n2", "n3": "n3"}
	c.disks = append(c.disks, newDisk(t))
	c.mu.Lock()
	c.nodes = append(c.nodes, nil)
	c.mu.Unlock()
	s := c.start(3)
	time.Sleep(300 * time.Millisecond)
	if len(s.members()) != 0 {
		t.Fatal("an unknown node joined by itself")
	}
	li, l := c.leader()
	if err := l.AddPeer(ctx, "n3", "n2"); err == nil {
		t.Fatal("added a node under another's name")
	}
	if err := l.AddPeer(ctx, "n3", "nowhere"); err == nil {
		t.Fatal("added a node that does not answer")
	}
	for range 2 { // again changes nothing
		if err := l.AddPeer(ctx, "n3", "n3"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(l.members()); n != 4 {
		t.Fatalf("%d members", n)
	}
	gone := (li + 1) % 3
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := l.RemovePeer(cancelled, addr(gone)); err != context.Canceled { // it did not start
		t.Errorf("RemovePeer: %v", err)
	}
	if err := l.RemovePeer(ctx, addr(gone)); err != nil {
		t.Fatal(err)
	}
	if n := len(l.members()); n != 3 {
		t.Fatalf("%d members", n)
	}
	if a := l.answer(message{Op: "?"}); a.Err == "" {
		t.Error("unknown request accepted")
	}
}

// ---- real transport and files

var nextPort atomic.Int64

// ports avoids the range that the system takes outgoing connections from, and
// what this process or probably another one has given out: a stopped node could
// find its port taken when it starts again.
func ports(t testing.TB, n int) map[string]string {
	peers := map[string]string{}
	for i := 0; i < n; {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", 10000+(int64(os.Getpid())*997+nextPort.Add(1))%20000))
		if err != nil {
			continue
		}
		peers[addr(i)] = l.Addr().String()
		defer l.Close()
		i++
	}
	return peers
}

func realCluster(t testing.TB, n int, tc *tls.Config, tweak func(*Config)) []*Store[V] {
	dir, peers := t.TempDir(), ports(t, n)
	var out []*Store[V]
	for id := range peers {
		cfg := Config{ID: id, Peers: peers, Dir: filepath.Join(dir, id), TLS: tc, Heartbeat: 200 * time.Millisecond}
		if tweak != nil {
			tweak(&cfg)
		}
		s, err := Open[V](cfg, none())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		out = append(out, s)
	}
	return out
}

func leaderOf(t testing.TB, ss []*Store[V]) *Store[V] {
	for range 5000 {
		for _, s := range ss {
			if s.leading() != nil {
				return s
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("no leader")
	return nil
}

func selfSigned(t testing.TB) *tls.Config {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(crand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		RootCAs: pool, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}
}

func TestTLS(t *testing.T) {
	good := selfSigned(t)
	ss := realCluster(t, 3, good, nil)
	l := leaderOf(t, ss)
	ctx := ctxT(t, 10*time.Second)
	if _, err := l.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	target := l.peerHosts["n0"]
	for name, cfg := range map[string]*tls.Config{"other CA": selfSigned(t), "no certificate": {RootCAs: good.RootCAs}} {
		conn, err := tls.Dial("tcp", target, cfg)
		if err == nil {
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			_, err = conn.Read(make([]byte, 1))
			_ = conn.Close()
		}
		var ne net.Error
		if err == nil || errors.As(err, &ne) && ne.Timeout() {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
}

// The listener is reachable by anything: it must shrug off what is not a peer.
func TestListenerRefuses(t *testing.T) {
	ss := realCluster(t, 1, nil, nil)
	l := leaderOf(t, ss)
	host := l.peerHosts["n0"]
	frame := func(kind byte, s string) []byte {
		return append(binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(s))), s...)
	}
	for name, b := range map[string][]byte{
		"http": []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), "other identity": frame(kindRaft, host+"#old"),
		"no identity": frame(kindRaft, host), "bad message": frame(kindMessage, "{"), "huge": {kindRaft, 255, 255, 255, 255},
	} {
		c, err := net.Dial("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write(b)
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = c.Read(make([]byte, 1))
		var ne net.Error
		if err == nil || errors.As(err, &ne) && ne.Timeout() {
			t.Errorf("%s: not refused: %v", name, err)
		}
		_ = c.Close()
	}
	idle, _ := net.Dial("tcp", host) // says nothing: must not hold up Close
	defer idle.Close()
	start := time.Now()
	if err := l.Close(); err != nil || time.Since(start) > 2*time.Second {
		t.Errorf("Close: %v after %v", err, time.Since(start))
	}
}

func TestOpenErrors(t *testing.T) {
	p := ports(t, 1)
	for name, c := range map[string]Config{
		"not a peer": {ID: "x", Peers: p, Dir: t.TempDir()},
		"no dir":     {ID: "n0", Peers: p},
		"bad dir":    {ID: "n0", Peers: p, Dir: "/dev/null/x"},
		"bad bind":   {ID: "n0", Peers: p, Dir: t.TempDir(), Bind: "256.0.0.1:1"},
		"timeouts":   {ID: "n0", Peers: p, Dir: t.TempDir(), Heartbeat: time.Microsecond},
	} {
		if s, err := Open[V](c, none()); err == nil {
			t.Errorf("%s: no error", name)
			_ = s.Close()
		}
	}
	// Two nodes on one directory, and the directory is free again after Close.
	c := Config{ID: "n0", Peers: p, Dir: t.TempDir()}
	s, err := Open[V](c, none())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open[V](c, none()); err == nil {
		t.Error("the same directory was opened twice")
	}
	_ = s.Close()
	if s, err = Open[V](c, none()); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
}

func TestCorruptSnapshotFile(t *testing.T) {
	c := Config{ID: "n0", Peers: ports(t, 1), Dir: t.TempDir(), Heartbeat: 50 * time.Millisecond, TrailingLogs: 1}
	ctx := ctxT(t, 20*time.Second)
	s, err := Open[V](c, none())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.Lead(ctx)
	for i := range 10 {
		_, _ = s.Set(ctx, "k", fmt.Sprint(i), V{N: i})
	}
	if err := s.r.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	files, _ := filepath.Glob(filepath.Join(c.Dir, "snapshots", "*", "state.bin"))
	if len(files) != 1 {
		t.Fatal(files)
	}
	b, _ := os.ReadFile(files[0])
	b[len(b)/2] ^= 0xff
	_ = os.WriteFile(files[0], b, 0o600)
	if s, err := Open[V](c, none()); err == nil {
		_ = s.Close()
		t.Fatal("started from a corrupt snapshot")
	} else {
		t.Log(err)
	}
}

// sized returns values whose encoding is about mb megabytes in all.
func sized(mb int) map[string]V {
	m := map[string]V{}
	for i := range mb * 1000 {
		m[fmt.Sprint(i)] = V{Name: strings.Repeat("x", 1000), N: i}
	}
	return m
}

func TestLargestEntry(t *testing.T) {
	ss := realCluster(t, 3, nil, func(c *Config) { c.Heartbeat = 0 }) // the default
	l := leaderOf(t, ss)
	term := l.leading().term
	ctx := ctxT(t, 40*time.Second)
	if err := l.SetMany(ctx, "k", sized(9)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the limit: %v", err)
	}
	big := sized(7)
	if err := l.SetMany(ctx, "k", big); err != nil {
		t.Fatal(err)
	}
	for _, s := range ss {
		for {
			if m, _ := s.List(ctx, "k"); maps.Equal(m, big) {
				break
			}
			if ctx.Err() != nil {
				t.Fatal("a follower never got it")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if now := l.leading(); now == nil || now.term != term {
		t.Error("the leader lost its position")
	}
}

func TestEntrySizes(t *testing.T) {
	if os.Getenv("SIZES") == "" {
		t.Skip("a measurement")
	}
	for _, hb := range []time.Duration{200 * time.Millisecond, time.Second} {
		for _, mb := range []int{1, 8, 32, 100} {
			ss := realCluster(t, 3, nil, func(c *Config) { c.Heartbeat, c.MaxEntry = hb, 1<<30 })
			l := leaderOf(t, ss)
			term := l.leading().term
			start := time.Now()
			err := l.SetMany(ctxT(t, 20*time.Second), "k", sized(mb))
			d := time.Since(start)
			time.Sleep(hb)
			now := l.leading()
			t.Logf("heartbeat %v, %3d MB: %v, leader kept %v, err %v", hb, mb, d.Round(time.Millisecond), now != nil && now.term == term, err)
			for _, s := range ss {
				_ = s.Close()
			}
		}
	}
}

// With the newest snapshot damaged, raft falls back to the one before it. The
// log in between may be gone.
func TestOnlyNewestSnapshotCorrupt(t *testing.T) {
	for _, trailing := range []uint64{1, 1000} {
		t.Run(fmt.Sprintf("trailing=%d", trailing), func(t *testing.T) {
			c := Config{ID: "n0", Peers: ports(t, 1), Dir: t.TempDir(), Heartbeat: 50 * time.Millisecond, TrailingLogs: trailing}
			ctx := ctxT(t, 10*time.Second)
			s, err := Open[V](c, none())
			if err != nil {
				t.Fatal(err)
			}
			_, _ = s.Lead(ctx)
			for r := range 2 {
				for i := range 10 {
					_, _ = s.Set(ctx, "k", fmt.Sprint(r, i), V{N: i})
				}
				if err := s.r.Snapshot().Error(); err != nil {
					t.Fatal(err)
				}
			}
			_ = s.Close()
			files, _ := filepath.Glob(filepath.Join(c.Dir, "snapshots", "*", "state.bin"))
			slices.Sort(files)
			if len(files) != 2 {
				t.Fatal(files)
			}
			b, _ := os.ReadFile(files[1])
			b[len(b)/2] ^= 0xff
			_ = os.WriteFile(files[1], b, 0o600)
			s, err = Open[V](c, none())
			if err != nil {
				t.Logf("refused to start: %v", err)
				if trailing > 1 {
					t.Error("the log had everything needed")
				}
				return
			}
			defer s.Close()
			err = s.Ready(ctx)
			if n, _ := s.Count(ctx, "k"); n != 20 {
				t.Errorf("Ready = %v with %d of 20 entries", err, n)
			}
		})
	}
}

// Raft's main loop stores entries itself. While the disk hangs, it does not
// notice that it has lost the majority. Lead has to end anyway, but not if the
// others still follow.
func TestLeadEndsWhileTheDiskHangs(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	bg := context.Background()
	li, l := c.leader()
	c.converge()
	lead, err := l.Lead(bg)
	if err != nil {
		t.Fatal(err)
	}
	disk := c.disks[li].logs.(*flaky)
	disk.hang.Store(true)
	defer disk.hang.Store(false)
	go func() { _, _ = l.Set(bg, "k", "a", V{N: 1}) }() // which now hangs
	select {
	case <-lead.Done():
		t.Fatal("stopped leading, although the others follow")
	case <-time.After(4 * c.cfg.Heartbeat):
	}
	c.net.isolate(raft.ServerAddress(addr(li)))
	start := time.Now()
	select {
	case <-lead.Done():
		if d := time.Since(start); d > 2*c.cfg.Heartbeat {
			t.Errorf("noticed after %v", d)
		}
	case <-time.After(5 * time.Second):
		t.Error("still leads")
	}
	c.net.heal()
	disk.hang.Store(false)
	for _, s := range c.all() {
		if err := s.Ready(ctxT(t, 20*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	c.converge()
}

// The disk hangs until Lead has ended, and nobody else took over: the node
// leads again.
func TestLeadsAgainAfterTheDiskHung(t *testing.T) {
	c := newSim(t, 3, none(), Config{Heartbeat: time.Second})
	li, l := c.leader()
	c.converge()
	old := l.leading()
	l.lost(old) // as the check that found it does
	if old.ctx.Err() == nil {
		t.Fatal("still leads")
	}
	if i, _ := c.leader(); i != li {
		t.Fatalf("node %d leads", i)
	}
}

// A follower has entries of a deposed leader. The new one makes it replace
// them: it removes them, and then its disk fails for a moment. The
// library's idea of its log is now wrong, so the node must stop.
func TestDiskErrorAfterTruncation(t *testing.T) {
	c := newSim(t, 3, none(), Config{})
	ctx := ctxT(t, 40*time.Second)
	li, l := c.leader()
	c.converge()
	c.net.isolate(raft.ServerAddress(addr(li)))
	for i := range 5 { // these reach its own log only
		go func() { _, _ = l.Set(ctx, "k", fmt.Sprint("lost", i), V{N: 1}) }()
	}
	before := l.r.LastIndex()
	for l.r.LastIndex() < before+5 && l.leading() != nil {
		time.Sleep(time.Millisecond)
	}
	ni, n := li, l
	for ; ni == li; ni, n = c.leader() {
		time.Sleep(time.Millisecond)
	}
	if _, err := n.Set(ctx, "k", "a", V{N: 1}); err != nil {
		t.Fatal(err)
	}
	// Stopped before the leader reaches it, the old one starts with its tail.
	d := c.disks[li].logs.(*flaky)
	last, _ := d.LastIndex()
	d.afterCut.Store(true)
	c.net.set(func() { clear(c.net.cut) })
	for !d.logs.Load() { // it was cut
		if ctx.Err() != nil {
			t.Fatal("nothing was removed")
		}
	}
	now, _ := d.LastIndex()
	t.Logf("log ended at %d, now at %d", last, now)
	if now >= last {
		t.Fatal("nothing was removed")
	}
	d.afterCut.Store(false)
	d.logs.Store(false)
	for l.Err() == nil {
		if ctx.Err() != nil {
			t.Fatal("the node goes on with a log it does not have")
		}
		time.Sleep(time.Millisecond)
	}
	if !errors.Is(l.Err(), errDisk) {
		t.Fatal(l.Err())
	}
	_ = l.Close()
	if err := c.start(li).Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if st := c.converge(); len(st["k"]) != 1 {
		t.Fatalf("%v", st)
	}
}
