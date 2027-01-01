// Package raft replicates an in-memory zestor store over a small raft cluster.
//
// Every node holds the whole store. Writes are accepted by the leader only and
// return once a majority has them on disk and the leader has applied them.
// Reads and watches are served from memory on every node, and may lag. Call
// Sync first for a read, or a watch with initial replay, that must not.
//
// The first start needs every node in Config.Peers. After that a majority is
// enough. A node that lost its directory is replaced by the leader without
// help, as long as the others are a majority of the members.
//
// Processes that are not members use the store through a Client, see Dial. A
// Client can also hold locks, see Session.
package raft

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
	"github.com/zestor-dev/zestor/store/internal/txn"
	"golang.org/x/sync/semaphore"
)

var (
	// ErrNotLeader means the node does not lead. Nothing was written.
	ErrNotLeader = errors.New("raft: not the leader")
	// ErrUncertain means the outcome of a write is unknown: it may have been
	// applied, or may still be. Read the value back from the leader to find out.
	// AddPeer and RemovePeer return it too; it is safe to call them again.
	ErrUncertain = errors.New("raft: outcome unknown")
	// ErrTooLarge means one write, or the writes of one SetMany or Update
	// together, exceed Config.MaxEntry. Nothing was written.
	ErrTooLarge = errors.New("raft: write too large")
	// ErrNoLeader means Sync found no leader that a majority confirms.
	ErrNoLeader = errors.New("raft: no confirmed leader")
)

type backend[T any] interface {
	store.Store[T]
	store.Pager[T]
	store.Updater[T]
	store.Dumper
}

// Store implements store.Store, Pager, Updater, and Dumper.
type Store[T any] struct {
	backend[T] // gomap: serves every read and watch
	id         string
	addr       raft.ServerAddress // host:port#identity
	peerHosts  map[string]string
	net        peers
	retry      time.Duration // between attempts to join
	lease      time.Duration // see checkLead
	maxEntry   int
	admitting  *semaphore.Weighted // one at a time
	confirms   shared              // that this node leads
	asks       shared              // the leader, for the same
	r          *raft.Raft
	gate       *gate
	opened     chan struct{} // closed once r is set
	codec      codec.Codec
	validate   map[string]store.ValidateFunc[T]
	compare    store.CompareFunc[T]
	closers    []func() error
	hangUp     func() // ends all connections
	// stopServing ends the connections of clients.
	stopServing func()

	// ops: plain writes hold it shared until their entry is applied, Update
	// holds it exclusively, so what Update reads is the latest state. Without a
	// majority that can take long, so waiting for it has to end with ctx.
	ops *semaphore.Weighted

	life   sync.RWMutex // held shared by writes, so that Close waits for them
	closed bool

	mu    sync.Mutex
	raw   map[string]map[string][]byte // encoded values; written by the FSM only
	index uint64                       // last entry applied
	// Sessions by the index of the entry that started them, and the one that
	// each lock belongs to. Written by the FSM only, but for the leader's part.
	sessions map[uint64]*session
	owner    map[id]uint64
	lead     *leadership              // nil unless leading and caught up
	leadCh   chan struct{}            // closed and replaced when lead changes
	turns    map[string]chan struct{} // by host, held while a member is asked for its term
	failed   error                    // why this node stopped applying

	regreet chan struct{} // a leadership transfer failed: resume leading
	done    chan struct{}
	down    chan struct{} // raft has shut down
	checks  sync.WaitGroup
	base    context.Context // ends with Close
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	doneOnce, downOnce sync.Once
}

const exclusive = 1 << 30

type leadership struct {
	term   uint64
	ctx    context.Context
	cancel context.CancelFunc
	given  map[any]lead // by the ctx passed to Lead; guarded by mu
}

// lead is what Lead returned for one ctx.
type lead struct {
	ctx    context.Context
	cancel context.CancelFunc
}

type result[T any] struct {
	term    uint64
	set     store.SetResult
	existed bool
	prev    T
	index   uint64
	codes   []byte // of the operations of a session
	err     error
}

// ---- state machine. Raft calls these from one goroutine.

func (s *Store[T]) fail(err error) error {
	s.mu.Lock()
	if s.failed == nil {
		s.failed = err
		s.endLead()
		// Skipping an entry the others applied would make this node differ
		// from them for good. Stop it, and end its watches.
		go func() {
			<-s.opened
			_ = s.shutdown()
			_ = s.backend.Close()
		}()
	}
	s.mu.Unlock()
	return err
}

// Err is why the node stopped by itself, or nil.
func (s *Store[T]) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

func (s *Store[T]) applied() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.index
}

type fsm[T any] struct{ s *Store[T] }

func (f fsm[T]) Apply(l *raft.Log) any {
	s := f.s
	res := result[T]{term: l.Term, index: l.Index}
	defer func() { s.mu.Lock(); s.index = max(s.index, l.Index); s.mu.Unlock() }()
	if res.err = s.Err(); res.err != nil {
		return res
	}
	if l.Index <= s.applied() {
		return res // see Restore
	}
	c, err := decodeCommand(l.Data)
	if err != nil {
		res.err = s.fail(fmt.Errorf("entry %d: %w", l.Index, err))
		return res
	}
	if c.Term != 0 && c.Term != l.Term {
		res.err = ErrNotLeader // computed from a state that is no longer the latest
		return res
	}
	switch {
	case c.Open > 0:
		s.applyOpen(l.Index, c.Open)
	case c.Session != 0:
		err = s.applyLocks(c, &res)
	case len(c.End) > 0:
		err = s.applyEnd(c.End)
	default:
		if res.err = s.locked(c.Ops); res.err == nil {
			err = s.apply(c.Ops, c.Term != 0, &res)
		}
	}
	if err != nil {
		res.err = s.fail(fmt.Errorf("entry %d: %w", l.Index, err))
	}
	return res
}

// apply skips values that are stored already, unless they were decided: Update
// logs only what the leader found to be a change, maybe by its CompareFn.
//
// Nothing else writes to raw, so reading it here needs no lock. Decoding large
// values under it would hold up all other calls.
func (s *Store[T]) apply(ops []op, decided bool, res *result[T]) error {
	ctx := context.Background()
	todo := make([]op, 0, len(ops))
	vals := make([]T, 0, len(ops))
	for _, o := range ops {
		prev, ok := s.raw[o.Kind][o.Key]
		var v T
		switch {
		case o.Del && !ok, !o.Del && !decided && ok && bytes.Equal(prev, o.Raw):
			continue
		case o.Del:
		default:
			if err := s.codec.Unmarshal(o.Raw, &v); err != nil {
				return fmt.Errorf("%s/%s: %w", o.Kind, o.Key, err)
			}
		}
		o.Raw = bytes.Clone(o.Raw) // it is a part of the whole entry or snapshot
		todo, vals = append(todo, o), append(vals, v)
	}

	var err error
	switch {
	case len(todo) == 0:
		return nil
	case len(todo) == 1 && todo[0].Del:
		res.existed, res.prev, err = s.backend.Delete(ctx, todo[0].Kind, todo[0].Key)
	case len(todo) == 1:
		res.set, err = s.backend.Set(ctx, todo[0].Kind, todo[0].Key, vals[0])
	default:
		err = s.backend.Update(ctx, func(tx store.Tx[T]) error {
			for i, o := range todo {
				var err error
				if o.Del {
					_, _, err = tx.Delete(o.Kind, o.Key)
				} else {
					_, err = tx.Set(o.Kind, o.Key, vals[i])
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range todo {
		if o.Del {
			if delete(s.raw[o.Kind], o.Key); len(s.raw[o.Kind]) == 0 {
				delete(s.raw, o.Kind)
			}
			continue
		}
		if s.raw[o.Kind] == nil {
			s.raw[o.Kind] = map[string][]byte{}
		}
		s.raw[o.Kind][o.Key] = o.Raw
	}
	return nil
}

type snapshot struct {
	index uint64
	raw   map[string]map[string][]byte

	owner    map[id]uint64
	sessions []saved
}

func (f fsm[T]) Snapshot() (raft.FSMSnapshot, error) {
	s := f.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed != nil {
		return nil, s.failed
	}
	// The encoded values are never modified, so the maps are all there is to copy.
	c := make(map[string]map[string][]byte, len(s.raw))
	for k, m := range s.raw {
		c[k] = maps.Clone(m)
	}
	return snapshot{s.index, c, maps.Clone(s.owner), s.savedSessions()}, nil
}

func (p snapshot) Release() {}

// Persist writes the state as one command, in key order. Term holds the index.
func (p snapshot) Persist(sink raft.SnapshotSink) error {
	c := command{Term: p.index, Sessions: p.sessions}
	for _, kind := range slices.Sorted(maps.Keys(p.raw)) {
		for _, key := range slices.Sorted(maps.Keys(p.raw[kind])) {
			c.Ops = append(c.Ops, op{Kind: kind, Key: key, Raw: p.raw[kind][key], Owner: p.owner[id{kind, key}]})
		}
	}
	if _, err := sink.Write(c.encode()); err != nil {
		_ = sink.Cancel()
		return err
	}
	return sink.Close()
}

// Restore applies the difference between the snapshot and the current state,
// so that watches on this node see it as ordinary events.
func (f fsm[T]) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	s := f.s
	if err := s.Err(); err != nil {
		return err
	}
	b, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	// An error leaves the state as it was. Raft then tries an older snapshot
	// when starting, or asks the leader again.
	c, err := decodeCommand(b)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	// Raft may install a snapshot that is older than what this node has applied,
	// and then gives it the entries after it again. Going back would show old
	// values to watchers, and to a read after Sync. Keep the newer state, and
	// let Apply skip what it already contains.
	if c.Term < s.applied() {
		return nil
	}
	want := map[id]struct{}{}
	for _, o := range c.Ops {
		want[id{o.Kind, o.Key}] = struct{}{}
	}
	var ops []op
	s.mu.Lock()
	for kind, m := range s.raw {
		for key := range m {
			if _, ok := want[id{kind, key}]; !ok {
				ops = append(ops, op{Kind: kind, Key: key, Del: true})
			}
		}
	}
	s.mu.Unlock()
	sortOps(ops)
	var res result[T]
	if err := s.apply(append(ops, c.Ops...), false, &res); err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	s.mu.Lock()
	s.index = c.Term
	s.restoreSessions(c)
	s.mu.Unlock()
	return nil
}

type id struct{ kind, key string }

// ---- writes

func (s *Store[T]) enter(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Only Close locks it. It may have to wait for a write, and that for the
	// disk; nothing else should.
	if !s.life.TryRLock() {
		return store.ErrClosed
	}
	if s.closed {
		s.life.RUnlock()
		return store.ErrClosed
	}
	if err := s.Err(); err != nil {
		s.life.RUnlock()
		return err
	}
	return nil
}

func (s *Store[T]) leading() *leadership {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lead
}

// canWrite tells early whether a write would be refused here. Only the leader
// runs validators.
func (s *Store[T]) canWrite(ctx context.Context) error {
	if err := s.enter(ctx); err != nil {
		return err
	}
	defer s.life.RUnlock()
	if s.leading() == nil {
		return s.notLeader()
	}
	return nil
}

func (s *Store[T]) notLeader() error {
	select {
	case <-s.done:
		return store.ErrClosed
	default:
	}
	if _, id := s.r.LeaderWithID(); id != "" && string(id) != s.id {
		return fmt.Errorf("%w, %s is", ErrNotLeader, id)
	}
	return ErrNotLeader
}

// outcome waits for f. Raft (v1.8.0) forgets some of the entries it holds when it
// shuts down, and never answers for them.
func (s *Store[T]) outcome(f raft.Future) error {
	ch := make(chan error, 1)
	go func() { ch <- f.Error() }()
	select {
	case err := <-ch:
		return err
	case <-s.down:
	}
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Millisecond):
		return raft.ErrRaftShutdown
	}
}

// logged submits an encoded command and waits for its result.
func (s *Store[T]) logged(data []byte) result[T] {
	f := s.r.Apply(data, 0)
	switch err := s.outcome(f); {
	case err == nil:
		return f.Response().(result[T])
	case errors.Is(err, raft.ErrNotLeader), errors.Is(err, raft.ErrLeadershipTransferInProgress):
		// Raft refused the entry before it reached the log.
		return result[T]{err: ErrNotLeader}
	default:
		return result[T]{err: fmt.Errorf("%w: %w", ErrUncertain, err)}
	}
}

// propose waits for the entry or for ctx. release runs once the entry has its
// result, which after a cancelled ctx is later than the return.
func (s *Store[T]) propose(ctx context.Context, c command, release func()) result[T] {
	// Here, as the values may be the caller's own memory, depending on Codec: it
	// is not to be read any more once the write has returned.
	data := c.encode()
	if len(data) > s.maxEntry {
		release()
		return result[T]{err: fmt.Errorf("%w: %d bytes, max %d", ErrTooLarge, len(data), s.maxEntry)}
	}
	if ctx.Done() == nil {
		defer release()
		return s.logged(data)
	}
	ch := make(chan result[T], 1)
	go func() {
		defer release()
		ch <- s.logged(data)
	}()
	select {
	case res := <-ch:
		return res
	case <-ctx.Done():
		return result[T]{err: fmt.Errorf("%w: %w", ErrUncertain, ctx.Err())}
	}
}

func (s *Store[T]) prepare(kind string, v T) ([]byte, error) {
	if fn := s.validate[kind]; fn != nil {
		if err := fn(v); err != nil {
			return nil, err
		}
	}
	raw, err := s.codec.Marshal(v)
	if err != nil {
		return nil, err
	}
	// Every node has to decode it, and stops if it cannot.
	var back T
	if err := s.codec.Unmarshal(raw, &back); err != nil {
		return nil, fmt.Errorf("raft: a value of %q does not decode again: %w", kind, err)
	}
	return raw, nil
}

func (s *Store[T]) write(ctx context.Context, c command) result[T] {
	if err := s.enter(ctx); err != nil {
		return result[T]{err: err}
	}
	if s.leading() == nil {
		s.life.RUnlock()
		return result[T]{err: s.notLeader()}
	}
	if err := s.ops.Acquire(ctx, 1); err != nil {
		s.life.RUnlock()
		return result[T]{err: err}
	}
	return s.propose(ctx, c, func() { s.ops.Release(1); s.life.RUnlock() })
}

func (s *Store[T]) Set(ctx context.Context, kind, key string, v T) (store.SetResult, error) {
	if kind == "" {
		return store.SetUnchanged, store.ErrKindRequired
	}
	if err := store.CheckName(kind, key); err != nil {
		return store.SetUnchanged, err
	}
	if s.compare != nil {
		// Only the leader may decide with a caller's function: another version
		// of it on another node would make the two differ.
		var res store.SetResult
		err := s.Update(ctx, func(tx store.Tx[T]) (err error) {
			res, err = tx.Set(kind, key, v)
			return err
		})
		if err != nil {
			res = store.SetUnchanged
		}
		return res, err
	}
	if err := s.canWrite(ctx); err != nil {
		return store.SetUnchanged, err
	}
	raw, err := s.prepare(kind, v)
	if err != nil {
		return store.SetUnchanged, err
	}
	res := s.write(ctx, command{Ops: []op{{Kind: kind, Key: key, Raw: raw}}})
	return res.set, res.err
}

func (s *Store[T]) SetMany(ctx context.Context, kind string, vals map[string]T) error {
	if kind == "" {
		return store.ErrKindRequired
	}
	if err := store.CheckName(kind, ""); err != nil {
		return err
	}
	keys := slices.Sorted(maps.Keys(vals))
	if s.compare != nil && len(keys) > 0 {
		return s.Update(ctx, func(tx store.Tx[T]) error {
			for _, k := range keys {
				if _, err := tx.Set(kind, k, vals[k]); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if len(keys) > 0 {
		if err := s.canWrite(ctx); err != nil {
			return err
		}
	}
	ops := make([]op, 0, len(keys))
	for _, k := range keys {
		if err := store.CheckName(kind, k); err != nil {
			return err
		}
		raw, err := s.prepare(kind, vals[k])
		if err != nil {
			return err
		}
		ops = append(ops, op{Kind: kind, Key: k, Raw: raw})
	}
	if len(ops) == 0 {
		if err := s.enter(ctx); err != nil {
			return err
		}
		s.life.RUnlock()
		return nil
	}
	return s.write(ctx, command{Ops: ops}).err
}

func (s *Store[T]) Delete(ctx context.Context, kind, key string) (bool, T, error) {
	if kind == "" {
		var zero T
		return false, zero, store.ErrKindRequired
	}
	res := s.write(ctx, command{Ops: []op{{Kind: kind, Key: key, Del: true}}})
	return res.existed, res.prev, res.err
}

func (s *Store[T]) SetFn(ctx context.Context, kind, key string, fn func(T) (T, error)) (bool, error) {
	changed := false
	err := s.Update(ctx, func(tx store.Tx[T]) error {
		v, ok, err := tx.Get(kind, key)
		if err != nil {
			return err
		}
		if !ok {
			return store.ErrKeyNotFound
		}
		if v, err = fn(v); err != nil {
			return err
		}
		res, err := tx.Set(kind, key, v)
		changed = res != store.SetUnchanged
		return err
	})
	return changed && err == nil, err
}

// reads serves an Update. No entry is in flight while it is used.
type reads[T any] struct{ s *Store[T] }

func (b reads[T]) Get(kind, key string) (e txn.Entry[T], ok bool, err error) {
	e.Value, ok, err = b.s.backend.Get(context.Background(), kind, key)
	b.s.mu.Lock()
	e.Raw = b.s.raw[kind][key]
	b.s.mu.Unlock()
	return e, ok, err
}

func (b reads[T]) List(kind string) (map[string]txn.Entry[T], error) {
	vals, err := b.s.backend.List(context.Background(), kind)
	if err != nil {
		return nil, err
	}
	out := make(map[string]txn.Entry[T], len(vals))
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	for k, v := range vals {
		out[k] = txn.Entry[T]{Value: v, Raw: b.s.raw[kind][k]}
	}
	return out, nil
}

func (b reads[T]) Prepare(kind string, v T) (txn.Entry[T], error) {
	raw, err := b.s.prepare(kind, v)
	return txn.Entry[T]{Value: v, Raw: raw}, err
}

func (b reads[T]) Same(prev, next txn.Entry[T]) (bool, error) {
	if b.s.compare != nil {
		return b.s.compare(prev.Value, next.Value), nil
	}
	return bytes.Equal(prev.Raw, next.Raw), nil
}

// Update implements store.Updater. fn runs on the leader; the other nodes get
// only what it wrote.
//
// If fn fails, or changes nothing, a majority still has to confirm that this
// node leads: what fn read may be out of date otherwise.
func (s *Store[T]) Update(ctx context.Context, fn func(tx store.Tx[T]) error) error {
	if err := s.enter(ctx); err != nil {
		return err
	}
	if err := s.ops.Acquire(ctx, exclusive); err != nil {
		s.life.RUnlock()
		return err
	}
	release := sync.OnceFunc(func() { s.ops.Release(exclusive); s.life.RUnlock() })
	handedOver := false
	defer func() {
		if !handedOver {
			release()
		}
	}()
	l := s.leading()
	if l == nil {
		return s.notLeader()
	}
	tx := txn.New[T](reads[T]{s})
	defer tx.End()
	if err := fn(tx); err != nil {
		return cmp.Or(s.still(ctx, l), err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	changes, err := tx.Changes()
	if err != nil {
		return err
	}
	if len(changes) == 0 {
		return s.still(ctx, l)
	}
	c := command{Term: l.term, Ops: make([]op, 0, len(changes))}
	for _, ch := range changes {
		o := op{Kind: ch.Kind, Key: ch.Key}
		if ch.Type == store.EventTypeDelete {
			o.Del = true
		} else {
			o.Raw = ch.Entry.Raw
		}
		c.Ops = append(c.Ops, o)
	}
	handedOver = true
	return s.propose(ctx, c, release).err
}

// still returns nil if a majority confirms that l, and with it what was read
// under it, is current.
func (s *Store[T]) still(ctx context.Context, l *leadership) error {
	if _, err := s.confirm(ctx); err != nil {
		return err
	}
	if s.leading() != l {
		return s.notLeader()
	}
	return nil
}

func (s *Store[T]) shutdown() error {
	s.hangUp() // or raft would first finish what it sends and receives
	err := s.r.Shutdown().Error()
	s.downOnce.Do(func() { close(s.down) })
	return err
}

// Close stops the node. A leader should call TransferLeadership first, so that
// the others do not have to wait for its heartbeats to time out.
func (s *Store[T]) Close() error {
	// First of all: the others can elect a leader while raft shuts down. And an
	// Update, which is waited for next, may only end when its Lead does.
	s.doneOnce.Do(func() { close(s.done); s.stopLeading() })
	s.life.Lock()
	defer s.life.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.cancel()
	s.checks.Wait()
	s.stopServing()
	errs := []error{s.shutdown()}
	s.wg.Wait()
	errs = append(errs, s.backend.Close())
	for _, c := range s.closers {
		errs = append(errs, c())
	}
	return errors.Join(errs...)
}

func newStore[T any](o store.StoreOptions[T], c codec.Codec) *Store[T] {
	// Whether a write changes anything is decided on the encoded bytes.
	mem := gomap.NewIndexedMemStore(store.StoreOptions[T]{CompareFn: func(T, T) bool { return false }})
	base, cancel := context.WithCancel(context.Background())
	s := &Store[T]{
		base: base, cancel: cancel,
		stopServing: func() {},
		backend:     mem.(backend[T]), codec: c, validate: o.ValidateFns, compare: o.CompareFn,
		ops: semaphore.NewWeighted(exclusive), admitting: semaphore.NewWeighted(1),
		sessions: map[uint64]*session{}, owner: map[id]uint64{},
		raw: map[string]map[string][]byte{}, turns: map[string]chan struct{}{}, leadCh: make(chan struct{}), regreet: make(chan struct{}, 1), opened: make(chan struct{}), done: make(chan struct{}), down: make(chan struct{}),
	}
	s.confirms.ask, s.asks.ask = s.confirmNow, s.askLeader
	return s
}

var _ interface {
	store.Store[int]
	store.Pager[int]
	store.Updater[int]
	store.Dumper
} = (*Store[int])(nil)
