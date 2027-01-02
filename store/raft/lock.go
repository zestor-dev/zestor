package raft

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zestor-dev/zestor/remote"
	"github.com/zestor-dev/zestor/store"
)

// Session holds locks for as long as this process is alive and can reach the
// leader. One is enough for any number of locks: they are kept together, by a
// small message every quarter of the TTL.
//
// A lock is a key in the store that others can read and watch like any other,
// but not change: they get ErrLocked. It is deleted when it is unlocked or when
// the session ends.
type Session[T any] struct {
	c    *Client[T]
	id   uint64
	ttl  time.Duration
	ctx  context.Context
	stop context.CancelCauseFunc
	over *time.Timer // stops the session unless it is renewed
	most int         // bytes in a batch, unless a single operation is larger

	mu      sync.Mutex
	queue   []*lockCall
	sending bool
	seq     uint64
}

// lockCall is an operation on its way. The fields after done are guarded by mu
// until done is closed.
type lockCall struct {
	lockOp
	done chan struct{}
	res  lockResult
	left bool // nobody waits for it any more
}

// Session starts a session. Its context is derived from ctx, which therefore
// limits how long it lasts, and not only the wait for a leader.
//
// If this process ends or loses the leader, the locks are deleted once ttl has
// passed, or up to twice that if the leader changes too. Keep it well above the
// time it takes to elect another leader: 10 seconds is a good start.
func (c *Client[T]) Session(ctx context.Context, ttl time.Duration) (*Session[T], error) {
	if err := checkTTL(ttl); err != nil {
		return nil, err
	}
	if err := c.enter(ctx); err != nil {
		return nil, err
	}
	for {
		a, sent, err := c.inquire(ctx, sessionCall{Do: "open", TTL: ttl})
		if err == nil && a.Ended {
			err = ErrSessionEnded
		}
		if err != nil {
			c.calls.Done()
			return nil, err
		}
		left := time.Until(sent.Add(ttl * 3 / 4))
		if left <= 0 {
			continue // the answer took too long
		}
		s := &Session[T]{c: c, id: a.ID, ttl: ttl, most: min(maxBatchBytes, a.Most)}
		s.ctx, s.stop = context.WithCancelCause(ctx)
		s.over = time.AfterFunc(left, func() { s.stop(ErrSessionEnded) })
		go s.renew(sent)
		return s, nil
	}
}

// inquire puts a question about a session to the leader until it is answered. sent
// is when the one that was answered left.
func (c *Client[T]) inquire(ctx context.Context, q sessionCall) (a sessionAnswer, sent time.Time, err error) {
	b, err := json.Marshal(q)
	if err != nil {
		return a, sent, err
	}
	err = c.do(ctx, func(ctx context.Context, _ *remote.Client[T]) error {
		sent = time.Now()
		host := ctx.Value(callKey{}).(*call).host
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+host+sessionPath, bytes.NewReader(b))
		if err != nil {
			return err
		}
		// Every question may be asked twice, so any failure is one to repeat.
		again := func(why any) error { return fmt.Errorf("%w: %v", ErrNotLeader, why) }
		resp, err := c.http.Do(r)
		if err != nil {
			return again(err)
		}
		defer func() { _ = resp.Body.Close() }()
		a = sessionAnswer{}
		switch resp.StatusCode {
		case http.StatusOK:
		case http.StatusRequestEntityTooLarge: // a batch this large has one operation
			a.Results = []lockResult{{Err: ErrTooLarge.Error(), Is: ErrTooLarge.Error()}}
			return nil
		default:
			return again(resp.Status)
		}
		if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
			return again(err)
		}
		if a.Retry != "" {
			return again(a.Retry)
		}
		return nil
	})
	return a, sent, err
}

// renew sends signs of life until the session ends.
func (s *Session[T]) renew(sent time.Time) {
	defer s.c.calls.Done()
	defer context.AfterFunc(s.c.base, func() { s.stop(store.ErrClosed) })()
	defer s.over.Stop()
	for {
		select {
		case <-time.After(time.Until(sent.Add(s.ttl / 4))):
		case <-s.ctx.Done():
			return
		}
		a, at, err := s.c.inquire(s.ctx, sessionCall{Do: "renew", ID: s.id})
		if err == nil && a.Ended {
			err = ErrSessionEnded
		}
		if err != nil {
			s.stop(err) // unless it had ended
			return
		}
		if !s.over.Stop() {
			return
		}
		sent = at
		s.over.Reset(time.Until(sent.Add(s.ttl * 3 / 4)))
	}
}

// Context ends when the session does, and the locks may then be taken by
// another. Do the work that needs them with it. It ends at least a quarter of
// the TTL before, which is the time there is to stop.
//
// That is by the clock of this process: one that was suspended can believe for
// a moment after that it still holds its locks.
func (s *Session[T]) Context() context.Context { return s.ctx }

func (s *Session[T]) ended() error {
	err := context.Cause(s.ctx)
	if errors.Is(err, ErrSessionEnded) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrSessionEnded, err)
}

// Close ends the session and deletes its locks. Stop the work that needs them
// first. If it fails, or is not called, they are deleted after the TTL.
func (s *Session[T]) Close(ctx context.Context) error {
	s.stop(ErrSessionEnded)
	_, _, err := s.c.inquire(ctx, sessionCall{Do: "end", ID: s.id})
	return err
}

// TryLock creates the key with value v if it does not exist, and reports whether
// this session holds it. If it does already, only the value changes.
//
// It does not wait for the lock. To do so, watch the kind, and try again when
// the key is deleted.
//
// After an error, this call took no lock: if ctx ends while that is unknown, a
// lock it gets after all is released again.
func (s *Session[T]) TryLock(ctx context.Context, kind, key string, v T) (bool, error) {
	raw, err := s.c.codec.Marshal(v)
	if err != nil {
		return false, err
	}
	code, err := s.run(ctx, lockOp{Kind: kind, Key: key, Raw: raw})
	return code != notDone, err
}

// Unlock deletes the key, and reports whether this session held it. That happens
// even if ctx ends first, or has ended already, as long as the session goes on.
func (s *Session[T]) Unlock(ctx context.Context, kind, key string) (bool, error) {
	code, err := s.run(ctx, lockOp{Kind: kind, Key: key, Unlock: true})
	return code != notDone, err
}

var errNotUTF8 = errors.New("raft: the kind and the key of a lock must be valid UTF-8")

func (s *Session[T]) run(ctx context.Context, o lockOp) (byte, error) {
	if o.Kind == "" {
		return notDone, store.ErrKindRequired
	}
	if err := store.CheckName(o.Kind, o.Key); err != nil {
		return notDone, err
	}
	if !utf8.ValidString(o.Kind) || !utf8.ValidString(o.Key) {
		return notDone, errNotUTF8 // it would arrive as another name
	}
	if err := ctx.Err(); err != nil && !o.Unlock {
		return notDone, err
	}
	l := &lockCall{lockOp: o, done: make(chan struct{})}
	s.mu.Lock()
	s.queue = append(s.queue, l)
	err := s.start()
	s.mu.Unlock()
	if err != nil {
		return notDone, err
	}
	select {
	case <-l.done:
	case <-s.ctx.Done():
	case <-ctx.Done():
		if !s.leave(l) {
			return notDone, ctx.Err()
		}
	}
	if s.ctx.Err() != nil {
		return notDone, s.ended()
	}
	if l.res.Err != "" {
		return notDone, s.c.known(l.res)
	}
	return l.res.Code, nil
}

// leave reports whether the operation is done. If not, nobody waits for it from
// now on.
func (s *Session[T]) leave(l *lockCall) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-l.done:
		return true
	default:
		l.left = true
		return false
	}
}

// start sends the queue, if nobody does. Called with mu held.
func (s *Session[T]) start() error {
	if s.sending {
		return nil
	}
	if s.ctx.Err() != nil {
		return s.ended()
	}
	if err := s.c.enter(s.ctx); err != nil {
		return err
	}
	s.sending = true
	go s.send()
	return nil
}

const (
	maxBatch      = 1000 // operations
	maxBatchBytes = 1 << 20
)

// batch takes the next operations from the queue. Called with mu held.
func (s *Session[T]) batch() (b []*lockCall) {
	size, n := 0, 0
	for ; n < len(s.queue) && len(b) < maxBatch; n++ {
		l := s.queue[n]
		if l.left && !l.Unlock {
			continue // it was not sent yet
		}
		if size += len(l.Kind) + len(l.Key) + len(l.Raw); size > s.most && len(b) > 0 {
			break
		}
		b = append(b, l)
	}
	s.queue = s.queue[n:]
	return b
}

// send sends one batch after the other. What is asked for meanwhile goes into
// the next, so many calls at once cost little more than one.
func (s *Session[T]) send() {
	defer s.c.calls.Done()
	for {
		s.mu.Lock()
		b := s.batch()
		if len(b) == 0 {
			s.queue, s.sending = nil, false
			s.mu.Unlock()
			return
		}
		s.seq++
		q := sessionCall{Do: "run", ID: s.id, Seq: s.seq}
		s.mu.Unlock()
		for _, l := range b {
			q.Ops = append(q.Ops, l.lockOp)
		}
		a, _, err := s.c.inquire(s.ctx, q)
		if err == nil && a.Ended {
			err = ErrSessionEnded
		}
		if err != nil {
			s.stop(err) // which tells everybody who waits
			return
		}
		s.mu.Lock()
		s.settle(b, a.Results)
		s.mu.Unlock()
	}
}

// settle hands out the results. A lock that was taken for a call that nobody
// waits for any more is released, before anything else happens to it. Called
// with mu held.
func (s *Session[T]) settle(b []*lockCall, results []lockResult) {
	unwanted := map[id]bool{}
	for i, r := range results[:min(len(results), len(b))] {
		l, k := b[i], id{b[i].Kind, b[i].Key}
		switch {
		case r.Code == acquired:
			unwanted[k] = l.left
		case r.Code == kept && !l.left, r.Code == released:
			unwanted[k] = false
		}
		l.res = r
		close(l.done)
	}
	var next []*lockCall
	for k, yes := range unwanted {
		if yes {
			next = append(next, &lockCall{lockOp: lockOp{Kind: k.kind, Key: k.key, Unlock: true}, done: make(chan struct{})})
		}
	}
	s.queue = append(append(next, b[min(len(results), len(b)):]...), s.queue...)
}

type knownError struct {
	msg string
	is  error
}

func (e *knownError) Error() string { return e.msg }
func (e *knownError) Unwrap() error { return e.is }

// known turns the error of a node back into one that errors.Is recognizes.
func (c *Client[T]) known(r lockResult) error {
	e := &knownError{msg: r.Err}
	for _, k := range lockErrors(c.errs) {
		if k.Error() == r.Is {
			e.is = k
			break
		}
	}
	return e
}

// lockErrors are the errors of a single operation that a client can tell apart.
func lockErrors(own []error) []error {
	return append([]error{ErrTooLarge, store.ErrKindRequired, store.ErrNameTooLong, store.ErrDecode}, own...)
}
