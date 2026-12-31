package raft

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/store"
)

// logOf has entries from to to, all of term 1.
func logOf(t *testing.T, from, to uint64) *logStore {
	s := &logStore{LogStore: raft.NewInmemStore(), applied: func() uint64 { return 7 }, stop: func(err error) { t.Error(err) }}
	for i := from; i <= to; i++ {
		if err := s.StoreLog(&raft.Log{Index: i, Term: 1}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestDeletingFromTheStartKeepsOneMore(t *testing.T) {
	s := logOf(t, 1, 10)
	for range 2 { // the second time there is nothing left to delete
		if err := s.DeleteRange(1, 6); err != nil {
			t.Fatal(err)
		}
		if first, _ := s.FirstIndex(); first != 6 {
			t.Fatalf("the log starts at %d", first)
		}
	}
	if err := s.DeleteRange(6, 6); err != nil || s.cut {
		t.Fatal(err, s.cut)
	}
	if err := s.DeleteRange(6, 7); err != nil || s.cut {
		t.Fatal(err, s.cut)
	}
	if err := s.DeleteRange(8, 10); err != nil || !s.cut { // the end goes as told
		t.Fatal(err, s.cut)
	}
	if last, _ := s.LastIndex(); last != 7 {
		t.Fatalf("the log ends at %d", last)
	}
	if err := s.DeleteRange(7, 7); err != nil { // applied, and all there is
		t.Fatal(err)
	}
	if first, _ := s.FirstIndex(); first != 7 {
		t.Fatalf("the log starts at %d", first)
	}
}

type sentTo struct {
	transport
	q raft.AppendEntriesRequest
}

func (s *sentTo) AppendEntries(_ raft.ServerID, _ raft.ServerAddress, q *raft.AppendEntriesRequest, _ *raft.AppendEntriesResponse) error {
	s.q = *q
	return nil
}

func TestRequestsStaySmall(t *testing.T) {
	for _, tc := range []struct {
		sizes        []int
		commit       uint64
		n            int
		commitsUntil uint64
	}{
		{nil, 9, 0, 9}, // a request without entries tells how far it is
		{[]int{10, 10, 10}, 9, 3, 7},
		{[]int{50, 50, 1}, 9, 2, 6},
		{[]int{50, 51, 1}, 5, 1, 5},
		{[]int{500, 1}, 9, 1, 5}, // one always goes
		{[]int{500}, 2, 1, 2},
	} {
		to := &sentTo{}
		g := newGate(to, nil)
		g.most = 100
		q := &raft.AppendEntriesRequest{PrevLogEntry: 4, LeaderCommitIndex: tc.commit}
		for i, n := range tc.sizes {
			q.Entries = append(q.Entries, &raft.Log{Index: uint64(5 + i), Data: make([]byte, n)})
		}
		if err := g.AppendEntries("", "", q, nil); err != nil {
			t.Fatal(err)
		}
		if len(to.q.Entries) != tc.n || len(q.Entries) != tc.n || to.q.LeaderCommitIndex != tc.commitsUntil {
			t.Errorf("%v: sent %d, kept %d, commit %d", tc.sizes, len(to.q.Entries), len(q.Entries), to.q.LeaderCommitIndex)
		}
	}
}

func TestSkipDeleted(t *testing.T) {
	request := func(prev uint64, n int, commit uint64) *raft.AppendEntriesRequest {
		q := &raft.AppendEntriesRequest{PrevLogEntry: prev, PrevLogTerm: 9, LeaderCommitIndex: commit}
		for i := range n {
			q.Entries = append(q.Entries, &raft.Log{Index: prev + 1 + uint64(i), Term: 9})
		}
		return q
	}
	g := newGate(nil, logOf(t, 20, 40)) // of which 30 are applied
	for _, c := range []struct {
		name                 string
		prev                 uint64
		n                    int
		commit               uint64
		wantPrev, wantCommit uint64
		wantN                int
	}{
		{"all of it deleted", 5, 3, 100, 20, 20, 0},
		{"ends at the oldest", 15, 5, 100, 20, 20, 0},
		// The node has more, 27 to 40. It must not take that for confirmed.
		{"goes on after it", 15, 11, 100, 20, 26, 6},
		{"an older commit stays", 15, 11, 22, 20, 22, 6},
		{"no entries", 5, 0, 100, 20, 20, 0},
		{"still there", 25, 3, 100, 25, 100, 3},
		{"not applied yet", 35, 3, 100, 35, 100, 3},
		{"from the very start", 0, 3, 100, 0, 100, 3},
	} {
		q := request(c.prev, c.n, c.commit)
		r := g.skipDeleted(q, 30)
		if r.PrevLogEntry != c.wantPrev || r.LeaderCommitIndex != c.wantCommit || len(r.Entries) != c.wantN {
			t.Errorf("%s: after %d, commit %d, %d entries", c.name, r.PrevLogEntry, r.LeaderCommitIndex, len(r.Entries))
		}
		if len(r.Entries) > 0 && r.Entries[0].Index != r.PrevLogEntry+1 {
			t.Errorf("%s: %d follows %d", c.name, r.Entries[0].Index, r.PrevLogEntry)
		}
		if q.PrevLogEntry != c.prev || len(q.Entries) != c.n {
			t.Errorf("%s: the request itself was changed", c.name)
		}
	}
	// Nothing to go by: left to the library.
	if r := newGate(nil, logOf(t, 1, 0)).skipDeleted(request(5, 3, 100), 30); r.PrevLogEntry != 5 {
		t.Errorf("after %d with an empty log", r.PrevLogEntry)
	}
}

// An answer that was on its way when a call came may be from before the write
// that call has to see.
func TestSharedDoesNotUseARunningQuestion(t *testing.T) {
	started, answer := make(chan struct{}, 10), make(chan uint64)
	s := &shared{ask: func() (uint64, error) { started <- struct{}{}; return <-answer, nil }}
	got := make(chan uint64, 10)
	call := func() { i, _ := s.do(context.Background()); got <- i }
	go call()
	<-started
	for range 5 {
		go call()
	}
	for { // until they wait for the next one
		s.mu.Lock()
		waiting := s.next != nil
		s.mu.Unlock()
		if waiting {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	answer <- 1
	if i := <-got; i != 1 {
		t.Fatal(i)
	}
	select {
	case i := <-got:
		t.Fatalf("a later call got the earlier answer %d", i)
	case <-started:
	}
	answer <- 2
	for range 5 {
		if i := <-got; i != 2 {
			t.Fatal(i)
		}
	}
	if len(started) > 0 {
		t.Error("five calls did not share one question")
	}
}

func TestOneTimeoutEndsTheIdleConnections(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close() // accepts, and never answers
	own, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := newMux(own, nil, "me", nil)
	defer m.Close()
	m.patience = 100 * time.Millisecond
	to := raft.ServerAddress(ln.Addr().String() + "#a")
	dial := func(to raft.ServerAddress, busy bool) *raftConn {
		c, err := m.Dial(to, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		r := c.(*raftConn)
		if busy {
			if _, err := r.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
		return r
	}
	first, idle, busy, other := dial(to, true), dial(to, false), dial(to, true), dial(to+"b", false)
	_ = first.SetDeadline(time.Now().Add(time.Hour)) // what raft allows
	start := time.Now()
	if _, err := first.Read(make([]byte, 1)); err == nil {
		t.Fatal("no timeout")
	}
	if d := time.Since(start); d < 90*time.Millisecond || d > 5*time.Second {
		t.Errorf("waited %v", d)
	}
	open := func(c *raftConn) bool {
		_ = c.Conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		_, err := c.Conn.Read(make([]byte, 1))
		return errors.Is(err, os.ErrDeadlineExceeded)
	}
	for end := time.Now().Add(5 * time.Second); open(idle); {
		if time.Now().After(end) {
			t.Fatal("an idle connection to the same node is still open")
		}
	}
	if !open(busy) || !open(other) {
		t.Error("a connection that is in use, or to another node, was closed")
	}
	for _, c := range []*raftConn{first, idle, busy, other} {
		_ = c.Close()
	}
	if len(m.raft) != 0 {
		t.Errorf("%d connections remembered", len(m.raft))
	}
}

// A large request may take long, but not if nothing of it gets through.
func TestStuckRequest(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := newMux(ln, nil, "x", nil)
	defer m.Close()
	quiet, err := net.Listen("tcp", "127.0.0.1:0") // nobody reads what it gets
	if err != nil {
		t.Fatal(err)
	}
	defer quiet.Close()
	c, err := m.Dial(raft.ServerAddress(quiet.Addr().String()+"#a"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Hour)) // what raft allows
	start := time.Now()
	if _, err := c.Write(make([]byte, 64<<20)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Write: %v", err)
	}
	if d := time.Since(start); d > callTimeout+3*time.Second {
		t.Errorf("gave up after %v", d)
	}
}

// See Open: with pipelining, Close and replication can block for ever.
func TestNoPipelining(t *testing.T) {
	ss := realCluster(t, 1, nil, nil)
	s := leaderOf(t, ss)
	g := s.gate
	if _, err := g.AppendEntriesPipeline("x", "127.0.0.1:1#x"); !errors.Is(err, raft.ErrPipelineReplicationNotSupported) {
		t.Fatal(err)
	}
}

// Writes, leadership changes, and Close at the same moment: Close returns, and so
// does every write.
func TestCloseWhileWriting(t *testing.T) {
	c := newSim(t, 1, none(), Config{Heartbeat: 20 * time.Millisecond})
	for range 150 {
		_, s := c.leader()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for {
					if _, err := s.Set(context.Background(), "k", "a", V{N: rand.Int()}); errors.Is(err, store.ErrClosed) {
						return
					}
				}
			})
		}
		wg.Go(func() {
			for range 5 {
				select {
				case s.regreet <- struct{}{}:
				case <-s.down:
				}
			}
		})
		time.Sleep(rand.N(2 * time.Millisecond))
		done := make(chan struct{})
		go func() { _ = s.Close(); wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("Close or a write does not return")
		}
		c.start(0)
	}
}

// A question on a kept connection that has gone silent is soon asked again on a
// new one.
func TestCallLeavesASilentConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := newMux(ln, nil, "me", nil)
	defer m.Close()
	m.handle(func(q message) answer { return answer{ID: q.ID} })
	p := newProxy(t, ln.Addr().String())
	host := p.Addr().String()
	ask := func() {
		a, err := m.call(ctxT(t, 10*time.Second), host, message{ID: "x"})
		if err != nil || a.ID != "x" {
			t.Fatal(a, err)
		}
	}
	ask()
	ask()
	if n := p.n.Load(); n != 1 {
		t.Fatalf("%d connections for two questions", n)
	}
	p.silence()
	start := time.Now()
	ask()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %v", d)
	}
}
