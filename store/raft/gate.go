package raft

import (
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
)

// The library (v1.8.0) installs any snapshot the leader sends. A leader that
// missed a reply can send one from before what this node has applied. The
// library then goes back to it, looks for the entries that follow, and panics
// if this node has already deleted them.
//
// gate stands between the transport and the library, and handles that case as
// the raft paper does: such a snapshot is acknowledged without being installed,
// and entries this node no longer keeps are taken as matching. They do match:
// what is applied is committed, and every leader has all committed entries.
//
// On the way out, it limits the size of a request: the library sends up to 64
// entries at once, however large, and all of them again if the connection
// breaks. Not by much, as it also reads all 64 again for the next request.

type transport interface {
	raft.Transport
	raft.WithPreVote
	raft.WithClose
}

type gate struct {
	transport
	most int // bytes of entries in one request, unless a single one is larger

	patience time.Duration // for the next part of a snapshot
	stuck    func()        // ends the connection it comes from, if set
	logs     *logStore
	out      chan raft.RPC
	done     chan struct{}
}

func newGate(t transport, logs *logStore) *gate {
	return &gate{transport: t, logs: logs, out: make(chan raft.RPC), done: make(chan struct{})}
}

// AppendEntries implements raft.Transport. It takes entries that do not fit out
// of q, where the library looks up what was sent; it sends the rest next.
func (g *gate) AppendEntries(id raft.ServerID, to raft.ServerAddress, q *raft.AppendEntriesRequest, a *raft.AppendEntriesResponse) error {
	size := 0
	for i, l := range q.Entries {
		if size += len(l.Data) + len(l.Extensions); i > 0 && size > g.most {
			clear(q.Entries[i:]) // they may be large
			q.Entries = q.Entries[:i]
			break
		}
	}
	if n := len(q.Entries); n > 0 {
		// The library commits up to this index whatever the follower has there,
		// be it an entry this request did not replace.
		q.LeaderCommitIndex = min(q.LeaderCommitIndex, q.Entries[n-1].Index)
	}
	return g.transport.AppendEntries(id, to, q, a)
}

// Consumer implements raft.Transport.
func (g *gate) Consumer() <-chan raft.RPC { return g.out }

// run passes calls on one at a time, as the library handles them, so that what
// it looks at does not change before the library has seen the call.
func (g *gate) run(r *raft.Raft) {
	for {
		var rpc raft.RPC
		select {
		case rpc = <-g.transport.Consumer():
		case <-g.done:
			return
		}
		if g.logs.broken.Load() {
			return // the node is stopping
		}
		if rpc.Reader != nil && g.stuck != nil {
			rpc.Reader = &impatient{rpc.Reader, g}
		}
		switch q := rpc.Command.(type) {
		case *raft.InstallSnapshotRequest:
			// The library notes the leader, but does not become its follower if it
			// is a candidate, as it does for entries. Only a follower forgets a
			// leader that is gone: until then, this node would refuse its vote to
			// all others. So announce the leader with a request without entries.
			hello := &raft.AppendEntriesRequest{RPCHeader: q.RPCHeader, Term: q.Term}
			if _, ok := g.pass(raft.RPC{Command: hello}); !ok {
				return
			}
			if q.Term >= r.CurrentTerm() && q.LastLogIndex <= r.AppliedIndex() && g.kept(q.LastLogIndex, r.AppliedIndex()) != nil {
				_, _ = io.Copy(io.Discard, rpc.Reader)
				rpc.Respond(&raft.InstallSnapshotResponse{Term: r.CurrentTerm(), Success: true}, nil)
				continue
			}
		case *raft.AppendEntriesRequest:
			rpc.Command = g.skipDeleted(q, r.AppliedIndex())
		}
		a, ok := g.pass(rpc)
		if !ok {
			return
		}
		rpc.RespChan <- a
	}
}

// pass has the library handle a call. It returns false once the gate is closed.
func (g *gate) pass(rpc raft.RPC) (a raft.RPCResponse, ok bool) {
	own := make(chan raft.RPCResponse, 1)
	rpc.RespChan = own
	select {
	case g.out <- rpc:
	case <-g.done:
		return a, false
	}
	select {
	case a = <-own:
		return a, true
	case <-g.done:
		return a, false
	}
}

// kept returns the oldest entry from index from to index to in the log.
func (g *gate) kept(from, to uint64) *raft.Log {
	first, err := g.logs.FirstIndex()
	if err != nil || first == 0 {
		return nil
	}
	for i := max(from, first); i <= to; i++ { // more than once only after a gap, which a snapshot leaves
		var l raft.Log
		if g.logs.GetLog(i, &l) == nil {
			return &l
		}
	}
	return nil
}

// skipDeleted moves the start of a request that lies in the deleted part of the
// log to the oldest entry that is left.
func (g *gate) skipDeleted(q *raft.AppendEntriesRequest, applied uint64) *raft.AppendEntriesRequest {
	if q.PrevLogEntry == 0 || q.PrevLogEntry >= applied {
		return q
	}
	l := g.kept(q.PrevLogEntry, applied)
	if l == nil || l.Index == q.PrevLogEntry {
		return q
	}
	c := *q
	last := q.PrevLogEntry + uint64(len(q.Entries))
	c.Entries = c.Entries[min(l.Index-q.PrevLogEntry, uint64(len(q.Entries))):]
	c.PrevLogEntry, c.PrevLogTerm = l.Index, l.Term
	c.LeaderCommitIndex = min(c.LeaderCommitIndex, max(last, l.Index)) // nothing beyond is known to match
	return &c
}

// impatient reads a snapshot. The library does so in its main loop, without a
// limit: if the connection has died without a sign, the node would do nothing
// else any more.
type impatient struct {
	io.Reader
	g *gate
}

func (r *impatient) Read(b []byte) (int, error) {
	t := time.AfterFunc(r.g.patience, r.g.stuck)
	defer t.Stop()
	return r.Reader.Read(b)
}

func (g *gate) close() error { close(g.done); return nil }

// logStore helps the library out in two more places.
type logStore struct {
	raft.LogStore
	applied func() uint64
	stop    func(error)
	cut     bool // the end was removed, and nothing stored since
	broken  atomic.Bool
}

// DeleteRange is called for two reasons. Old entries, which are all applied,
// make room after a snapshot; the last of them is kept, to give gate an entry
// to go by. Entries that the leader does not have are replaced, and those are
// never applied.
func (s *logStore) DeleteRange(from, to uint64) error {
	if to <= s.applied() {
		if to--; to < from {
			return nil
		}
		return s.LogStore.DeleteRange(from, to)
	}
	if err := s.LogStore.DeleteRange(from, to); err != nil {
		return err
	}
	s.cut = true // only the library's main loop gets here, and to StoreLogs
	return nil
}

// StoreLogs stops the node if it fails after entries were removed for the new
// ones. The library would go on as if it still had those: it would never catch
// up, or acknowledge entries without the ones before them. A restart, which
// reads the log again, repairs it.
func (s *logStore) StoreLogs(l []*raft.Log) error {
	err := s.LogStore.StoreLogs(l)
	if err == nil {
		s.cut = false
	} else if s.cut {
		s.broken.Store(true)
		s.stop(fmt.Errorf("raft: cannot replace log entries, restart needed: %w", err))
	}
	return err
}

func (s *logStore) StoreLog(l *raft.Log) error { return s.StoreLogs([]*raft.Log{l}) }
