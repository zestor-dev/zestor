package raft

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"go.etcd.io/bbolt"
)

// Config describes one node.
type Config struct {
	ID    string
	Peers map[string]string // ID to host:port, this node included. The same on every node.
	Dir   string            // where the log, the votes, and the snapshots are kept
	Bind  string            // listen address, if not the one in Peers
	TLS   *tls.Config       // used both to accept and to dial, if set; without it, any host can join in
	Codec codec.Codec       // JSON if nil

	// Heartbeat is how long without a leader before an election. A leader that
	// cannot reach a majority steps down after half of it. Default 1s.
	Heartbeat time.Duration

	SnapshotThreshold uint64 // entries between snapshots; default 8192
	TrailingLogs      uint64 // entries kept after one; default 10240
	SnapshotInterval  time.Duration
	LogOutput         io.Writer // nil discards

	// MaxEntry is the largest encoded size of one write, in bytes. An entry is
	// sent and stored whole, and one that takes too long costs the leader its
	// followers. The same on every node. Default 8 MiB.
	MaxEntry int

	// Allow, if set, is asked about every connection once its certificate has
	// been verified, and refuses it with an error. So it can keep a client from
	// taking part in the cluster, which any host that connects otherwise can.
	// It needs TLS.
	Allow func(Role, tls.ConnectionState) error

	// Errors are the ones, such as those of validators, that errors.Is finds in
	// what a client returns. Give the client the same.
	Errors []error

	// Changed by tests.
	wait time.Duration // for raft's calls; default 10s
	most int           // see gate; default 16 MiB
}

// Role is what a connection is used for.
type Role int

const (
	RoleMember Role = iota // of the cluster
	RoleClient             // see Dial
)

func (c Config) raft() *raft.Config {
	rc := raft.DefaultConfig()
	rc.LocalID = raft.ServerID(c.ID)
	rc.BatchApplyCh = true
	// A leader may remove itself. Raft would shut down then, without a word to
	// this package or an answer to all the writes, and could not be added again.
	rc.ShutdownOnRemove = false
	if c.LogOutput == nil {
		c.LogOutput = io.Discard
	}
	rc.LogOutput = c.LogOutput
	if c.Heartbeat > 0 {
		rc.HeartbeatTimeout, rc.ElectionTimeout = c.Heartbeat, c.Heartbeat
		rc.LeaderLeaseTimeout = c.Heartbeat / 2
		rc.CommitTimeout = min(rc.CommitTimeout, c.Heartbeat/10)
	}
	if c.SnapshotThreshold > 0 {
		rc.SnapshotThreshold = c.SnapshotThreshold
	}
	if c.TrailingLogs > 0 {
		rc.TrailingLogs = c.TrailingLogs
	}
	if c.SnapshotInterval > 0 {
		rc.SnapshotInterval = c.SnapshotInterval
	}
	return rc
}

// Open starts a node and returns at once; Ready waits until it is of use. The
// first time, the nodes in Peers form the cluster together. Afterwards the
// members are what the log in Dir says.
func Open[T any](c Config, o store.StoreOptions[T]) (_ *Store[T], err error) {
	addr, ok := c.Peers[c.ID]
	if !ok {
		return nil, fmt.Errorf("raft: %q is not in Peers", c.ID)
	}
	if c.Dir == "" {
		return nil, errors.New("raft: Dir is required")
	}
	if c.Allow != nil && c.TLS == nil {
		return nil, errors.New("raft: Allow needs TLS")
	}
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return nil, err
	}
	var closers []func() error
	defer func() {
		if err != nil {
			for _, f := range closers {
				_ = f()
			}
		}
	}()
	bolt, err := raftboltdb.New(raftboltdb.Options{
		Path: filepath.Join(c.Dir, "raft.db"),
		// Without a timeout, a file that another process holds blocks for ever.
		BoltOptions: &bbolt.Options{Timeout: 2 * time.Second},
	})
	if err != nil {
		return nil, err
	}
	closers = append(closers, bolt.Close)
	out := c.LogOutput
	if out == nil {
		out = io.Discard
	}
	snaps, err := raft.NewFileSnapshotStore(c.Dir, 2, out)
	if err != nil {
		return nil, err
	}
	ident, err := identity(bolt)
	if err != nil {
		return nil, err
	}
	bind := c.Bind
	if bind == "" {
		bind = addr
	}
	ln, err := net.Listen("tcp", bind)
	if err != nil {
		return nil, err
	}
	if c.TLS != nil {
		ln = tls.NewListener(ln, c.TLS)
	}
	m := newMux(ln, c.TLS, fullAddr(addr, ident), c.Allow)
	m.patience = max(m.patience, 2*c.Heartbeat)
	if c.wait == 0 {
		c.wait = 10 * time.Second
	}
	trans := raft.NewNetworkTransportWithConfig(&raft.NetworkTransportConfig{
		Stream: m, MaxPool: 3, Timeout: c.wait,
		Logger: hclog.New(&hclog.LoggerOptions{Name: "raft-net", Output: out}),
		// Never more than one. Pipelining (v1.8.0) can block for ever when a
		// follower refuses entries while the next ones are on their way: it
		// gets nothing any more, and Close does not return.
		MaxRPCsInFlight: 1,
	})
	closers = append(closers, trans.Close)
	s, err := open(c, o, bolt, bolt, snaps, trans, m, closers)
	if err == nil {
		s.stopServing = s.serveClients(&clients{m: m, done: make(chan struct{})}, c, out)
	}
	return s, err
}

func open[T any](c Config, o store.StoreOptions[T], logs raft.LogStore, stable raft.StableStore, snaps raft.SnapshotStore, tr transport, net peers, closers []func() error) (*Store[T], error) {
	if c.Codec == nil {
		c.Codec = &codec.JSON{}
	}
	s := newStore(o, c.Codec)
	own := &logStore{
		LogStore: logs,
		applied:  func() uint64 { <-s.opened; return s.r.AppliedIndex() },
		stop:     func(err error) { _ = s.fail(err) },
	}
	g := newGate(tr, own)
	if g.most = c.most; g.most == 0 {
		g.most = 16 << 20
	}
	s.closers = append([]func() error{g.close}, closers...)
	s.hangUp = func() {}
	if m, ok := net.(*mux); ok {
		g.stuck, g.patience = m.dropAccepted, max(m.patience, callTimeout)
		s.hangUp = func() { _ = tr.Close() }
	}
	s.id, s.addr, s.peerHosts, s.net = c.ID, tr.LocalAddr(), maps.Clone(c.Peers), net
	if s.maxEntry = c.MaxEntry; s.maxEntry <= 0 {
		s.maxEntry = 8 << 20
	}
	rc := c.raft()
	s.retry = rc.HeartbeatTimeout / 4
	s.lease = rc.LeaderLeaseTimeout
	notify := make(chan bool, 16)
	rc.NotifyCh = notify
	if err := undoHalfBootstrap(logs, stable, snaps); err != nil {
		return nil, err
	}
	var err error
	if s.r, err = newRaft(rc, fsm[T]{s}, own, stable, snaps, g); err != nil {
		return nil, err
	}
	s.gate = g
	go g.run(s.r)
	close(s.opened)
	net.handle(s.answer)
	s.wg.Go(func() { s.followLeadership(notify) })
	s.wg.Go(s.join)
	return s, nil
}

// undoHalfBootstrap resets the term of a node that has neither a log nor a
// vote. Forming a cluster stores the term first and the members next; stopped
// in between, raft would take the node for one that has data.
func undoHalfBootstrap(logs raft.LogStore, stable raft.StableStore, snaps raft.SnapshotStore) error {
	last, err := logs.LastIndex()
	if err != nil || last > 0 {
		return err
	}
	if l, err := snaps.List(); err != nil || len(l) > 0 {
		return err
	}
	if v, err := stable.Get([]byte("LastVoteCand")); err == nil && len(v) > 0 {
		return nil
	}
	if t, err := stable.GetUint64([]byte("CurrentTerm")); err != nil || t == 0 {
		return nil // "not found", or nothing to undo
	}
	return stable.SetUint64([]byte("CurrentTerm"), 0)
}

// newRaft turns the library's panic over missing log entries into an error.
func newRaft(rc *raft.Config, f raft.FSM, logs raft.LogStore, stable raft.StableStore, snaps raft.SnapshotStore, tr raft.Transport) (r *raft.Raft, err error) {
	defer func() {
		if p := recover(); p != nil {
			r, err = nil, fmt.Errorf("raft: the data of this node is damaged: %v", p)
		}
	}()
	return raft.NewRaft(rc, f, logs, stable, snaps, tr)
}

// ---- leadership

func (s *Store[T]) stopLeading() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endLead()
}

// endLead is called with mu held.
func (s *Store[T]) endLead() {
	if s.lead != nil {
		s.lead.cancel()
		for _, g := range s.lead.given {
			g.cancel()
		}
	}
	s.lead = nil
	s.leadChanged()
}

func (s *Store[T]) leadChanged() {
	close(s.leadCh)
	s.leadCh = make(chan struct{})
}

func (s *Store[T]) followLeadership(notify <-chan bool) {
	stop := func() {}
	leads := false
	for {
		select {
		case <-s.done:
			stop()
			return
		case leads = <-notify:
		case <-s.regreet:
		}
		stop()
		stop = func() {}
		s.stopLeading()
		if leads {
			ctx, cancel := context.WithCancel(context.Background())
			fin := make(chan struct{})
			go func() { defer close(fin); s.greet(ctx) }()
			stop = func() { cancel(); <-fin }
		}
	}
}

// greet logs an empty entry. Once it is applied here, so is every write that
// any earlier leader acknowledged.
func (s *Store[T]) greet(ctx context.Context) {
	for ctx.Err() == nil {
		res := s.logged(command{}.encode())
		if res.err == nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			select {
			case <-s.done:
				return
			default:
			}
			if ctx.Err() == nil && s.failed == nil {
				lctx, cancel := context.WithCancel(context.Background())
				s.lead = &leadership{
					term: res.term, ctx: lctx, cancel: cancel,
					given: map[any]lead{},
				}
				s.renewAll()
				s.leadChanged()
				l := s.lead
				s.checks.Go(func() { s.checkLead(l) })
				s.checks.Go(func() { s.expire(l) })
			}
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// checkLead ends a leadership that raft cannot end. Raft stops leading when it
// has not heard from a majority for lease. But the loop that checks this also
// writes to the disk: while the disk hangs, the node would believe it leads, for
// as long as it takes. So if the loop does not answer, ask the others.
func (s *Store[T]) checkLead(l *leadership) {
	var answered chan struct{}
	good := time.Now()
	for {
		start := time.Now()
		if answered == nil {
			answered = make(chan struct{})
			go func(ch chan struct{}) {
				_ = s.r.VerifyLeader().Error() // any answer shows that the loop runs
				close(ch)
			}(answered)
		}
		select {
		case <-l.ctx.Done():
			// Raft would not answer after it is shut down.
			select {
			case <-answered:
			case <-time.After(s.lease / 2):
			}
			return
		case <-answered:
			answered = nil
			good = start
			select {
			case <-l.ctx.Done():
				return
			case <-time.After(s.lease / 2):
			}
			continue
		case <-time.After(s.lease / 2):
		}
		if _, err := s.confirmLead(l, max(s.lease-time.Since(good), s.lease/4)); err == nil {
			good = start
		} else if time.Since(good) >= s.lease {
			s.lost(l)
			return
		}
	}
}

func (s *Store[T]) lost(l *leadership) {
	s.mu.Lock()
	if s.lead == l {
		s.endLead()
	}
	s.mu.Unlock()
	select {
	case s.regreet <- struct{}{}: // it may turn out that nobody took over
	default:
	}
}

// Lead blocks until this node leads and has applied every acknowledged write.
// The returned context is derived from ctx, and also ends when the node stops
// leading. Run the work of the leader with it, and call Lead again afterwards.
//
// A timeout on ctx limits the work too, not only the wait.
//
// The end is noticed by this node's clock, so a node that was suspended can
// believe it leads for a moment after another took over. Its writes fail.
func (s *Store[T]) Lead(ctx context.Context) (context.Context, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		select {
		case <-s.done:
			return nil, store.ErrClosed
		default:
		}
		s.mu.Lock()
		l, ch, failed := s.lead, s.leadCh, s.failed
		if l != nil && failed == nil {
			defer s.mu.Unlock()
			return s.give(ctx, l), nil
		}
		s.mu.Unlock()
		if failed != nil {
			return nil, failed
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.done:
			return nil, store.ErrClosed
		}
	}
}

// give derives a context from ctx that endLead ends before it returns, so that
// it has ended when TransferLeadership hands over. The same ctx gets the same
// one, so that calling Lead often costs nothing. Called with mu held.
func (s *Store[T]) give(ctx context.Context, l *leadership) context.Context {
	var key any = ctx
	if !reflect.ValueOf(ctx).Comparable() { // someone's own type
		key = new(byte)
	}
	if g, ok := l.given[key]; ok {
		return g.ctx
	}
	own, cancel := context.WithCancel(ctx)
	l.given[key] = lead{own, cancel}
	context.AfterFunc(own, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(l.given, key)
	})
	return own
}

// Leader returns the ID of the leader, or "" if this node knows of none.
func (s *Store[T]) Leader() string {
	_, id := s.r.LeaderWithID()
	return string(id)
}

// changed has raft start a change of the members, and waits for it or for ctx.
// Raft takes a change only once the one before is committed, and cannot be told
// to stop waiting for that. So start is called with a short limit, repeatedly.
func (s *Store[T]) changed(ctx context.Context, start func(limit time.Duration) raft.Future) error {
	err := raft.ErrEnqueueTimeout
	for errors.Is(err, raft.ErrEnqueueTimeout) {
		if ctx.Err() != nil {
			return ctx.Err() // it did not start
		}
		f := start(10 * time.Millisecond)
		if ctx.Done() == nil {
			err = s.outcome(f)
			continue
		}
		ch := make(chan error, 1)
		go func() { ch <- s.outcome(f) }()
		select {
		case err = <-ch:
			continue
		case <-ctx.Done():
		}
		select {
		case err = <-ch: // most likely that it did not start
		case <-time.After(10 * time.Millisecond):
			return fmt.Errorf("%w: %w", ErrUncertain, ctx.Err())
		}
	}
	switch {
	case errors.Is(err, raft.ErrNotLeader), errors.Is(err, raft.ErrLeadershipTransferInProgress):
		return s.notLeader()
	case errors.Is(err, raft.ErrLeadershipLost), errors.Is(err, raft.ErrRaftShutdown):
		return fmt.Errorf("%w: %w", ErrUncertain, err)
	}
	return err // nil, or raft refused the change
}

// Sync waits until this node, leading or not, has applied every write that was
// acknowledged before the call. The leader confirms with a majority that it
// still leads; another node asks the leader.
func (s *Store[T]) Sync(ctx context.Context) error {
	if err := s.enter(ctx); err != nil {
		return err
	}
	s.life.RUnlock() // Close does not wait for this
	fail := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %w", ErrNoLeader, err)
	}
	if s.leading() != nil {
		if _, err := s.confirm(ctx); err != nil {
			return fail(err)
		}
		return nil
	}
	want, err := s.asks.do(ctx)
	if err != nil {
		return fail(err)
	}
	t := time.NewTicker(time.Millisecond)
	defer t.Stop()
	for {
		s.mu.Lock()
		index, failed := s.index, s.failed
		s.mu.Unlock()
		if failed != nil {
			return failed
		}
		if index >= want {
			return nil
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return store.ErrClosed
		}
	}
}

// Ready calls Sync until it succeeds. A restarted node goes through its past
// states before that, and a new one is empty.
func (s *Store[T]) Ready(ctx context.Context) error {
	for pause := 5 * time.Millisecond; ; pause = min(2*pause, 100*time.Millisecond) {
		err := s.Sync(ctx)
		if !errors.Is(err, ErrNoLeader) {
			return err
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// TransferLeadership stops leading here, then hands over to another node.
func (s *Store[T]) TransferLeadership(ctx context.Context) error {
	if err := s.enter(ctx); err != nil {
		return err
	}
	defer s.life.RUnlock()
	if s.leading() == nil {
		return s.notLeader()
	}
	// Whatever runs under Lead stops before another node can start it.
	s.stopLeading()
	f := s.r.LeadershipTransfer()
	fin := make(chan error, 1)
	go func() {
		err := f.Error()
		if err != nil {
			select {
			case s.regreet <- struct{}{}: // still in charge, unless notified otherwise
			default:
			}
		}
		fin <- err
	}()
	select {
	case err := <-fin:
		return err
	case <-s.down:
		return ErrNotLeader
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RemovePeer takes a member out of the cluster. Also remove it from Peers on
// every node, or it comes back when it starts with an empty Dir.
// A leader can remove itself, and then no longer leads.
func (s *Store[T]) RemovePeer(ctx context.Context, id string) error {
	if err := s.enter(ctx); err != nil {
		return err
	}
	s.life.RUnlock() // Close does not wait for this
	if s.leading() == nil {
		return s.notLeader()
	}
	return s.changed(ctx, func(limit time.Duration) raft.Future {
		return s.r.RemoveServer(raft.ServerID(id), 0, limit)
	})
}

// AddPeer adds the node at addr, a host:port, which must be running. It is not
// needed for a node in Peers.
func (s *Store[T]) AddPeer(ctx context.Context, id, addr string) error {
	if err := s.enter(ctx); err != nil {
		return err
	}
	s.life.RUnlock() // Close does not wait for this
	return s.admit(ctx, id, addr)
}
